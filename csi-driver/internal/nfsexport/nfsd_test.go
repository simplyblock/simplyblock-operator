// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package nfsexport

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	export "github.com/simplyblock/atlas/nfsexport"
)

// fakeExportAssembler is the inner delegate nfsdAssembler wraps.
type fakeExportAssembler struct {
	checked  int
	checkErr error
}

func (f *fakeExportAssembler) Create(context.Context, export.Spec) error { return nil }
func (f *fakeExportAssembler) Delete(context.Context, export.Spec) error { return nil }
func (f *fakeExportAssembler) Check(context.Context, export.Spec) error {
	f.checked++
	return f.checkErr
}

// validateThreadCount is checkNFSDThreads' decision, pulled out so it is
// testable without a real /proc/fs/nfsd, which a sandbox does not have.
func TestValidateThreadCount(t *testing.T) {
	cases := []struct {
		name    string
		data    string
		wantErr bool
	}{
		{"running", "8\n", false},
		{"zero threads", "0", true},
		{"negative reads as unhealthy, not a crash", "-1", true},
		{"not a number", "not-a-number", true},
		{"empty", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateThreadCount([]byte(c.data))
			if (err != nil) != c.wantErr {
				t.Errorf("validateThreadCount(%q) error = %v, wantErr %v", c.data, err, c.wantErr)
			}
		})
	}
}

// ensureNFSDThreads reports whether it started the threads, which is what
// EnsureNFSD uses to decide whether a fresh thread pool needs selfCheckNFSD
// before anything else can reach it: a sandbox has no /proc/fs/nfsd, so this
// always takes the "start" path.
func TestEnsureNFSDThreadsReportsThatItStarted(t *testing.T) {
	var calls []string
	run := func(_ context.Context, name string, _ ...string) ([]byte, int, error) {
		calls = append(calls, name)
		return nil, 0, nil
	}
	started, err := ensureNFSDThreads(context.Background(), run)
	if err != nil {
		t.Fatalf("ensureNFSDThreads: %v", err)
	}
	if !started {
		t.Error("started = false, want true: a sandbox has no nfsdControl file to read as already running")
	}
	if len(calls) != 1 || calls[0] != "rpc.nfsd" {
		t.Errorf("calls = %v, want exactly one call to rpc.nfsd", calls)
	}
}

// selfCheckNFSD exists because a freshly started nfsd can pass every other
// check here and still never answer -- see its own package comment. It
// reports that by trying a real, but bounded, mount of nfsd's pseudo-root.
func TestSelfCheckNFSDFailsWhenNFSDNeverAnswers(t *testing.T) {
	run := func(_ context.Context, name string, _ ...string) ([]byte, int, error) {
		if name == "mount" {
			// What a soft mount's own bounded give-up looks like: a non-zero
			// exit, not an error running the command at all.
			return []byte("mount.nfs4: Connection timed out"), 32, nil
		}
		return nil, 0, nil
	}
	if err := selfCheckNFSD(context.Background(), run); err == nil {
		t.Fatal("selfCheckNFSD passed against a mount that reported nfsd never answered")
	}
}

func TestSelfCheckNFSDPassesAndCleansUpWhenNFSDAnswers(t *testing.T) {
	var calls []string
	run := func(_ context.Context, name string, _ ...string) ([]byte, int, error) {
		calls = append(calls, name)
		return nil, 0, nil
	}
	if err := selfCheckNFSD(context.Background(), run); err != nil {
		t.Fatalf("selfCheckNFSD: %v", err)
	}
	if len(calls) != 2 || calls[0] != "mount" || calls[1] != "umount" {
		t.Errorf("calls = %v, want exactly a mount then an umount", calls)
	}
}

// nfsd is checked before the export sitting on it: an export cannot be well
// served by a kernel NFS server with no threads running, whatever its own
// mount and export-table state says. A sandbox has no /proc/fs/nfsd, so this
// also pins that the failure is reported rather than panicking past it.
func TestCheckFailsClosedWithoutReachingInnerWhenNFSDsControlFileIsAbsent(t *testing.T) {
	inner := &fakeExportAssembler{}
	assembler := nfsdAssembler{inner: inner}

	err := assembler.Check(context.Background(), export.Spec{Path: "/var/lib/simplyblock/exports/x"})
	if err == nil {
		t.Fatal("Check passed with no nfsd control filesystem present")
	}
	if !strings.Contains(err.Error(), "nfsd") {
		t.Errorf("error = %q, want it to name nfsd as the cause", err.Error())
	}
	if inner.checked != 0 {
		t.Errorf("inner.Check was reached %d times; nfsd's own health should have refused first", inner.checked)
	}
}

// fakeProcessEnv makes the test binary sleep instead of running tests, which
// is how startFakeProcess's copy of it stays up.
const fakeProcessEnv = "NFSEXPORT_FAKE_PROCESS"

// TestMain lets the test binary stand in for a long-running daemon when
// startFakeProcess runs a copy of it.
func TestMain(m *testing.M) {
	if os.Getenv(fakeProcessEnv) != "" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// startFakeProcess launches a process whose kernel comm is name, by copying
// this test binary to a temp path under that name and executing it there.
// /proc/pid/comm reflects the executed file's own basename, not argv[0], so
// this is the one portable way to make a process idmapdRunning would actually
// find, without needing a real rpc.idmapd on the test machine. The test
// binary rather than sleep: a multicall sleep (uutils, busybox) copied under
// another name refuses to run.
func startFakeProcess(t *testing.T, name string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Skipf("no test binary to fake a process with: %v", err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatalf("reading %s: %v", self, err)
	}
	fake := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(fake, data, 0o755); err != nil {
		t.Fatalf("writing %s: %v", fake, err)
	}
	cmd := exec.Command(fake)
	cmd.Env = append(os.Environ(), fakeProcessEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", fake, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
}

// Regression: 2026-11-18-ubuntu-2604-uutils. Ubuntu 26.04 runners ship uutils
// coreutils, whose sleep is one multicall binary that picks the utility from
// its own name. Copied as rpc.idmapd it refused to run and exited, so
// whether the "already running" tests saw it was a race they lost on every CI
// run. The fake has to stay up for as long as a test looks at it.
func TestAFakeProcessKeepsRunning(t *testing.T) {
	startFakeProcess(t, "rpc.idmapd")
	waitForProcessRunning(t, "rpc.idmapd", true)
	time.Sleep(300 * time.Millisecond)
	if running, err := processRunning("rpc.idmapd"); err != nil || !running {
		t.Errorf("processRunning(rpc.idmapd) = %v, %v 300ms after it started, want it still running", running, err)
	}
}

// processStatusIsZombie is processRunning's decision, pulled out so it is
// testable against a "State:" line directly rather than a live zombie.
func TestProcessStatusIsZombie(t *testing.T) {
	cases := []struct {
		name   string
		status string
		want   bool
	}{
		{"running", "Name:\tsleep\nState:\tR (running)\n", false},
		{"sleeping", "Name:\tsleep\nState:\tS (sleeping)\n", false},
		{"zombie", "Name:\trpc.idmapd\nState:\tZ (zombie)\n", true},
		{"no state line", "Name:\tsleep\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := processStatusIsZombie([]byte(c.status)); got != c.want {
				t.Errorf("processStatusIsZombie(%q) = %v, want %v", c.status, got, c.want)
			}
		})
	}
}

// startFakeZombie launches a process under the given comm that exits
// immediately, and deliberately never reaps it, producing a genuine zombie:
// the same state idmapd's own double-fork daemonizing left behind live, on a
// host where processRunning's earlier, comm-only check kept reporting the
// dead process as present.
func startFakeZombie(t *testing.T, name string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("zombie state is a Linux /proc concept, which %s does not have", runtime.GOOS)
	}
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("no true binary on PATH to fake a process with: %v", err)
	}
	data, err := os.ReadFile(truePath)
	if err != nil {
		t.Fatalf("reading %s: %v", truePath, err)
	}
	fake := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(fake, data, 0o755); err != nil {
		t.Fatalf("writing %s: %v", fake, err)
	}
	cmd := exec.Command(fake)
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", fake, err)
	}
	// No Wait(): the process exits on its own almost immediately, and stays
	// a zombie, unreaped, for exactly as long as nothing calls Wait() on it
	// -- which is the point.
	t.Cleanup(func() { _ = cmd.Wait() })
}

// waitForProcessRunning polls processRunning(comm) until it reports want, or
// fails the test: Start() returns once the fork succeeds, not once exec() has
// replaced the image and the kernel has set comm, and killing a process is
// exactly as asynchronous from the caller's side.
func waitForProcessRunning(t *testing.T, comm string, want bool) {
	t.Helper()
	// processRunning reads /proc, which only Linux has; nfsd itself is
	// Linux-only in production, but a contributor's own machine is not.
	if runtime.GOOS != "linux" {
		t.Skipf("processRunning reads /proc, which %s does not have", runtime.GOOS)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		running, err := processRunning(comm)
		if err != nil {
			t.Fatalf("processRunning(%q): %v", comm, err)
		}
		if running == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("processRunning(%q) still reports %v after 2s, want %v", comm, running, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The one signal available without a pidfile or shelling out to pgrep/ps:
// scanning /proc for a process whose comm matches.
func TestProcessRunningDetectsARealProcessByComm(t *testing.T) {
	waitForProcessRunning(t, "rpc.idmapd", false)
	startFakeProcess(t, "rpc.idmapd")
	waitForProcessRunning(t, "rpc.idmapd", true)
}

// Found live: idmapd's own daemonizing fork left the exec'd process a
// zombie, its comm entry intact, and processRunning reported it present from
// that entry alone -- so ensureIdmapd never started a replacement for a
// process that was, in fact, dead. A zombie with a matching comm must read
// as not running.
func TestProcessRunningIgnoresAZombie(t *testing.T) {
	waitForProcessRunning(t, "rpc.idmapd", false)
	startFakeZombie(t, "rpc.idmapd")
	waitForProcessRunning(t, "rpc.idmapd", false)
}

// ensureIdmapd starts rpc.idmapd exactly when processRunning says it is
// missing -- both directions matter: a start that never happens leaves the
// client hanging (§ package comment), and a start that always happens leaks
// one idmapd per reconcile, since EnsureNFSD runs before every assembly and
// idmapd itself does not refuse a second copy.
func TestEnsureIdmapdStartsItWhenNotRunning(t *testing.T) {
	waitForProcessRunning(t, "rpc.idmapd", false)

	var calls []string
	run := func(_ context.Context, name string, _ ...string) ([]byte, int, error) {
		calls = append(calls, name)
		return nil, 0, nil
	}
	if err := ensureIdmapd(context.Background(), run); err != nil {
		t.Fatalf("ensureIdmapd: %v", err)
	}
	if len(calls) != 1 || calls[0] != "rpc.idmapd" {
		t.Errorf("calls = %v, want exactly one call to rpc.idmapd", calls)
	}
}

func TestEnsureIdmapdSkipsStartingItWhenAlreadyRunning(t *testing.T) {
	startFakeProcess(t, "rpc.idmapd")
	waitForProcessRunning(t, "rpc.idmapd", true)

	run := func(_ context.Context, name string, _ ...string) ([]byte, int, error) {
		t.Fatalf("run was called with %q; ensureIdmapd should have found the existing process first", name)
		return nil, 0, nil
	}
	if err := ensureIdmapd(context.Background(), run); err != nil {
		t.Fatalf("ensureIdmapd: %v", err)
	}
}

// ensureNfsdcld mirrors ensureIdmapd's own idempotency, and separately pins
// the one thing that makes nfsdcld's absence dangerous rather than merely
// wasteful: it has to run before nfsd's threads do (EnsureNFSD's own
// ordering), which these tests cannot see from here -- that ordering is what
// § ensureNfsdcld's package comment is about, not something a unit test on
// the function alone can assert.
func TestEnsureNfsdcldStartsItWhenNotRunning(t *testing.T) {
	waitForProcessRunning(t, "nfsdcld", false)

	var calls []string
	run := func(_ context.Context, name string, _ ...string) ([]byte, int, error) {
		calls = append(calls, name)
		return nil, 0, nil
	}
	if err := ensureNfsdcld(context.Background(), run); err != nil {
		t.Fatalf("ensureNfsdcld: %v", err)
	}
	if len(calls) != 1 || calls[0] != "nfsdcld" {
		t.Errorf("calls = %v, want exactly one call to nfsdcld", calls)
	}
}

func TestEnsureNfsdcldSkipsStartingItWhenAlreadyRunning(t *testing.T) {
	startFakeProcess(t, "nfsdcld")
	waitForProcessRunning(t, "nfsdcld", true)

	run := func(_ context.Context, name string, _ ...string) ([]byte, int, error) {
		t.Fatalf("run was called with %q; ensureNfsdcld should have found the existing process first", name)
		return nil, 0, nil
	}
	if err := ensureNfsdcld(context.Background(), run); err != nil {
		t.Fatalf("ensureNfsdcld: %v", err)
	}
}
