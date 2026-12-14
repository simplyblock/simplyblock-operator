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

	"github.com/simplyblock/atlas/nvme"
	nvmetest "github.com/simplyblock/atlas/nvme/test"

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

	poolLists   int
	volumeLists []string // pool IDs
	connections []string // lvol IDs
}

func newFakeControlPlane() *fakeControlPlane {
	return &fakeControlPlane{pools: []*fakePool{
		{
			pool: controlplane.StoragePool{
				UUID: rotatingPool, Name: "rotating", DHCHAP: true,
				DHCHAPKeys: &controlplane.PoolDHCHAPKeys{Generation: 1},
			},
			volumes: []string{sharedLvol, "0000000c-0000-4000-8000-00000000000c", plainLvol},
		},
		{
			pool: controlplane.StoragePool{
				UUID: steadyPool, Name: "steady", DHCHAP: true,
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
		if p.pool.DHCHAP {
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

func watcherOn(root string, cp *fakeControlPlane) *Watcher {
	return newWatcher(nvme.NewSysfsSubsystemResolver(nvme.SysfsConfig{SysRoot: root}), cp.client)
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

// A rotation that has not reached every storage node is passed over again once
// it has: a volume staged during it may have been connected with keys read
// before the rotation, after the pass that followed the new generation.
func TestTick_ARotationIsSweptAgainWhenItSettles(t *testing.T) {
	root := node(t)
	cp := newFakeControlPlane()
	w := watcherOn(root, cp)
	tick(t, w)

	cp.rotate(true)
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)

	// Staged during the rotation, under generation 1's keys.
	secret, ctrlSecret := secrets(rotatingPool, 1)
	setKeys(t, root, "nvme3", secret, ctrlSecret)
	cp.reset()
	tick(t, w)
	if len(cp.connections) != 0 {
		t.Errorf("a rotation still pending was passed over on every tick: connect strings of %v", cp.connections)
	}

	cp.settle()
	tick(t, w)
	assertGeneration(t, root, rotatingPool, 2, rotatingControllers)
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
