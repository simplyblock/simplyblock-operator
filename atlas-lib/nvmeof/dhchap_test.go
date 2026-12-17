// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the DH-HMAC-CHAP key refresh, replayed over the healthy sysfs
// snapshot. The snapshot's controllers were captured from an open pool and hold
// no secret, so each test first gives the controllers it is about the secrets a
// DHCHAP connect would have left in them.
package nvmeof

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/simplyblock/atlas/nvme"
)

const (
	snapshotHostNQN = "nqn.2014-08.org.nvmexpress:uuid:00000001-0000-4000-8000-000000000001"
	snapshotCluster = "nqn.2023-02.io.simplyblock:00000002-0000-4000-8000-000000000002"
	// sharedNQN is nvme-subsys5 (controllers nvme5 and nvme7), plainNQN is
	// nvme-subsys3 (nvme3 and nvme6), and openNQN is nvme-subsys2 (nvme2 and nvme4).
	sharedNQN = snapshotCluster + ":lvol:00000003-0000-4000-8000-000000000003"
	plainNQN  = snapshotCluster + ":lvol:0000000e-0000-4000-8000-00000000000e"
	openNQN   = snapshotCluster + ":lvol:0000000f-0000-4000-8000-00000000000f"

	oldSecret     = "DHHC-1:00:b2xkLWhvc3Qta2V5LWdlbmVyYXRpb24tMDAwMDAwMDE=:"
	oldCtrlSecret = "DHHC-1:00:b2xkLWN0cmwta2V5LWdlbmVyYXRpb24tMDAwMDAwMDE=:"
	newSecret     = "DHHC-1:00:bmV3LWhvc3Qta2V5LWdlbmVyYXRpb24tMDAwMDAwMDI=:"
	newCtrlSecret = "DHHC-1:00:bmV3LWN0cmwta2V5LWdlbmVyYXRpb24tMDAwMDAwMDI=:"
)

var rotatedKeys = DHCHAPKeys{HostNQN: snapshotHostNQN, Secret: newSecret, CtrlSecret: newCtrlSecret}

// authenticate leaves in ctrl the secrets a DHCHAP connect would have given it.
func authenticate(t *testing.T, root, ctrl, secret, ctrlSecret string) {
	t.Helper()
	for attr, value := range map[string]string{"dhchap_secret": secret, "dhchap_ctrl_secret": ctrlSecret} {
		path := filepath.Join(root, "class", "nvme", ctrl, attr)
		if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
			t.Fatalf("authenticate %s: %v", ctrl, err)
		}
	}
}

// heldKeys reads back the two secrets ctrl holds.
func heldKeys(t *testing.T, root, ctrl string) (secret, ctrlSecret string) {
	t.Helper()
	read := func(attr string) string {
		b, err := os.ReadFile(filepath.Join(root, "class", "nvme", ctrl, attr))
		if err != nil {
			t.Fatalf("read %s of %s: %v", attr, ctrl, err)
		}
		return strings.TrimSpace(string(b))
	}
	return read("dhchap_secret"), read("dhchap_ctrl_secret")
}

func subsystemsOf(root string) nvme.SubsystemResolver {
	return nvme.NewSysfsSubsystemResolver(nvme.SysfsConfig{SysRoot: root})
}

// fast is a Rekeyer that waits milliseconds rather than seconds for a rekeyed
// path, and writes through write, or to the file when write is nil.
func fast(write func(path, val string) error) Rekeyer {
	return Rekeyer{
		LiveTimeout: 200 * time.Millisecond,
		Settle:      10 * time.Millisecond,
		Poll:        time.Millisecond,
		write:       write,
	}
}

func TestRefreshDHCHAPKeys_RekeysEveryControllerOfTheSubsystem(t *testing.T) {
	root := loadSysfs(t, "healthy")
	for _, ctrl := range []string{"nvme5", "nvme7"} {
		authenticate(t, root, ctrl, oldSecret, oldCtrlSecret)
	}

	rekeyed, err := fast(nil).Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	slices.Sort(rekeyed)
	if want := []nvme.ControllerID{"nvme5", "nvme7"}; !slices.Equal(rekeyed, want) {
		t.Errorf("rekeyed %v, want %v", rekeyed, want)
	}
	for _, ctrl := range []string{"nvme5", "nvme7"} {
		secret, ctrlSecret := heldKeys(t, root, ctrl)
		if secret != newSecret {
			t.Errorf("%s dhchap_secret was not replaced with the new generation's", ctrl)
		}
		if ctrlSecret != newCtrlSecret {
			t.Errorf("%s dhchap_ctrl_secret was not replaced with the new generation's", ctrl)
		}
	}
}

func TestRefreshDHCHAPKeys_LeavesOtherSubsystemsAlone(t *testing.T) {
	root := loadSysfs(t, "healthy")
	for _, ctrl := range []string{"nvme5", "nvme7", "nvme3", "nvme6"} {
		authenticate(t, root, ctrl, oldSecret, oldCtrlSecret)
	}

	if _, err := fast(nil).Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	for _, ctrl := range []string{"nvme3", "nvme6"} {
		secret, ctrlSecret := heldKeys(t, root, ctrl)
		if secret != oldSecret || ctrlSecret != oldCtrlSecret {
			t.Errorf("%s belongs to another subsystem and was rekeyed", ctrl)
		}
	}
	for _, ctrl := range []string{"nvme2", "nvme4", "nvme0", "nvme1"} {
		if secret, ctrlSecret := heldKeys(t, root, ctrl); secret != "none" || ctrlSecret != "none" {
			t.Errorf("%s belongs to another subsystem and was given a secret", ctrl)
		}
	}
}

// A controller connected without DHCHAP cannot be given a secret: the kernel
// refuses the write with EINVAL. Writing anyway would turn every refresh of a
// pool that holds such a controller into an error.
func TestRefreshDHCHAPKeys_SkipsControllersConnectedWithoutDHCHAP(t *testing.T) {
	root := loadSysfs(t, "healthy")
	var writes []string
	write := func(path, _ string) error {
		writes = append(writes, path)
		return nil
	}

	rekeyed, err := fast(write).Refresh(context.Background(), subsystemsOf(root), openNQN, rotatedKeys)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(rekeyed) != 0 || len(writes) != 0 {
		t.Errorf("rekeyed %v with writes %v, want none for controllers holding no secret", rekeyed, writes)
	}
}

// Every write makes the kernel re-authenticate the controller, so a key the
// controller already holds is not written again. The refresh runs again on
// every pass that finds a rotation, and most controllers have been rekeyed by
// then.
func TestRefreshDHCHAPKeys_KeepsKeysTheControllerAlreadyHolds(t *testing.T) {
	root := loadSysfs(t, "healthy")
	authenticate(t, root, "nvme5", newSecret, newCtrlSecret)
	authenticate(t, root, "nvme7", oldSecret, newCtrlSecret)
	var writes []string
	write := func(path, val string) error {
		writes = append(writes, path)
		return os.WriteFile(path, []byte(val), 0o600)
	}

	rekeyed, err := fast(write).Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	want := []string{filepath.Join(root, "class", "nvme", "nvme7", "dhchap_secret")}
	if !slices.Equal(writes, want) {
		t.Errorf("wrote %v, want only %v", writes, want)
	}
	if !slices.Equal(rekeyed, []nvme.ControllerID{"nvme7"}) {
		t.Errorf("rekeyed %v, want [nvme7]", rekeyed)
	}
}

// A secret belongs to one host and subsystem pair. A controller of the same
// subsystem that presents another host NQN was issued another secret.
func TestRefreshDHCHAPKeys_OnlyRekeysTheIdentityTheKeysWereIssuedFor(t *testing.T) {
	root := loadSysfs(t, "healthy")
	for _, ctrl := range []string{"nvme5", "nvme7"} {
		authenticate(t, root, ctrl, oldSecret, oldCtrlSecret)
	}
	keys := rotatedKeys
	keys.HostNQN = "nqn.2014-08.io.simplyblock:uuid:00000099-0000-4000-8000-000000000099"

	rekeyed, err := fast(nil).Refresh(context.Background(), subsystemsOf(root), sharedNQN, keys)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(rekeyed) != 0 {
		t.Errorf("rekeyed %v under another host's keys", rekeyed)
	}
	if secret, _ := heldKeys(t, root, "nvme5"); secret != oldSecret {
		t.Error("nvme5 was given the secret issued to another host")
	}
}

// One-way authentication has no controller secret to rotate, and the
// controller's own one is left as it is.
func TestRefreshDHCHAPKeys_OneWayLeavesTheControllerSecretAlone(t *testing.T) {
	root := loadSysfs(t, "healthy")
	authenticate(t, root, "nvme5", oldSecret, "none")
	authenticate(t, root, "nvme7", oldSecret, "none")
	keys := DHCHAPKeys{HostNQN: snapshotHostNQN, Secret: newSecret}

	if _, err := fast(nil).Refresh(context.Background(), subsystemsOf(root), sharedNQN, keys); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	for _, ctrl := range []string{"nvme5", "nvme7"} {
		secret, ctrlSecret := heldKeys(t, root, ctrl)
		if secret != newSecret {
			t.Errorf("%s dhchap_secret was not replaced", ctrl)
		}
		if ctrlSecret != "none" {
			t.Errorf("%s was given a controller secret it was not connected with", ctrl)
		}
	}
}

// The refresh fails on a controller it could not rekey and goes no further,
// and the error names the controller and the attribute, never the value.
func TestRefreshDHCHAPKeys_ErrorNeverCarriesTheSecret(t *testing.T) {
	root := loadSysfs(t, "healthy")
	authenticate(t, root, "nvme5", oldSecret, oldCtrlSecret)
	authenticate(t, root, "nvme7", oldSecret, oldCtrlSecret)
	write := func(path, val string) error {
		return errors.New("write " + path + ": invalid argument")
	}

	_, err := fast(write).Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
	if err == nil {
		t.Fatal("a refresh whose writes failed reported success")
	}
	for _, secret := range []string{oldSecret, oldCtrlSecret, newSecret, newCtrlSecret} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("the error carries a secret: %v", err)
		}
	}
	if !strings.Contains(err.Error(), "nvme5") || !strings.Contains(err.Error(), "dhchap_secret") {
		t.Errorf("the error does not name the controller and the attribute: %v", err)
	}
	if strings.Contains(err.Error(), "nvme7") {
		t.Errorf("the refresh went on to nvme7 after nvme5 failed: %v", err)
	}
}

func TestRefreshDHCHAPKeys_ASubsystemThatIsGoneHasNothingToRekey(t *testing.T) {
	root := loadSysfs(t, "healthy")
	rekeyed, err := fast(nil).Refresh(context.Background(), subsystemsOf(root),
		snapshotCluster+":lvol:000000ff-0000-4000-8000-0000000000ff", rotatedKeys)
	if err != nil || len(rekeyed) != 0 {
		t.Errorf("Refresh on a detached subsystem = %v, %v; want nothing and no error", rekeyed, err)
	}
}

func TestHoldsDHCHAPSecret(t *testing.T) {
	root := loadSysfs(t, "healthy")
	authenticate(t, root, "nvme5", oldSecret, oldCtrlSecret)

	sub, err := subsystemsOf(root).ByNQN(context.Background(), sharedNQN)
	if err != nil {
		t.Fatalf("ByNQN: %v", err)
	}
	for _, ctrl := range sub.Controllers {
		want := ctrl.ID == "nvme5"
		if got := HoldsDHCHAPSecret(ctrl); got != want {
			t.Errorf("HoldsDHCHAPSecret(%s) = %v, want %v", ctrl.ID, got, want)
		}
	}
}

// pathSim plays the kernel's side of a rekey for the State and write hooks: a
// write takes the controller's path through the states in afterWrite, one per
// state read, and the path is live again once they are used up, unless stuck
// names it. It records every write and every return to live, in order.
//
// A controller in down is down from the start, reads connecting whether it was
// written or not, and fails its writes with failWrite. onWrite, if set, runs
// after each write.
type pathSim struct {
	afterWrite []string
	stuck      map[nvme.ControllerID]bool
	removed    map[nvme.ControllerID]bool
	down       map[nvme.ControllerID]bool
	failWrite  map[nvme.ControllerID]error
	onWrite    func(ctrl nvme.ControllerID)

	pending map[nvme.ControllerID][]string
	written map[nvme.ControllerID]bool
	back    map[nvme.ControllerID]bool
	events  []string
}

func newPathSim(afterWrite ...string) *pathSim {
	return &pathSim{
		afterWrite: afterWrite,
		stuck:      map[nvme.ControllerID]bool{},
		removed:    map[nvme.ControllerID]bool{},
		down:       map[nvme.ControllerID]bool{},
		failWrite:  map[nvme.ControllerID]error{},
		pending:    map[nvme.ControllerID][]string{},
		written:    map[nvme.ControllerID]bool{},
		back:       map[nvme.ControllerID]bool{},
	}
}

func (s *pathSim) write(path, val string) error {
	ctrl := nvme.ControllerID(filepath.Base(filepath.Dir(path)))
	s.events = append(s.events, "write "+string(ctrl)+" "+filepath.Base(path))
	if err := s.failWrite[ctrl]; err != nil {
		return err
	}
	s.pending[ctrl] = slices.Clone(s.afterWrite)
	s.written[ctrl] = true
	s.back[ctrl] = false
	if err := os.WriteFile(path, []byte(val), 0o600); err != nil {
		return err
	}
	if s.onWrite != nil {
		s.onWrite(ctrl)
	}
	return nil
}

func (s *pathSim) state(ctrl nvme.Controller) (string, error) {
	switch {
	case s.down[ctrl.ID]:
		return "connecting", nil
	case !s.written[ctrl.ID]:
		return "live", nil
	case s.removed[ctrl.ID]:
		return "", fs.ErrNotExist
	case s.stuck[ctrl.ID]:
		return "connecting", nil
	}
	if p := s.pending[ctrl.ID]; len(p) > 0 {
		s.pending[ctrl.ID] = p[1:]
		return p[0], nil
	}
	if !s.back[ctrl.ID] {
		s.back[ctrl.ID] = true
		s.events = append(s.events, "live "+string(ctrl.ID))
	}
	return "live", nil
}

func (s *pathSim) rekeyer() Rekeyer {
	r := fast(s.write)
	r.State = s.state
	return r
}

func (s *pathSim) index(event string) int {
	return slices.Index(s.events, event)
}

// Each rekey takes its path down for a moment, so the paths of a subsystem are
// rekeyed one after the other: the second controller is not written until the
// first has come back live. The first state read after the write still says
// live, as it does while the re-authentication the write started is queued,
// and is not taken for the path having come back.
func TestRefresh_RekeysOnePathAtATime(t *testing.T) {
	root := loadSysfs(t, "healthy")
	for _, ctrl := range []string{"nvme5", "nvme7"} {
		authenticate(t, root, ctrl, oldSecret, oldCtrlSecret)
	}
	sim := newPathSim("live", "connecting", "connecting", "connecting")

	rekeyed, err := sim.rekeyer().Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(rekeyed) != 2 {
		t.Fatalf("rekeyed %v, want both controllers", rekeyed)
	}
	first, second := rekeyed[0], rekeyed[1]
	back := sim.index("live " + string(first))
	if back < 0 {
		t.Fatalf("%s was never seen live again after its rekey: %v", first, sim.events)
	}
	for _, attr := range []string{"dhchap_secret", "dhchap_ctrl_secret"} {
		if i := sim.index("write " + string(second) + " " + attr); i < back {
			t.Errorf("%s %s was written before %s was live again: %v", second, attr, first, sim.events)
		}
	}
}

// A rekeyed path that does not come back ends the refresh: the target most
// likely refused the new key, and the subsystem's other path keeps the key it
// holds and its connection.
func TestRefresh_StopsOnAPathThatDoesNotComeBack(t *testing.T) {
	for name, fail := range map[string]func(s *pathSim, ctrl nvme.ControllerID){
		"stays connecting": func(s *pathSim, ctrl nvme.ControllerID) { s.stuck[ctrl] = true },
		"is removed":       func(s *pathSim, ctrl nvme.ControllerID) { s.removed[ctrl] = true },
	} {
		t.Run(name, func(t *testing.T) {
			root := loadSysfs(t, "healthy")
			for _, ctrl := range []string{"nvme5", "nvme7"} {
				authenticate(t, root, ctrl, oldSecret, oldCtrlSecret)
			}
			sim := newPathSim()
			// Whichever controller the refresh starts with fails.
			fail(sim, "nvme5")
			fail(sim, "nvme7")

			rekeyed, err := sim.rekeyer().Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
			if !errors.Is(err, ErrRekeyedPathDown) {
				t.Fatalf("Refresh = %v, want ErrRekeyedPathDown", err)
			}
			if len(rekeyed) != 1 {
				t.Fatalf("rekeyed %v, want only the controller that failed", rekeyed)
			}
			other := nvme.ControllerID("nvme7")
			if rekeyed[0] == other {
				other = "nvme5"
			}
			if sim.written[other] {
				t.Errorf("%s was written after %s failed to come back: %v", other, rekeyed[0], sim.events)
			}
			if secret, ctrlSecret := heldKeys(t, root, string(other)); secret != oldSecret || ctrlSecret != oldCtrlSecret {
				t.Errorf("%s lost the key it was connected with", other)
			}
		})
	}
}

// setState puts ctrl of the tree at root in the kernel state state.
func setState(t *testing.T, root, ctrl, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "class", "nvme", ctrl, "state"), []byte(state+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A path that is down still needs the new key, and more than any other: its
// next reconnect presents the key it holds, and the target that switched
// refuses the old one. Rocky 9.5 retries the refused key until ctrl_loss_tmo
// and then removes the controller, 6.12 removes it at once. So every down
// path is written, and none is waited for: a down path carries no I/O, and
// its reconnect, not the write, authenticates it. A controller that is being
// deleted, or is dead, never authenticates again and is left alone. The state
// is read from sysfs.
func TestRefresh_GivesEveryDownPathTheKey(t *testing.T) {
	for state, want := range map[string]bool{
		"connecting":       true,
		"resetting":        true,
		"deleting":         false,
		"deleting (no IO)": false,
		"dead":             false,
	} {
		t.Run(state, func(t *testing.T) {
			root := loadSysfs(t, "healthy")
			for _, ctrl := range []string{"nvme5", "nvme7"} {
				authenticate(t, root, ctrl, oldSecret, oldCtrlSecret)
				setState(t, root, ctrl, state)
			}

			rekeyed, err := fast(nil).Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
			if err != nil {
				t.Fatalf("Refresh with every path %s: %v", state, err)
			}
			if got := len(rekeyed) == 2; got != want || (!want && len(rekeyed) != 0) {
				t.Fatalf("rekeyed %v with every path %s, want both: %v", rekeyed, state, want)
			}
			for _, ctrl := range []string{"nvme5", "nvme7"} {
				secret, ctrlSecret := heldKeys(t, root, ctrl)
				if got := secret == newSecret && ctrlSecret == newCtrlSecret; got != want {
					t.Errorf("%s %s holds the new keys: %v, want %v", ctrl, state, got, want)
				}
			}
		})
	}
}

// addController gives the subsystem of the tree at root another controller,
// to, a copy of its controller from, for the tests that need three paths.
func addController(t *testing.T, root, subsystem, from, to string) {
	t.Helper()
	for _, dir := range []struct{ src, dst string }{
		{filepath.Join(root, "class", "nvme", from), filepath.Join(root, "class", "nvme", to)},
		{
			filepath.Join(root, "class", "nvme-subsystem", subsystem, from),
			filepath.Join(root, "class", "nvme-subsystem", subsystem, to),
		},
	} {
		entries, err := os.ReadDir(dir.src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir.dst, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir.src, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir.dst, e.Name()), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// threePaths is the healthy tree with a third controller, nvme8, on the shared
// subsystem, every controller holding the old keys, and the subsystem's
// controllers in the order the resolver lists them.
func threePaths(t *testing.T) (root string, ctrls []nvme.ControllerID) {
	t.Helper()
	root = loadSysfs(t, "healthy")
	addController(t, root, "nvme-subsys5", "nvme7", "nvme8")
	for _, ctrl := range []string{"nvme5", "nvme7", "nvme8"} {
		authenticate(t, root, ctrl, oldSecret, oldCtrlSecret)
	}
	sub, err := subsystemsOf(root).ByNQN(context.Background(), sharedNQN)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range sub.Controllers {
		ctrls = append(ctrls, c.ID)
	}
	if len(ctrls) != 3 {
		t.Fatalf("the shared subsystem has controllers %v, want three", ctrls)
	}
	return root, ctrls
}

// With paths down and paths live, the down ones are written first, since
// their write takes nothing away, and the live ones after them, one at a
// time: the second live one is not written until the first is live again.
// The down path, listed last, is not waited for; it stays connecting, and a
// wait for it would end the refresh with ErrRekeyedPathDown.
func TestRefresh_WritesTheDownPathsFirstThenTheLiveOnesOneAtATime(t *testing.T) {
	root, ctrls := threePaths(t)
	sim := newPathSim("live", "connecting", "connecting")
	down := ctrls[2]
	sim.down[down] = true

	rekeyed, err := sim.rekeyer().Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if want := []nvme.ControllerID{down, ctrls[0], ctrls[1]}; !slices.Equal(rekeyed, want) {
		t.Fatalf("rekeyed %v, want %v: the down path first, then the live ones", rekeyed, want)
	}
	downWritten := sim.index("write " + string(down) + " dhchap_ctrl_secret")
	for _, live := range ctrls[:2] {
		if i := sim.index("write " + string(live) + " dhchap_secret"); i < downWritten {
			t.Errorf("live %s was written before down %s: %v", live, down, sim.events)
		}
	}
	back := sim.index("live " + string(ctrls[0]))
	if back < 0 || sim.index("write "+string(ctrls[1])+" dhchap_secret") < back {
		t.Errorf("%s was written before %s was live again: %v", ctrls[1], ctrls[0], sim.events)
	}
	for _, ctrl := range ctrls {
		if secret, ctrlSecret := heldKeys(t, root, string(ctrl)); secret != newSecret || ctrlSecret != newCtrlSecret {
			t.Errorf("%s does not hold the new keys", ctrl)
		}
	}
}

// A live path that goes down while an earlier one is waited for is written as
// a down one when its turn comes: it is not waited for, since it went down on
// its own, and waiting would take it for a path whose key was refused.
func TestRefresh_ALivePathThatWentDownMeanwhileIsWrittenAsADownOne(t *testing.T) {
	root, ctrls := threePaths(t)
	sim := newPathSim("live", "connecting")
	sim.onWrite = func(ctrl nvme.ControllerID) {
		if ctrl == ctrls[0] {
			sim.down[ctrls[1]] = true
		}
	}

	rekeyed, err := sim.rekeyer().Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(rekeyed) != 3 {
		t.Errorf("rekeyed %v, want all three controllers", rekeyed)
	}
	if secret, _ := heldKeys(t, root, string(ctrls[1])); secret != newSecret {
		t.Errorf("%s, down when its turn came, was not given the new key", ctrls[1])
	}
}

// A write to a down path can fail, the controller having been removed since
// the subsystem was read, or the kernel refusing it. That path is no worse off
// than before, and the others are not held back: the live ones are still
// rekeyed, and the refresh reports the failure, naming the controller, so its
// caller tries again.
func TestRefresh_ADownPathWhoseWriteFailsHoldsNothingBack(t *testing.T) {
	root := loadSysfs(t, "healthy")
	for _, ctrl := range []string{"nvme5", "nvme7"} {
		authenticate(t, root, ctrl, oldSecret, oldCtrlSecret)
	}
	sim := newPathSim("live", "connecting")
	sim.down["nvme7"] = true
	sim.failWrite["nvme7"] = errors.New("invalid argument")

	rekeyed, err := sim.rekeyer().Refresh(context.Background(), subsystemsOf(root), sharedNQN, rotatedKeys)
	if err == nil {
		t.Fatal("a refresh whose write to a down path failed reported success")
	}
	if errors.Is(err, ErrRekeyedPathDown) {
		t.Errorf("a failed write to a path that was down is reported as a refused key: %v", err)
	}
	if !strings.Contains(err.Error(), "nvme7") || !strings.Contains(err.Error(), "dhchap_secret") {
		t.Errorf("the error does not name the down controller and the attribute: %v", err)
	}
	if !slices.Equal(rekeyed, []nvme.ControllerID{"nvme5"}) {
		t.Errorf("rekeyed %v, want the live nvme5", rekeyed)
	}
	if secret, ctrlSecret := heldKeys(t, root, "nvme5"); secret != newSecret || ctrlSecret != newCtrlSecret {
		t.Error("the live nvme5 was not rekeyed after the down nvme7's write failed")
	}
}
