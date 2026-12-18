// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The watcher against a node replayed from atlas's healthy sysfs snapshot and a
// fake control plane that rotates one pool's keys at a time.
//
// The snapshot holds four subsystems of one cluster, each with two controllers.
// The tests put them in three pools: the shared subsystem and a plain one in a
// DHCHAP pool that rotates, a third subsystem in a DHCHAP pool that does not, and
// the fourth in an open pool, connected without DHCHAP as the snapshot captured
// it.
package keyrotation

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/simplyblock/atlas/nvme"
	nvmetest "github.com/simplyblock/atlas/nvme/test"
	"github.com/simplyblock/atlas/nvmeof"

	"github.com/simplyblock/csi-driver/internal/controlplane"
)

const (
	clusterID = "00000002-0000-4000-8000-000000000002"
	hostNQN   = "nqn.2014-08.org.nvmexpress:uuid:00000001-0000-4000-8000-000000000001"
	nqnPrefix = "nqn.2023-02.io.simplyblock:" + clusterID + ":lvol:"

	rotatingPool = "10000000-0000-4000-8000-000000000001"
	steadyPool   = "10000000-0000-4000-8000-000000000002"
	openPool     = "10000000-0000-4000-8000-000000000003"

	sharedLvol = "00000003-0000-4000-8000-000000000003" // nvme-subsys5: nvme5, nvme7
	plainLvol  = "0000000e-0000-4000-8000-00000000000e" // nvme-subsys3: nvme3, nvme6
	steadyLvol = "0000000f-0000-4000-8000-00000000000f" // nvme-subsys2: nvme2, nvme4
	openLvol   = "00000012-0000-4000-8000-000000000012" // nvme-subsys0: nvme0, nvme1
)

var (
	rotatingControllers = []string{"nvme5", "nvme7", "nvme3", "nvme6"}
	steadyControllers   = []string{"nvme2", "nvme4"}
	openControllers     = []string{"nvme0", "nvme1"}
)

// secrets is the key pair the fake control plane issues for a pool's generation.
func secrets(pool string, generation int64) (secret, ctrlSecret string) {
	encode := func(role string) string {
		return "DHHC-1:00:" + base64.StdEncoding.EncodeToString(
			fmt.Appendf(nil, "%s-%s-generation-%d", pool, role, generation)) + ":"
	}
	return encode("host"), encode("ctrl")
}

type fakePool struct {
	pool    controlplane.StoragePool
	volumes []string
}

// fakeControlPlane answers for one cluster and records what it was asked.
type fakeControlPlane struct {
	mu              sync.Mutex
	pools           []*fakePool
	failConnections bool
	// omitSecrets answers connect strings without the DHCHAP options.
	omitSecrets bool
	// beforeConnection runs at the start of every connect-string request.
	beforeConnection func()

	poolLists   int
	volumeLists []string // pool IDs
	connections []string // lvol IDs
}

func newFakeControlPlane() *fakeControlPlane {
	return &fakeControlPlane{pools: []*fakePool{
		{
			pool: controlplane.StoragePool{
				UUID: rotatingPool, Name: "rotating",
				DHCHAPKeys: &controlplane.PoolDHCHAPKeys{Generation: 1},
			},
			volumes: []string{sharedLvol, "0000000c-0000-4000-8000-00000000000c", plainLvol},
		},
		{
			pool: controlplane.StoragePool{
				UUID: steadyPool, Name: "steady",
				DHCHAPKeys: &controlplane.PoolDHCHAPKeys{Generation: 1},
			},
			volumes: []string{steadyLvol},
		},
		{
			pool:    controlplane.StoragePool{UUID: openPool, Name: "open"},
			volumes: []string{openLvol},
		},
	}}
}

// rotate moves the rotating pool to its next key generation.
func (f *fakeControlPlane) rotate(pending bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pools {
		if p.pool.UUID == rotatingPool {
			p.pool.DHCHAPKeys.Generation++
			p.pool.DHCHAPKeys.RotationPending = pending
		}
	}
}

// settle ends the rotating pool's rotation.
func (f *fakeControlPlane) settle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pools {
		if p.pool.UUID == rotatingPool {
			p.pool.DHCHAPKeys.RotationPending = false
		}
	}
}

func (f *fakeControlPlane) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.poolLists, f.volumeLists, f.connections = 0, nil, nil
}

func (f *fakeControlPlane) client(_ context.Context, cluster, poolID string) (poolClient, error) {
	if cluster != clusterID {
		return nil, fmt.Errorf("no cluster %s", cluster)
	}
	return &fakeClient{cp: f, poolID: poolID}, nil
}

type fakeClient struct {
	cp     *fakeControlPlane
	poolID string
}

func (c *fakeClient) ListStoragePools(_ context.Context) ([]controlplane.StoragePool, error) {
	c.cp.mu.Lock()
	defer c.cp.mu.Unlock()
	c.cp.poolLists++
	out := make([]controlplane.StoragePool, 0, len(c.cp.pools))
	for _, p := range c.cp.pools {
		out = append(out, p.pool)
	}
	return out, nil
}

func (c *fakeClient) ListVolumes(_ context.Context) ([]*controlplane.LvolResp, error) {
	c.cp.mu.Lock()
	defer c.cp.mu.Unlock()
	c.cp.volumeLists = append(c.cp.volumeLists, c.poolID)
	for _, p := range c.cp.pools {
		if p.pool.UUID != c.poolID {
			continue
		}
		out := make([]*controlplane.LvolResp, 0, len(p.volumes))
		for _, v := range p.volumes {
			out = append(out, &controlplane.LvolResp{UUID: v})
		}
		return out, nil
	}
	return nil, fmt.Errorf("no pool %s", c.poolID)
}

func (c *fakeClient) LvolConnections(
	_ context.Context, lvolID, host string,
) ([]*controlplane.LvolConnectResp, error) {
	if c.cp.beforeConnection != nil {
		c.cp.beforeConnection()
	}
	c.cp.mu.Lock()
	defer c.cp.mu.Unlock()
	c.cp.connections = append(c.cp.connections, lvolID)
	if c.cp.failConnections {
		return nil, errors.New("connect: 503 service unavailable")
	}
	for _, p := range c.cp.pools {
		if p.pool.UUID != c.poolID || !slices.Contains(p.volumes, lvolID) {
			continue
		}
		auth := "--hostnqn=" + host
		if p.pool.DHCHAPKeys != nil && !c.cp.omitSecrets {
			secret, ctrlSecret := secrets(p.pool.UUID, p.pool.DHCHAPKeys.Generation)
			auth += " --dhchap-secret=" + secret + " --dhchap-ctrl-secret=" + ctrlSecret
		}
		var out []*controlplane.LvolConnectResp
		for _, ip := range []string{"10.0.0.1", "10.0.0.3"} {
			out = append(out, &controlplane.LvolConnectResp{
				Nqn: nqnPrefix + lvolID, IP: ip, Port: 4420, TargetType: "tcp",
				Connect: fmt.Sprintf("sudo nvme connect --transport=tcp --traddr=%s --trsvcid=4420 --nqn=%s%s %s",
					ip, nqnPrefix, lvolID, auth),
			})
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: %s", controlplane.ErrVolumeNotFound, lvolID)
}

// node is the healthy snapshot with the DHCHAP pools' controllers connected
// under generation 1, as staging them would have left them.
func node(t *testing.T) string {
	t.Helper()
	snapshot := filepath.Join("..", "..", "..", "atlas-lib", "nvmeof", "testdata", "sysfs", "healthy.tsv")
	root := nvmetest.LoadSysfs(t, snapshot)
	for pool, ctrls := range map[string][]string{rotatingPool: rotatingControllers, steadyPool: steadyControllers} {
		secret, ctrlSecret := secrets(pool, 1)
		for _, ctrl := range ctrls {
			setKeys(t, root, ctrl, secret, ctrlSecret)
		}
	}
	return root
}

func setKeys(t *testing.T, root, ctrl, secret, ctrlSecret string) {
	t.Helper()
	for attr, value := range map[string]string{"dhchap_secret": secret, "dhchap_ctrl_secret": ctrlSecret} {
		path := nvmetest.SysfsPath(root, "/sys/class/nvme/"+ctrl+"/"+attr)
		if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
			t.Fatalf("set %s of %s: %v", attr, ctrl, err)
		}
	}
}

func heldKeys(t *testing.T, root, ctrl string) (secret, ctrlSecret string) {
	t.Helper()
	read := func(attr string) string {
		b, err := os.ReadFile(nvmetest.SysfsPath(root, "/sys/class/nvme/"+ctrl+"/"+attr))
		if err != nil {
			t.Fatalf("read %s of %s: %v", attr, ctrl, err)
		}
		return strings.TrimSpace(string(b))
	}
	return read("dhchap_secret"), read("dhchap_ctrl_secret")
}

// assertGeneration fails unless every controller in ctrls holds pool's keys
// of the given generation.
func assertGeneration(t *testing.T, root, pool string, generation int64, ctrls []string) {
	t.Helper()
	wantSecret, wantCtrlSecret := secrets(pool, generation)
	for _, ctrl := range ctrls {
		secret, ctrlSecret := heldKeys(t, root, ctrl)
		if secret != wantSecret {
			t.Errorf("%s dhchap_secret is not generation %d's", ctrl, generation)
		}
		if ctrlSecret != wantCtrlSecret {
			t.Errorf("%s dhchap_ctrl_secret is not generation %d's", ctrl, generation)
		}
	}
}

func assertOpen(t *testing.T, root string) {
	t.Helper()
	for _, ctrl := range openControllers {
		if secret, ctrlSecret := heldKeys(t, root, ctrl); secret != "none" || ctrlSecret != "none" {
			t.Errorf("%s was connected without DHCHAP and was given a secret", ctrl)
		}
	}
}

// clock is the time a watcher under test reads.
type clock struct{ now time.Time }

func (c *clock) read() time.Time { return c.now }

// watcherOn is a watcher over root and cp that waits milliseconds rather than
// seconds for a rekeyed path, and reads the time from the returned clock.
func watcherOn(root string, cp *fakeControlPlane) *Watcher {
	w, _ := watcherWithClock(root, cp)
	return w
}

func watcherWithClock(root string, cp *fakeControlPlane) (*Watcher, *clock) {
	w := newWatcher(nvme.NewSysfsSubsystemResolver(nvme.SysfsConfig{SysRoot: root}), cp.client, holdsFileOf(root))
	w.rekeyer = nvmeof.Rekeyer{LiveTimeout: 200 * time.Millisecond, Settle: 5 * time.Millisecond, Poll: time.Millisecond}
	c := &clock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	w.now = c.read
	return w, c
}

// holdsFileOf is where the watchers over the node replayed at root keep their
// holds. It sits beside the replayed tree, so that a second watcher over the
// same node reads what the first one wrote, as a restarted plugin reads the
// host directory its predecessor wrote to.
func holdsFileOf(root string) string {
	return filepath.Join(root, "dhchap-key-holds.json")
}

func tick(t *testing.T, w *Watcher) {
	t.Helper()
	if err := w.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
}

func TestTick_ANewGenerationRekeysEveryControllerOfThePoolsSubsystems(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)

	cp.rotate(false)
	tick(t, w)

	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
	assertGeneration(t, root, steadyPool, 1, steadyControllers)
	assertOpen(t, root)
}

// Only the rotated pool is asked about once the generations are known: its
// volume list, to find which attached subsystems are its, and one connect
// string per such subsystem.
func TestTick_ANewGenerationAsksOnlyAboutTheRotatedPool(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)
	cp.reset()

	cp.rotate(false)
	tick(t, w)

	if want := []string{rotatingPool}; !slices.Equal(cp.volumeLists, want) {
		t.Errorf("listed the volumes of %v, want %v", cp.volumeLists, want)
	}
	slices.Sort(cp.connections)
	if want := []string{sharedLvol, plainLvol}; !slices.Equal(cp.connections, want) {
		t.Errorf("fetched the connect strings of %v, want %v", cp.connections, want)
	}
}

// The steady state is one pool list per cluster and tick, and nothing else:
// a connect string carries the keys, and the control plane reads them out of
// its KMS to answer one.
func TestTick_AnUnchangedGenerationAsksForNoKeys(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)
	cp.reset()

	tick(t, w)

	if cp.poolLists != 1 || len(cp.volumeLists) != 0 || len(cp.connections) != 0 {
		t.Errorf("an unchanged tick listed pools %d time(s), volumes of %v, and connect strings of %v; "+
			"want one pool list and nothing else", cp.poolLists, cp.volumeLists, cp.connections)
	}
}

// A plugin that restarts after a rotation has no generation to compare with,
// and its controllers may still hold the old keys. The first sight of a pool is
// therefore a pass of its own.
func TestTick_TheFirstSightOfAPoolRekeysWhatIsBehind(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	cp.rotate(false)
	w := watcherOn(root, cp)

	tick(t, w)

	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
	assertGeneration(t, root, steadyPool, 1, steadyControllers)
}

// The control plane bumps the generation before it switches the storage
// nodes, and a target refuses the new key until it has switched. Nothing is
// written, and no key is even fetched, while the rotation is pending: not on
// the tick that first sees the new generation, not on the ones after it, and
// not on a plugin's first sight of the pool.
func TestTick_NoKeyIsWrittenBeforeTheStorageNodesSwitched(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)
	cp.reset()

	cp.rotate(true)
	tick(t, w)
	tick(t, w)
	restarted := watcherOn(root, cp)
	tick(t, restarted)

	assertGeneration(t, root, rotatingPool, 1, rotatingControllers)
	// The restarted watcher's first sight of the steady pool is a pass of its
	// own; the rotating pool's volumes and keys are not asked for.
	if slices.Contains(cp.volumeLists, rotatingPool) ||
		slices.Contains(cp.connections, sharedLvol) || slices.Contains(cp.connections, plainLvol) {
		t.Errorf("a pending rotation listed the volumes of %v and fetched the connect strings of %v",
			cp.volumeLists, cp.connections)
	}

	cp.settle()
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
	tick(t, restarted)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
}

// A rotation that starts after the pool list was read hands out keys the
// targets do not serve yet. The pool is read again before any key is written,
// and the pass ends without a write; it runs once the new rotation settled.
func TestTick_ARotationThatStartsDuringThePassWritesNothing(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)

	cp.rotate(false)
	var once sync.Once
	cp.beforeConnection = func() { once.Do(func() { cp.rotate(true) }) }
	if err := w.Tick(context.Background()); !errors.Is(err, errPoolMoved) {
		t.Fatalf("Tick = %v, want errPoolMoved", err)
	}
	assertGeneration(t, root, rotatingPool, 1, rotatingControllers)

	cp.settle()
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 3, rotatingControllers)
}

// A rekeyed path that does not come back although the control plane reported
// every storage node switched ends the pool's pass: the controllers after it,
// in its own subsystem and in the pool's others, keep the key they hold. The
// pool is then left alone at that generation for haltAfterFailedPath, so a
// kernel that drops the failed controller does not let the next tick rekey
// the next path, and is retried after that.
func TestTick_APathThatDoesNotComeBackStopsThePool(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w, now := watcherWithClock(root, cp)
	tick(t, w)

	newSecret, _ := secrets(rotatingPool, 2)
	refused := true
	w.rekeyer.State = func(ctrl nvme.Controller) (string, error) {
		held, err := os.ReadFile(filepath.Join(ctrl.SysfsPath, "dhchap_secret"))
		if err != nil {
			return "", err
		}
		if refused && strings.TrimSpace(string(held)) == newSecret {
			return "connecting", nil
		}
		return "live", nil
	}

	cp.rotate(false)
	if err := w.Tick(context.Background()); !errors.Is(err, nvmeof.ErrRekeyedPathDown) {
		t.Fatalf("Tick = %v, want ErrRekeyedPathDown", err)
	}
	if got := onRotatedKey(t, root); len(got) != 1 {
		t.Fatalf("controllers %v hold the new key, want only the one that failed", got)
	}

	refused = false
	cp.reset()
	tick(t, w)
	if got := onRotatedKey(t, root); len(got) != 1 {
		t.Errorf("controllers %v hold the new key during the hold, want only the one that failed", got)
	}
	if len(cp.connections) != 0 {
		t.Errorf("a held pool fetched the connect strings of %v", cp.connections)
	}

	now.now = now.now.Add(haltAfterFailedPath + time.Second)
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
}

// A connect string without the secret of a DHCHAP pool leaves its subsystem on
// the old key. That fails the pass, so the pool is not recorded and the next
// tick asks again.
func TestTick_AConnectStringWithoutASecretIsRetried(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)

	cp.rotate(false)
	cp.omitSecrets = true
	if err := w.Tick(context.Background()); err == nil {
		t.Fatal("a tick whose connect strings carried no secret reported success")
	}
	assertGeneration(t, root, rotatingPool, 1, rotatingControllers)

	cp.omitSecrets = false
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
}

// onRotatedKey is the controllers of the rotating pool that hold its host
// secret of generation 2, the rotated one. A controller the kernel removed
// holds nothing.
func onRotatedKey(t *testing.T, root string) []string {
	t.Helper()
	want, _ := secrets(rotatingPool, 2)
	var out []string
	for _, ctrl := range rotatingControllers {
		if _, err := os.Stat(nvmetest.SysfsPath(root, "/sys/class/nvme/"+ctrl)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if secret, _ := heldKeys(t, root, ctrl); secret == want {
			out = append(out, ctrl)
		}
	}
	return out
}

// A pass that could not rekey a pool's subsystems is not recorded, so the next
// tick tries again rather than waiting for another rotation.
func TestTick_AFailedPassIsRetried(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)

	cp.rotate(false)
	cp.failConnections = true
	if err := w.Tick(context.Background()); err == nil {
		t.Fatal("a tick whose connect strings failed reported success")
	}
	assertGeneration(t, root, rotatingPool, 1, rotatingControllers)

	cp.failConnections = false
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
}

// What the watcher reports, it reports about controllers and pools. The keys it
// handled must not be in it.
func TestTick_AnErrorCarriesNoSecret(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)
	cp.rotate(false)
	// Every write fails: a controller directory the kernel refuses writes in.
	for _, ctrl := range rotatingControllers {
		for _, attr := range []string{"dhchap_secret", "dhchap_ctrl_secret"} {
			if err := os.Chmod(nvmetest.SysfsPath(root, "/sys/class/nvme/"+ctrl+"/"+attr), 0o400); err != nil {
				t.Fatal(err)
			}
		}
	}

	err := w.Tick(context.Background())
	if err == nil {
		if os.Geteuid() == 0 {
			t.Skip("root writes a read-only file")
		}
		t.Fatal("a tick whose writes failed reported success")
	}
	for _, generation := range []int64{1, 2} {
		secret, ctrlSecret := secrets(rotatingPool, generation)
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), ctrlSecret) {
			t.Fatalf("the error carries a secret: %v", err)
		}
	}
}

// refuseNewKey makes w see a controller that holds the rotating pool's key of
// generation 2 as not live, as one whose target refused that key, while
// *refused holds. onRefused, if set, runs each time it does.
func refuseNewKey(w *Watcher, refused *bool, onRefused func(nvme.Controller)) {
	newSecret, _ := secrets(rotatingPool, 2)
	w.rekeyer.State = func(ctrl nvme.Controller) (string, error) {
		held, err := os.ReadFile(filepath.Join(ctrl.SysfsPath, "dhchap_secret"))
		if err != nil {
			return "", err
		}
		if *refused && strings.TrimSpace(string(held)) == newSecret {
			if onRefused != nil {
				onRefused(ctrl)
			}
			return "connecting", nil
		}
		return "live", nil
	}
}

// removeController takes ctrl out of the replayed tree, as 6.12 removes a
// controller whose key was refused.
func removeController(t *testing.T, root, ctrl string) {
	t.Helper()
	matches, err := filepath.Glob(nvmetest.SysfsPath(root, "/sys/class/nvme-subsystem/*/"+ctrl))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range append(matches, nvmetest.SysfsPath(root, "/sys/class/nvme/"+ctrl)) {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatalf("remove %s: %v", dir, err)
		}
	}
}

// The hold outlives the plugin. A restart is an ordinary event, and the likely
// one right after a path went away: the restarted watcher's first sight of the
// settled pool is a pass, and once 6.12 has removed the refused controller the
// subsystem's remaining path is live and would be given the same refused key,
// which leaves the subsystem without a usable path.
func TestTick_ARestartedWatcherKeepsTheHold(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w, _ := watcherWithClock(root, cp)
	tick(t, w)

	refused := true
	refuseNewKey(w, &refused, nil)
	cp.rotate(false)
	if err := w.Tick(context.Background()); !errors.Is(err, nvmeof.ErrRekeyedPathDown) {
		t.Fatalf("Tick = %v, want ErrRekeyedPathDown", err)
	}
	failed := onRotatedKey(t, root)
	if len(failed) != 1 {
		t.Fatalf("controllers %v hold the new key, want only the one that failed", failed)
	}
	removeController(t, root, failed[0])

	restarted, now := watcherWithClock(root, cp)
	refuseNewKey(restarted, &refused, nil)
	cp.reset()
	if err := restarted.Tick(context.Background()); err != nil {
		t.Fatalf("the restarted watcher's Tick: %v", err)
	}
	if got := onRotatedKey(t, root); len(got) != 0 {
		t.Errorf("the restarted watcher gave controllers %v the refused key during the hold", got)
	}
	if slices.Contains(cp.connections, sharedLvol) || slices.Contains(cp.connections, plainLvol) {
		t.Errorf("the restarted watcher fetched the held pool's connect strings: %v", cp.connections)
	}

	refused = false
	now.now = now.now.Add(haltAfterFailedPath + time.Second)
	tick(t, restarted)
	remaining := slices.DeleteFunc(slices.Clone(rotatingControllers), func(c string) bool { return c == failed[0] })
	assertGeneration(t, root, rotatingPool, 2, remaining)
}

// The hold is on disk before a key is written. A plugin that dies while it
// waits for the rekeyed path to come back, whether it is killed or shut down,
// therefore leaves the hold behind, although it never saw the path stay down.
func TestTick_APluginThatDiesWhileARekeyedPathIsDownLeavesTheHold(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w, _ := watcherWithClock(root, cp)
	tick(t, w)

	// Long enough that only the shutdown ends the wait.
	w.rekeyer.LiveTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refused := true
	var whileWaiting []string
	var once sync.Once
	refuseNewKey(w, &refused, func(nvme.Controller) {
		once.Do(func() {
			// A plugin killed now has written the key and recorded nothing
			// after it: what the next one finds is what is on disk already.
			killed, _ := watcherWithClock(root, cp)
			refuseNewKey(killed, &refused, nil)
			if err := killed.Tick(context.Background()); err != nil {
				t.Errorf("the restarted watcher's Tick: %v", err)
			}
			whileWaiting = onRotatedKey(t, root)
			// And one shut down now stops waiting.
			cancel()
		})
	})
	cp.rotate(false)
	if err := w.Tick(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Tick = %v, want context.Canceled", err)
	}
	if len(whileWaiting) != 1 {
		t.Errorf("a watcher started while the rekeyed path was down left controllers %v on the new key, "+
			"want only the one being waited for", whileWaiting)
	}

	restarted, _ := watcherWithClock(root, cp)
	refuseNewKey(restarted, &refused, nil)
	if err := restarted.Tick(context.Background()); err != nil {
		t.Fatalf("the restarted watcher's Tick: %v", err)
	}
	if got := onRotatedKey(t, root); len(got) != 1 {
		t.Errorf("a watcher started after a shutdown mid-wait left controllers %v on the new key, "+
			"want only the one that was waited for", got)
	}
}

// A path that came back leaves no hold behind, so a restart after a pass that
// succeeded does not hold the pool's next rotation back.
func TestTick_ASuccessfulPassLeavesNoHold(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)
	cp.rotate(false)
	tick(t, w)

	cp.rotate(false)
	restarted := watcherOn(root, cp)
	tick(t, restarted)
	assertGeneration(t, root, rotatingPool, 3, rotatingControllers)
}

// Holds that cannot be read may hide one, so every pool is held for
// haltAfterFailedPath from the start rather than none.
func TestTick_UnreadableHoldsHoldEveryPool(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	cp.rotate(false)
	if err := os.WriteFile(holdsFileOf(root), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, now := watcherWithClock(root, cp)

	if err := w.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	assertGeneration(t, root, rotatingPool, 1, rotatingControllers)

	now.now = now.now.Add(haltAfterFailedPath + time.Second)
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
}

// downPaths makes w see the controllers in down as reconnecting, whatever key
// they hold, as paths whose storage node dropped them are.
func downPaths(w *Watcher, down ...string) {
	states := map[bool]string{true: "connecting", false: "live"}
	w.rekeyer.State = func(ctrl nvme.Controller) (string, error) {
		return states[slices.Contains(down, string(ctrl.ID))], nil
	}
}

// A path that is down when the pool settles is given the new key with the
// others: its next reconnect presents the key it holds, and the targets that
// switched refuse the old one. That includes a subsystem whose every path is
// down, and a path stuck reconnecting does not keep its subsystem's live
// paths on the old key either. The pass succeeds and leaves no hold, so the
// pool is recorded and the next tick asks for nothing.
func TestTick_APathThatIsDownIsGivenTheKey(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)

	// nvme7 is one of the shared subsystem's two paths, nvme3 and nvme6 are
	// both of the plain subsystem's.
	downPaths(w, "nvme7", "nvme3", "nvme6")
	cp.rotate(false)
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)

	cp.reset()
	tick(t, w)
	if len(cp.connections) != 0 {
		t.Errorf("the pool was not recorded after its down paths were rekeyed: fetched %v", cp.connections)
	}
	cp.rotate(false)
	restarted := watcherOn(root, cp)
	tick(t, restarted)
	assertGeneration(t, root, rotatingPool, 3, rotatingControllers)
}

// A down path whose write fails holds nothing back: the pool's other paths
// are rekeyed, live ones included. The pass fails, so the pool is not
// recorded, but it is not held either, since no path that carried I/O was
// lost, and the next tick writes the path that failed.
func TestTick_ADownPathWhoseWriteFailsIsRetriedWithoutAHold(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)

	downPaths(w, "nvme7")
	attrs := []string{"dhchap_secret", "dhchap_ctrl_secret"}
	for _, attr := range attrs {
		if err := os.Chmod(nvmetest.SysfsPath(root, "/sys/class/nvme/nvme7/"+attr), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	cp.rotate(false)
	err := w.Tick(context.Background())
	if err == nil {
		if os.Geteuid() == 0 {
			t.Skip("root writes a read-only file")
		}
		t.Fatal("a tick whose write to a down path failed reported success")
	}
	if errors.Is(err, nvmeof.ErrRekeyedPathDown) {
		t.Errorf("a failed write to a down path is reported as a refused key: %v", err)
	}
	assertGeneration(t, root, rotatingPool, 2, []string{"nvme5", "nvme3", "nvme6"})
	assertGeneration(t, root, rotatingPool, 1, []string{"nvme7"})

	for _, attr := range attrs {
		if err := os.Chmod(nvmetest.SysfsPath(root, "/sys/class/nvme/nvme7/"+attr), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
}
