// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package keyrotation makes the NVMe-oF controllers attached on this node follow
// the rotation of their pool's DH-HMAC-CHAP keys.
//
// A DHCHAP pool's subsystems share one key pair, and the control plane rotates
// it on demand or at an interval. It switches the targets first, and SPDK holds
// one key per host, so there is no window in which both keys are accepted: from
// then on, every controller attached under the old key fails its next
// authentication, the reconnect after a path flap included. NodeStage reads the
// keys once, from the volume's connect string, and the kernel keeps them in the
// controller's options. Nothing else on the node holds them: the stashed volume
// context and the stack record carry no key material (see attachPlan in the node
// package and layers.FabricParams in atlas), so the controllers are the only
// thing to update.
//
// The watcher polls the pool list of every cluster this node has a DHCHAP
// subsystem attached from, and compares each pool's dhchap_keys.generation and
// dhchap_keys.rotation_pending with what it last applied. A pool whose
// dhchap_keys is null has no keys to follow. It polls rather than watching the pool event stream
// because the node plugin's control-plane client is request and response only,
// and one pool list per cluster is the cheapest question that answers whether
// a key changed. Comparing connect strings instead would have the control plane
// read every attached volume's keys out of its KMS on every tick, and move them
// over the wire, to learn that nothing changed.
//
// When a pool's generation moves, the watcher lists the pool's volumes to find
// which attached subsystems are the pool's, fetches each one's connect string
// for the host NQN its controllers present, and hands the keys to
// nvmeof.RefreshDHCHAPKeys, which writes them into every controller of that
// subsystem through sysfs. Other subsystems are not touched.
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

// pollInterval is how often each cluster's pool list is read. A controller that
// reconnects between a rotation and the next tick fails to authenticate and is
// retried every reconnect delay until ctrl_loss_tmo, which is a minute here
// (initiator.DefaultCtrlLossTmo), so the interval has to leave most of that
// minute for the retries that follow the refresh.
const pollInterval = 15 * time.Second

// poolClient is the part of a control-plane client the watcher reads through.
// *controlplane.ClusterClient satisfies it, and tests substitute a fake.
type poolClient interface {
	ListStoragePools(ctx context.Context) ([]controlplane.StoragePool, error)
	ListVolumes(ctx context.Context) ([]*controlplane.LvolResp, error)
	LvolConnections(ctx context.Context, lvolID, hostNQN string) ([]*controlplane.LvolConnectResp, error)
}

// poolKey names a pool across clusters.
type poolKey struct{ cluster, pool string }

// rotationState is what a pool reported when a pass over it last succeeded.
// The pending flag is part of it so that a rotation that settles is passed over
// once more: a volume staged while the rotation was under way may have read its
// keys before it and been connected after the pass that followed it.
type rotationState struct {
	generation int64
	pending    bool
}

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
	applied    map[poolKey]rotationState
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
	)
}

func newWatcher(
	subsystems nvme.SubsystemResolver,
	client func(ctx context.Context, clusterID, poolID string) (poolClient, error),
) *Watcher {
	return &Watcher{
		subsystems: subsystems,
		client:     client,
		applied:    map[poolKey]rotationState{},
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
// subsystem attached here, and rekeys the subsystems of each pool whose
// rotation state differs from the one last applied.
func (w *Watcher) Tick(ctx context.Context) error {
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

// tickCluster reads one cluster's pools and passes over those whose rotation
// state moved. A pool is recorded only once its pass succeeded.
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
		state := rotationState{generation: keys.Generation, pending: keys.RotationPending}
		last, seen := w.applied[key]
		if seen && last == state {
			continue
		}
		if seen && last.generation != state.generation {
			klog.Infof("dhchap key rotation: pool %s (%s) moved from key generation %d to %d (pending: %t)",
				pool.Name, pool.UUID, last.generation, state.generation, state.pending)
		}
		if err := w.rekeyPool(ctx, clusterID, pool, subs); err != nil {
			failures = append(failures, fmt.Errorf("pool %s: %w", pool.UUID, err))
			continue
		}
		w.applied[key] = state
	}
	return errors.Join(failures...)
}

// rekeyPool refreshes the keys of every attached subsystem that belongs to pool.
func (w *Watcher) rekeyPool(
	ctx context.Context, clusterID string, pool controlplane.StoragePool, subs []attached,
) error {
	client, err := w.client(ctx, clusterID, pool.UUID)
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
			if err := w.rekeySubsystem(ctx, client, sub.nqn, lvolID, host); err != nil {
				failures = append(failures, fmt.Errorf("subsystem %s: %w", sub.nqn, err))
			}
		}
	}
	return errors.Join(failures...)
}

// rekeySubsystem fetches the keys the control plane issues host for the
// subsystem now, and writes them into the subsystem's controllers.
func (w *Watcher) rekeySubsystem(ctx context.Context, client poolClient, subsystemNQN, lvolID, host string) error {
	responses, err := client.LvolConnections(ctx, lvolID, host)
	if err != nil {
		return fmt.Errorf("read the connect string of volume %s: %w", lvolID, err)
	}
	connection, _ := initiator.ConnectionFrom(responses, "")
	if connection.NQN != subsystemNQN {
		// The volume is published from another subsystem now, and the
		// attached one is served no longer: its controllers have no key to
		// follow, and the reconnect loop deals with the move.
		klog.Warningf("dhchap key rotation: volume %s is published as %s, not as the attached %s; leaving it",
			lvolID, connection.NQN, subsystemNQN)
		return nil
	}
	keys, ok := keysFrom(connection.Endpoints)
	if !ok {
		klog.Warningf("dhchap key rotation: the connect string of volume %s carries no DHCHAP secret for %s",
			lvolID, host)
		return nil
	}
	keys.HostNQN = host
	rekeyed, err := nvmeof.RefreshDHCHAPKeys(ctx, w.subsystems, subsystemNQN, keys)
	if len(rekeyed) > 0 {
		klog.Infof("dhchap key rotation: rekeyed controller(s) %v of %s for %s", rekeyed, subsystemNQN, host)
	}
	return err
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
