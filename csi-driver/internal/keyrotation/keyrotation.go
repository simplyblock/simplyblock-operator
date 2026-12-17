// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package keyrotation makes the NVMe-oF controllers attached on this node follow
// the rotation of their pool's DH-HMAC-CHAP keys.
//
// A DHCHAP pool's subsystems share one key pair, and the control plane rotates
// it on demand or at an interval. It bumps the pool's key generation first, and
// from then on hands out the new pair in every connect string. Then it switches
// the subsystems on the storage nodes to the new pair, node by node, which on a
// large pool takes minutes, and dhchap_keys.rotation_pending holds until every
// subsystem on every storage node that is not removed has switched. SPDK holds
// one key per host, so a target accepts the old key until it switches and only
// the new key after: a controller attached under the old key fails its next
// authentication once its target has switched, the reconnect after a path flap
// included, and a controller given the new key too early fails it until then.
//
// NodeStage reads the keys once, from the volume's connect string, and the
// kernel keeps them in the controller's options. Nothing else on the node holds
// them: the stashed volume context and the stack record carry no key material
// (see attachPlan in the node package and layers.FabricParams in atlas), so the
// controllers are the only thing to update.
//
// The watcher polls the pool list of every cluster this node has a DHCHAP
// subsystem attached from. A pool whose dhchap_keys is null has no keys to
// follow. It polls rather than watching the pool event stream because the node
// plugin's control-plane client is request and response only, and one pool list
// per cluster is the cheapest question that answers whether a key changed.
// Comparing connect strings instead would have the control plane read every
// attached volume's keys out of its KMS on every tick, and move them over the
// wire, to learn that nothing changed.
//
// # When a pool is rekeyed
//
// Only once its rotation has settled: a pool whose rotation_pending holds is
// left alone, and is rekeyed on the first tick that finds it false at a
// generation other than the one last applied. The control plane publishes no
// per-node or per-subsystem switch state (sbcli keeps only the pool-wide
// dhchap_targets_generation, which rotation_pending compares with the key
// generation), so the settled pool is the first moment at which the target of
// every path, single-path volumes included, is known to serve the new key. A
// path whose target switched early and that reconnects in the meantime is
// refused either way: it still presents the old key, and handing it the new
// one earlier would put the paths whose targets have not switched at risk.
//
// The first sight of a settled pool is such a pass too, so a plugin that
// restarted after a rotation catches up.
//
// # How a pool is rekeyed
//
// The watcher lists the pool's volumes to find which attached subsystems are
// the pool's, and goes through them one at a time. For each, it fetches the
// connect string for the host NQN its controllers present, reads the pool list
// again to confirm that the generation has not moved and no new rotation is
// under way (the keys just fetched would be newer than the targets), and hands
// the keys to nvmeof.Rekeyer. It writes the subsystem's down paths first,
// without waiting for them, since a down path carries no I/O and needs the key
// for its next reconnect, and then rekeys the live ones one path at a time,
// waiting for each to be live again before the next. A path stuck
// reconnecting therefore holds back neither its own key nor the live paths'.
// Other subsystems are not touched.
//
// A write to a down path that fails fails the pass, so the pool is not
// recorded and the next tick tries again, but it does not hold the pool: the
// path was down before, and no path that carried I/O was lost.
//
// A live path that does not come back after its rekey means the target
// refused the key although the control plane reported it switched. The pass
// ends there, the pool is not recorded, and the pool is not rekeyed again at
// that generation for haltAfterFailedPath. Without the hold, the next tick
// would rekey the subsystem's next live path with the same key, whether the
// kernel removed the refused controller (6.12) or keeps retrying it
// (Rocky 9.5).
//
// The hold is kept in a file on the host (holds.go), because a plugin restart
// would otherwise end it and the restarted watcher's first pass would rekey
// the next path. It is written before a subsystem's keys are, so a plugin that
// dies while it waits for a rekeyed path leaves it behind too, and it is
// dropped once every live path written to came back.
package keyrotation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/nqn"
	"github.com/simplyblock/atlas/nvme"
	"github.com/simplyblock/atlas/nvmeof"
	"k8s.io/klog"

	"github.com/simplyblock/csi-driver/internal/clusters"
	"github.com/simplyblock/csi-driver/internal/controlplane"
	"github.com/simplyblock/csi-driver/internal/initiator"
)

// pollInterval is how often each cluster's pool list is read. A controller
// that reconnects after its target switched and before the pass that rekeys
// it presents the old key and is refused. What happens next depends on the
// kernel: Rocky 9.5 retries every reconnect delay until ctrl_loss_tmo, a
// minute here (initiator.DefaultCtrlLossTmo), so a pass within that minute
// still saves the path; 6.12 removes the controller on the first refused key,
// and the reconnect loop has to connect the path again from a fresh connect
// string. A short interval keeps the window small in both cases.
const pollInterval = 15 * time.Second

// haltAfterFailedPath is how long a pool whose rekeyed path did not come back
// is left alone at that generation. It bounds the damage of a key the targets
// refuse to one path per pool in that time, and still lets a path that failed
// for another reason, such as a network blip during its rekey, be retried.
const haltAfterFailedPath = 10 * time.Minute

// errPoolMoved is returned when a pool's keys changed during its pass: its
// generation moved, a new rotation started, or the pool went away. The keys
// fetched for the pass may then be ahead of the targets, so none is written.
var errPoolMoved = errors.New("the pool's keys changed during the pass")

// poolClient is the part of a control-plane client the watcher reads through.
// *controlplane.ClusterClient satisfies it, and tests substitute a fake.
type poolClient interface {
	ListStoragePools(ctx context.Context) ([]controlplane.StoragePool, error)
	ListVolumes(ctx context.Context) ([]*controlplane.LvolResp, error)
	LvolConnections(ctx context.Context, lvolID, hostNQN string) ([]*controlplane.LvolConnectResp, error)
}

// poolKey names a pool across clusters.
type poolKey struct{ cluster, pool string }

// attached is one simplyblock subsystem on this node that authenticates with
// DHCHAP.
type attached struct {
	nqn string
	// lvols are the volumes the subsystem exports: the one its NQN names and
	// every namespace's UUID. Any of them finds the subsystem in its pool's
	// volume list, and its connect string carries the subsystem's keys.
	lvols []string
	// hosts are the host NQNs its DHCHAP controllers present. A secret is
	// issued per host, so the keys are fetched for each.
	hosts []string
}

// Watcher follows the DHCHAP key generation of the pools this node attaches.
// It is not safe for concurrent use: Run drives it from one goroutine.
type Watcher struct {
	subsystems nvme.SubsystemResolver
	client     func(ctx context.Context, clusterID, poolID string) (poolClient, error)
	rekeyer    nvmeof.Rekeyer
	now        func() time.Time

	// applied is the generation each pool's last successful pass rekeyed to.
	applied map[poolKey]int64
	// waiting is the generation each pool was last seen waiting at for its
	// storage nodes, so that the wait is logged once, not on every tick.
	waiting map[poolKey]int64
	// halted is the pools held back, as holds keeps them on the host. They
	// are read on the first tick, and written whenever they change.
	halted map[poolKey]halt
	holds  holdStore
	loaded bool
	// holdAllUntil holds every pool back when the holds could not be read,
	// since they may hide one.
	holdAllUntil time.Time
	// clients keeps the cluster-wide client of each cluster between ticks, so
	// that the steady state builds none. A client is dropped after a failed
	// call, which makes the next tick resolve the driver's secret again.
	clients map[string]poolClient
}

// New returns a watcher over this node's sysfs and the clusters in the driver's
// secret.
func New() *Watcher {
	return newWatcher(
		nvme.NewSysfsSubsystemResolver(nvme.SysfsConfig{}),
		func(ctx context.Context, clusterID, poolID string) (poolClient, error) {
			return clusters.Client(ctx, clusterID, poolID)
		},
		holdsPath,
	)
}

func newWatcher(
	subsystems nvme.SubsystemResolver,
	client func(ctx context.Context, clusterID, poolID string) (poolClient, error),
	holdsFile string,
) *Watcher {
	return &Watcher{
		subsystems: subsystems,
		client:     client,
		now:        time.Now,
		applied:    map[poolKey]int64{},
		waiting:    map[poolKey]int64{},
		halted:     map[poolKey]halt{},
		holds:      holdStore{path: holdsFile},
		clients:    map[string]poolClient{},
	}
}

// Run ticks until ctx is done. A failed tick is logged and the next one runs
// on schedule: what failed is retried there, since it was not recorded.
func (w *Watcher) Run(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if err := w.Tick(ctx); err != nil {
			klog.Warningf("dhchap key rotation: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs one pass: it reads the pool list of every cluster with a DHCHAP
// subsystem attached here, and rekeys the subsystems of each settled pool
// whose generation differs from the one last applied.
func (w *Watcher) Tick(ctx context.Context) error {
	if !w.loaded {
		w.loadHolds()
	}
	byCluster, err := w.attachedDHCHAP(ctx)
	if err != nil {
		return err
	}
	clusterIDs := make([]string, 0, len(byCluster))
	for id := range byCluster {
		clusterIDs = append(clusterIDs, id)
	}
	sort.Strings(clusterIDs)

	var failures []error
	for _, clusterID := range clusterIDs {
		if err := w.tickCluster(ctx, clusterID, byCluster[clusterID]); err != nil {
			failures = append(failures, fmt.Errorf("cluster %s: %w", clusterID, err))
		}
	}
	return errors.Join(failures...)
}

// attachedDHCHAP groups this node's DHCHAP-authenticated simplyblock subsystems
// by the cluster their NQN names.
func (w *Watcher) attachedDHCHAP(ctx context.Context) (map[string][]attached, error) {
	subs, err := w.subsystems.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the attached NVMe subsystems: %w", err)
	}
	out := map[string][]attached{}
	for _, s := range subs {
		parsed, ok := nqn.Parse(s.NQN)
		if !ok {
			continue
		}
		var hosts []string
		for _, ctrl := range s.Controllers {
			if nvmeof.HoldsDHCHAPSecret(ctrl) && !slices.Contains(hosts, ctrl.HostNQN) {
				hosts = append(hosts, ctrl.HostNQN)
			}
		}
		if len(hosts) == 0 {
			continue
		}
		lvols := []string{parsed.LvolID}
		for _, ns := range s.Namespaces {
			if ns.UUID != "" && !slices.Contains(lvols, ns.UUID) {
				lvols = append(lvols, ns.UUID)
			}
		}
		out[parsed.ClusterID] = append(out[parsed.ClusterID], attached{nqn: s.NQN, lvols: lvols, hosts: hosts})
	}
	return out, nil
}

// tickCluster reads one cluster's pools and passes over those that settled at
// a new generation. A pool is recorded only once its pass succeeded.
func (w *Watcher) tickCluster(ctx context.Context, clusterID string, subs []attached) error {
	client, ok := w.clients[clusterID]
	if !ok {
		var err error
		if client, err = w.client(ctx, clusterID, ""); err != nil {
			return fmt.Errorf("no control-plane client: %w", err)
		}
		w.clients[clusterID] = client
	}
	pools, err := client.ListStoragePools(ctx)
	if err != nil {
		delete(w.clients, clusterID)
		return fmt.Errorf("list storage pools: %w", err)
	}

	var failures []error
	for _, pool := range pools {
		keys := pool.Keys()
		if keys == nil {
			continue
		}
		key := poolKey{cluster: clusterID, pool: pool.UUID}
		last, seen := w.applied[key]
		if seen && last == keys.Generation {
			continue
		}
		if keys.RotationPending {
			if gen, ok := w.waiting[key]; !ok || gen != keys.Generation {
				klog.Infof("dhchap key rotation: pool %s (%s) is at key generation %d; "+
					"waiting for every storage node to switch to it before rekeying",
					pool.Name, pool.UUID, keys.Generation)
				w.waiting[key] = keys.Generation
			}
			continue
		}
		if w.now().Before(w.holdAllUntil) {
			continue
		}
		if h, ok := w.halted[key]; ok {
			if h.generation == keys.Generation && w.now().Before(h.until) {
				continue
			}
			w.release(key)
		}
		if seen {
			klog.Infof("dhchap key rotation: pool %s (%s) settled at key generation %d (was %d); rekeying",
				pool.Name, pool.UUID, keys.Generation, last)
		}
		if err := w.rekeyPool(ctx, key, pool, keys.Generation, subs); err != nil {
			if h, ok := w.halted[key]; ok && errors.Is(err, nvmeof.ErrRekeyedPathDown) {
				err = fmt.Errorf("%w; the pool's other paths keep their key until %s",
					err, h.until.Format(time.RFC3339))
			}
			failures = append(failures, fmt.Errorf("pool %s: %w", pool.UUID, err))
			continue
		}
		w.applied[key] = keys.Generation
		delete(w.waiting, key)
	}
	return errors.Join(failures...)
}

// rekeyPool refreshes the keys of every attached subsystem that belongs to
// pool, one subsystem after the other. A subsystem whose keys could not be
// read fails the pass but not the subsystems after it; a rekeyed path that
// did not come back, or keys that moved, end it.
func (w *Watcher) rekeyPool(
	ctx context.Context, key poolKey, pool controlplane.StoragePool, generation int64, subs []attached,
) error {
	client, err := w.client(ctx, key.cluster, pool.UUID)
	if err != nil {
		return fmt.Errorf("no control-plane client: %w", err)
	}
	volumes, err := client.ListVolumes(ctx)
	if err != nil {
		return fmt.Errorf("list volumes: %w", err)
	}
	inPool := make(map[string]bool, len(volumes))
	for _, v := range volumes {
		inPool[v.UUID] = true
	}

	var failures []error
	for _, sub := range subs {
		lvolID := firstIn(sub.lvols, inPool)
		if lvolID == "" {
			continue
		}
		for _, host := range sub.hosts {
			err := w.rekeySubsystem(ctx, client, key, generation, sub.nqn, lvolID, host)
			if err == nil {
				continue
			}
			failures = append(failures, fmt.Errorf("subsystem %s: %w", sub.nqn, err))
			if errors.Is(err, nvmeof.ErrRekeyedPathDown) || errors.Is(err, errPoolMoved) || ctx.Err() != nil {
				return errors.Join(failures...)
			}
		}
	}
	return errors.Join(failures...)
}

// rekeySubsystem fetches the keys the control plane issues host for the
// subsystem now, and writes them into the subsystem's controllers.
//
// The pool is held before the first write and released once every live path
// written to came back; down paths are not waited for. A live path that did
// not come back, or a write whose wait the plugin's shutdown cut short, keeps
// the pool held from that moment on.
func (w *Watcher) rekeySubsystem(
	ctx context.Context, client poolClient, key poolKey, generation int64, subsystemNQN, lvolID, host string,
) error {
	responses, err := client.LvolConnections(ctx, lvolID, host)
	if err != nil {
		return fmt.Errorf("read the connect string of volume %s: %w", lvolID, err)
	}
	connection, _ := initiator.ConnectionFrom(responses, "")
	if connection.NQN != subsystemNQN {
		// The volume is published from another subsystem now. That is a
		// moved volume, and the attached subsystem may still serve others:
		// simplyblock/simplyblock-operator#1247.
		klog.Warningf("dhchap key rotation: volume %s is published as %s, not as the attached %s; leaving it",
			lvolID, connection.NQN, subsystemNQN)
		return nil
	}
	keys, ok := keysFrom(connection.Endpoints)
	if !ok {
		return fmt.Errorf("the connect string of volume %s carries no DHCHAP secret for %s", lvolID, host)
	}
	if err := w.confirmSettled(ctx, client, key.pool, generation); err != nil {
		return err
	}
	if err := w.hold(key, generation, subsystemNQN, host); err != nil {
		// Without the hold on disk, a plugin that dies during the rekey
		// would leave nothing to stop its successor from rekeying the next
		// path, so no key is written.
		delete(w.halted, key)
		return fmt.Errorf("hold the pool before rekeying: %w", err)
	}
	keys.HostNQN = host
	rekeyed, err := w.rekeyer.Refresh(ctx, w.subsystems, subsystemNQN, keys)
	if len(rekeyed) > 0 {
		klog.Infof("dhchap key rotation: rekeyed controller(s) %v of %s for %s", rekeyed, subsystemNQN, host)
	}
	if errors.Is(err, nvmeof.ErrRekeyedPathDown) || (len(rekeyed) > 0 && ctx.Err() != nil) {
		// The hold runs from now, not from before the write.
		if holdErr := w.hold(key, generation, subsystemNQN, host); holdErr != nil {
			err = errors.Join(err, fmt.Errorf("record the hold: %w", holdErr))
		}
		return err
	}
	w.release(key)
	return err
}

// loadHolds reads the holds a previous plugin on this node left. Holds that
// cannot be read hold every pool for haltAfterFailedPath instead, since they
// may hide one.
func (w *Watcher) loadHolds() {
	w.loaded = true
	holds, err := w.holds.load()
	if err != nil {
		w.holdAllUntil = w.now().Add(haltAfterFailedPath)
		klog.Errorf("dhchap key rotation: %v; no pool is rekeyed until %s",
			err, w.holdAllUntil.Format(time.RFC3339))
		return
	}
	w.halted = holds
	for key, h := range holds {
		klog.Infof("dhchap key rotation: pool %s of cluster %s is held at key generation %d until %s, "+
			"since the rekey of %s for %s did not come back or did not finish",
			key.pool, key.cluster, h.generation, h.until.Format(time.RFC3339), h.subsystem, h.host)
	}
}

// hold holds the pool back at generation for haltAfterFailedPath from now,
// naming the path whose keys are written, and records it on the host.
func (w *Watcher) hold(key poolKey, generation int64, subsystemNQN, host string) error {
	w.halted[key] = halt{
		generation: generation, until: w.now().Add(haltAfterFailedPath), subsystem: subsystemNQN, host: host,
	}
	return w.holds.save(w.halted)
}

// release drops the pool's hold.
func (w *Watcher) release(key poolKey) {
	delete(w.halted, key)
	if err := w.holds.save(w.halted); err != nil {
		// What stays on disk only delays the pool's next pass after a
		// restart, by haltAfterFailedPath at most.
		klog.Warningf("dhchap key rotation: drop the hold of pool %s: %v", key.pool, err)
	}
}

// confirmSettled fails with errPoolMoved unless the pool is still settled at
// generation. It runs after the keys were fetched, so keys fetched at a newer
// generation, whose targets may not have switched yet, are never written.
func (w *Watcher) confirmSettled(ctx context.Context, client poolClient, poolID string, generation int64) error {
	pools, err := client.ListStoragePools(ctx)
	if err != nil {
		return fmt.Errorf("confirm the key generation: %w", err)
	}
	for _, p := range pools {
		if p.UUID != poolID {
			continue
		}
		keys := p.Keys()
		switch {
		case keys == nil:
			return fmt.Errorf("%w: it has no keys any more", errPoolMoved)
		case keys.Generation != generation:
			return fmt.Errorf("%w: generation %d, not %d", errPoolMoved, keys.Generation, generation)
		case keys.RotationPending:
			return fmt.Errorf("%w: a rotation is under way", errPoolMoved)
		}
		return nil
	}
	return fmt.Errorf("%w: it is gone", errPoolMoved)
}

// keysFrom is the key pair the connect string carried. The pool shares one pair
// across its paths, so the first path that names a secret is enough.
func keysFrom(endpoints []lvol.Endpoint) (nvmeof.DHCHAPKeys, bool) {
	for _, e := range endpoints {
		if e.DHCHAPSecret != "" {
			return nvmeof.DHCHAPKeys{Secret: e.DHCHAPSecret, CtrlSecret: e.DHCHAPCtrlSecret}, true
		}
	}
	return nvmeof.DHCHAPKeys{}, false
}

// firstIn is the first of ids that set holds, or the empty string.
func firstIn(ids []string, set map[string]bool) string {
	for _, id := range ids {
		if set[id] {
			return id
		}
	}
	return ""
}
