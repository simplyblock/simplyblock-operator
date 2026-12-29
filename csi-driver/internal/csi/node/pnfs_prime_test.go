// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Priming a pNFS client's device lookup: which staging mounts need a probe.

package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/simplyblock/atlas/nfsclient"
	export "github.com/simplyblock/atlas/nfsexport"
)

const (
	primeDriver  = "csi.simplyblock.io"
	stagingMount = "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.simplyblock.io/9d88/globalmount/c:p:6e17"
)

var errProbeForTest = errors.New("probe failed")

func pnfsMount(path string, connects uint64) nfsclient.Mount {
	return nfsclient.Mount{
		MountPoint: path, FSType: "nfs4", LayoutTypes: []string{"LAYOUT_SCSI"}, Connects: connects,
	}
}

// A staging mount is probed when first seen: this process may have restarted
// while the server did, and a probe that finds the device cached costs a write.
func TestAStagingMountIsPrimedWhenFirstSeen(t *testing.T) {
	p := newLayoutPrimer(primeDriver)
	if got := p.due([]nfsclient.Mount{pnfsMount(stagingMount, 6)}); !slices.Equal(got, []string{stagingMount}) {
		t.Errorf("due = %q, want the staging mount", got)
	}
}

// A reconnect is how a server restart shows on the client, and the restart
// drops the client's cached devices.
func TestAStagingMountIsPrimedAgainAfterAReconnect(t *testing.T) {
	p := newLayoutPrimer(primeDriver)
	p.done(p.due([]nfsclient.Mount{pnfsMount(stagingMount, 6)})[0], nil)

	if got := p.due([]nfsclient.Mount{pnfsMount(stagingMount, 6)}); len(got) != 0 {
		t.Errorf("due = %q without a reconnect, want nothing", got)
	}
	if got := p.due([]nfsclient.Mount{pnfsMount(stagingMount, 7)}); !slices.Equal(got, []string{stagingMount}) {
		t.Errorf("due = %q after a reconnect, want the staging mount", got)
	}
}

// A probe blocks for as long as the server's grace period, so a second one is
// not started beside it.
func TestAProbeStillRunningIsNotStartedTwice(t *testing.T) {
	p := newLayoutPrimer(primeDriver)
	p.due([]nfsclient.Mount{pnfsMount(stagingMount, 6)})
	if got := p.due([]nfsclient.Mount{pnfsMount(stagingMount, 7)}); len(got) != 0 {
		t.Errorf("due = %q while the probe runs, want nothing", got)
	}
}

// A probe that failed is retried on the next pass, even without a reconnect.
func TestAFailedProbeIsRetried(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	p.done(p.due([]nfsclient.Mount{pnfsMount(stagingMount, 6)})[0], errProbeForTest)
	clock.advance(primeInterval)
	if got := p.due([]nfsclient.Mount{pnfsMount(stagingMount, 6)}); !slices.Equal(got, []string{stagingMount}) {
		t.Errorf("due = %q after a failed probe, want the staging mount", got)
	}
}

// Only this driver's pNFS staging mounts are probed: a pod's bind of one shares
// its client, another driver's mount is not ours to write to, and a mount with
// no layout has no device to resolve.
func TestOnlyThisDriversPNFSStagingMountsArePrimed(t *testing.T) {
	plain := pnfsMount("/var/lib/kubelet/plugins/kubernetes.io/csi/csi.simplyblock.io/aa/globalmount/x", 1)
	plain.LayoutTypes = nil
	mounts := []nfsclient.Mount{
		pnfsMount("/var/lib/kubelet/pods/1e98/volumes/kubernetes.io~csi/pvc-f117/mount", 1),
		pnfsMount("/var/lib/kubelet/plugins/kubernetes.io/csi/nfs.csi.k8s.io/bb/globalmount", 1),
		plain,
	}
	if got := newLayoutPrimer(primeDriver).due(mounts); len(got) != 0 {
		t.Errorf("due = %q, want nothing", got)
	}
}

// primeLayout is what makes the block layout usable from a pod at all.
//
// The client resolves the layout's device by opening
// /dev/disk/by-id/nvme-eui.<nguid>, and it resolves that path in the mount
// namespace of whichever process triggered the I/O. A pod's /dev is the minimal
// one kubelet builds, with no disk/ in it, so a layout first requested by the
// application can never resolve, and the failure is expensive: the device is
// marked unavailable for two minutes and the layout's read-write fail bit is
// set, so everything afterward bypasses pNFS and routes through the metadata
// server.
//
// The node plugin's own container mounts the host's /dev. Touching the mount
// here, before any pod does, puts the resolution in a namespace where it
// succeeds and leaves the device cached for every later reader.
func TestPrimeLayoutTouchesTheMountAndLeavesNothingBehind(t *testing.T) {
	staging := t.TempDir()

	if err := primeLayout(context.Background(), staging); err != nil {
		t.Fatalf("primeLayout: %v", err)
	}

	entries, err := os.ReadDir(staging)
	if err != nil {
		t.Fatalf("reading the staging path: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("priming left %v behind; the export is the user's filesystem", names)
	}
}

// A staging path that cannot be written is reported rather than hidden, but it
// is the caller that decides what to do about it.
func TestPrimeLayoutReportsAnUnwritableMount(t *testing.T) {
	if err := primeLayout(context.Background(), "/nonexistent/staging/path"); err == nil {
		t.Error("priming an unwritable mount reported success")
	}
}

// A stage that has already given up does not start I/O on the mount it gave up
// on. The file operations are plain syscalls and cannot be interrupted once
// begun, so the only useful place to look at the context is before them.
func TestPrimeLayoutRespectsACanceledStage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	staging := t.TempDir()
	if err := primeLayout(ctx, staging); err == nil {
		t.Fatal("priming ran for a stage that had already been canceled")
	}
	entries, err := os.ReadDir(staging)
	if err != nil {
		t.Fatalf("reading the staging path: %v", err)
	}
	if len(entries) != 0 {
		t.Error("priming touched the mount despite the cancellation")
	}
}

// openProbeRecording replaces how the probe is opened for one test, recording
// each open's flags and holding it until release is closed.
func openProbeRecording(t *testing.T, release <-chan struct{}) (opened chan int) {
	t.Helper()
	opened = make(chan int, 8)
	real := openProbe
	openProbe = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		opened <- flag
		<-release
		return real(name, flag, perm)
	}
	t.Cleanup(func() { openProbe = real })
	return opened
}

// Regression: 2026-10-10-pnfs-probe-truncate-self-recall (pnfs-1791629269). A
// truncating open of a probe file this client already held a layout on sent a
// SETATTR to size 0. The server recalls every layout on a size change, this
// client's own included, and answered NFS4ERR_DELAY until it came back, which
// it never did while the truncate held the inode. So the probe must never
// change the file's size. A probe another node left behind, larger than the
// one block written here, is held open across the probe and keeps its size.
func TestPrimeLayoutNeverChangesAnExistingProbesSize(t *testing.T) {
	staging := t.TempDir()
	const leftBehind = 8192
	held, err := os.OpenFile(filepath.Join(staging, export.LayoutProbeName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("creating the probe another node left behind: %v", err)
	}
	defer func() { _ = held.Close() }()
	if _, err := held.Write(make([]byte, leftBehind)); err != nil {
		t.Fatalf("writing it: %v", err)
	}

	if err := primeLayout(context.Background(), staging); err != nil {
		t.Fatalf("primeLayout: %v", err)
	}

	info, err := held.Stat()
	if err != nil {
		t.Fatalf("stat through the held handle: %v", err)
	}
	if info.Size() != leftBehind {
		t.Errorf("the probe's size went from %d to %d: priming resized the file", leftBehind, info.Size())
	}
}

// Regression: 2026-10-10-pnfs-probe-truncate-self-recall (pnfs-1791629269). A
// stage's probe and the background loop's probed one mount at once: one held
// the inode while the other's layout had to be returned. Probes of one mount
// run one after the other.
func TestProbesOfOneMountDoNotOverlap(t *testing.T) {
	release := make(chan struct{})
	opened := openProbeRecording(t, release)
	staging := t.TempDir()

	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- primeLayout(context.Background(), staging) }()
	}
	<-opened
	select {
	case <-opened:
		t.Error("a second probe of the same mount started while the first was running")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Errorf("primeLayout: %v", err)
		}
	}
}

// A stage that gives up while its probe waits behind another probe of the same
// mount starts no I/O once the first is done.
func TestAProbeCanceledWhileWaitingDoesNotStart(t *testing.T) {
	release := make(chan struct{})
	opened := openProbeRecording(t, release)
	staging := t.TempDir()

	first := make(chan error, 1)
	go func() { first <- primeLayout(context.Background(), staging) }()
	<-opened

	ctx, cancel := context.WithCancel(context.Background())
	second := make(chan error, 1)
	go func() { second <- primeLayout(ctx, staging) }()
	// The second probe is queued on the mount's lock by now; nothing it does
	// before the lock can be observed from here.
	time.Sleep(100 * time.Millisecond)
	cancel()
	close(release)

	if err := <-first; err != nil {
		t.Errorf("first primeLayout: %v", err)
	}
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Errorf("second primeLayout = %v, want context.Canceled", err)
	}
	select {
	case <-opened:
		t.Error("the canceled probe opened the probe file after the first finished")
	default:
	}
}

// Different mounts are different servers' state, and one slow probe must not
// hold up another mount's stage.
func TestProbesOfDifferentMountsRunTogether(t *testing.T) {
	release := make(chan struct{})
	opened := openProbeRecording(t, release)

	errs := make(chan error, 2)
	for _, staging := range []string{t.TempDir(), t.TempDir()} {
		go func() { errs <- primeLayout(context.Background(), staging) }()
	}
	for range 2 {
		select {
		case <-opened:
		case <-time.After(2 * time.Second):
			t.Fatal("a probe of one mount waited for a probe of another")
		}
	}
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Errorf("primeLayout: %v", err)
		}
	}
}

// writesCounting replaces the probe's view of its mount's WRITE count for one
// test: each call returns the next value of counts.
func writesCounting(t *testing.T, counts ...int64) {
	t.Helper()
	real := mountWrites
	i := 0
	mountWrites = func(string) (int64, bool) {
		if i >= len(counts) {
			return counts[len(counts)-1], true
		}
		i++
		return counts[i-1], true
	}
	t.Cleanup(func() { mountWrites = real })
}

// Regression: 2026-10-11-probe-in-grace-takes-no-layout (pnfs-1791662135). A
// probe that ran during the restarted server's grace period was refused its
// layout, so its write went through the metadata server, and it still reported
// success. The application's later lookup of the device failed in its own
// mount namespace and kept failing until the next restart. A probe whose write
// reached the server as an NFS WRITE took no layout, and says so.
func TestAProbeWhoseWriteWentThroughTheServerTookNoLayout(t *testing.T) {
	writesCounting(t, 17, 18)
	if err := primeLayout(context.Background(), t.TempDir()); err == nil {
		t.Error("a probe whose write went through the metadata server reported success")
	}
}

func TestAProbeWhoseWriteBypassedTheServerTookItsLayout(t *testing.T) {
	writesCounting(t, 17, 17)
	if err := primeLayout(context.Background(), t.TempDir()); err != nil {
		t.Errorf("primeLayout = %v, want success: no NFS WRITE was issued", err)
	}
}

// namespaceIdentityReturning replaces namespaceIdentity for one test: it looks
// up a canned (nguid, devicePath) by volume ID, and reports not-found for
// anything else.
func namespaceIdentityReturning(t *testing.T, known map[string][2]string) {
	t.Helper()
	real := namespaceIdentity
	namespaceIdentity = func(_ context.Context, volumeID, _ string) (string, string, error) {
		id, ok := known[volumeID]
		if !ok {
			return "", "", fmt.Errorf("no device attached for %s", volumeID)
		}
		return id[0], id[1], nil
	}
	t.Cleanup(func() { namespaceIdentity = real })
}

// deviceAliasRecording replaces deviceAlias for one test, recording every call
// instead of writing under /dev/disk/by-id, which a test cannot do.
func deviceAliasRecording(t *testing.T) *[]string {
	t.Helper()
	var calls []string
	real := deviceAlias
	deviceAlias = func(nguid, devicePath string) (string, error) {
		calls = append(calls, nguid+"@"+devicePath)
		return "", nil
	}
	t.Cleanup(func() { deviceAlias = real })
	return &calls
}

// The alias check runs every tick for every live staging mount, independent
// of whether that mount's transport reconnected. This is what closes issue
// 10 (pNFS-10): ensureDeviceAlias used to run only once, at stage, so a
// device node that changed under an already-staged volume (background path
// repair, a healed stack -- never a reconnect this loop's own gate sees)
// left a stale or missing alias until the pod was rescheduled.
func TestReconcileDeviceAliasesRunsEveryTickRegardlessOfReconnect(t *testing.T) {
	namespaceIdentityReturning(t, map[string][2]string{
		"c:p:6e17": {"deadbeef", "/dev/nvme2n1"},
	})
	calls := deviceAliasRecording(t)
	p := newLayoutPrimer(primeDriver)
	mounts := []nfsclient.Mount{pnfsMount(stagingMount, 6)}

	reconcileDeviceAliases(context.Background(), p, mounts)
	reconcileDeviceAliases(context.Background(), p, mounts) // no reconnect between these two ticks

	if len(*calls) != 2 {
		t.Fatalf("alias refreshed %d times over two ticks with no reconnect, want 2: %v", len(*calls), *calls)
	}
	for _, c := range *calls {
		if c != "deadbeef@/dev/nvme2n1" {
			t.Errorf("refreshed with %q, want deadbeef@/dev/nvme2n1", c)
		}
	}
}

// Only this driver's own pNFS staging mounts are reconciled, the same filter
// due() uses: another driver's mount is not ours to alias.
func TestReconcileDeviceAliasesSkipsMountsNotOwnedByThisDriver(t *testing.T) {
	namespaceIdentityReturning(t, map[string][2]string{}) // nothing should ever be looked up
	calls := deviceAliasRecording(t)
	p := newLayoutPrimer(primeDriver)
	other := pnfsMount("/var/lib/kubelet/plugins/kubernetes.io/csi/nfs.csi.k8s.io/bb/globalmount/vol", 1)

	reconcileDeviceAliases(context.Background(), p, []nfsclient.Mount{other})

	if len(*calls) != 0 {
		t.Errorf("refreshed an alias for another driver's mount: %v", *calls)
	}
}

// A mount with no device currently attached -- total path loss, or a volume
// caught between reconnects -- is left alone rather than failing the whole
// pass or writing a bogus alias.
func TestReconcileDeviceAliasesSkipsAMountWithNoCurrentDevice(t *testing.T) {
	namespaceIdentityReturning(t, map[string][2]string{}) // the one mount below resolves to nothing
	calls := deviceAliasRecording(t)
	p := newLayoutPrimer(primeDriver)

	reconcileDeviceAliases(context.Background(), p, []nfsclient.Mount{pnfsMount(stagingMount, 6)})

	if len(*calls) != 0 {
		t.Errorf("refreshed an alias with no resolvable device: %v", *calls)
	}
}

// The volume ID a mount resolves against is the mount point's own last path
// segment, this driver's own staging-path convention (getStagingTargetPath),
// not something read back out of a stash -- a pNFS stage never records one.
func TestReconcileDeviceAliasesDerivesTheVolumeIDFromTheMountPoint(t *testing.T) {
	var got string
	real := namespaceIdentity
	namespaceIdentity = func(_ context.Context, volumeID, _ string) (string, string, error) {
		got = volumeID
		return "", "", errors.New("unused")
	}
	t.Cleanup(func() { namespaceIdentity = real })

	mounts := []nfsclient.Mount{pnfsMount(stagingMount, 6)}
	reconcileDeviceAliases(context.Background(), newLayoutPrimer(primeDriver), mounts)

	if got != "c:p:6e17" {
		t.Errorf("resolved volume ID %q, want c:p:6e17 (the mount point's last segment)", got)
	}
}

// primerClock is a clock a test moves by hand.
type primerClock struct{ t time.Time }

func (c *primerClock) now() time.Time          { return c.t }
func (c *primerClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func primerAt(clock *primerClock) *layoutPrimer {
	p := newLayoutPrimer(primeDriver)
	p.now = clock.now
	return p
}

// dataMount is the staging mount, its client having sent the given number of
// READs and WRITEs through the server.
func dataMount(connects uint64, reads, writes int64) nfsclient.Mount {
	m := pnfsMount(stagingMount, connects)
	m.Ops = map[string]int64{"READ": reads, "WRITE": writes}
	return m
}

// Regression: SFAM-2850. A fence that brought no reconnect left the client
// with a device it could not use, and every READ and WRITE of the mount went
// through the metadata server. The primer probed only after a reconnect, so
// nothing took the layout again from a namespace that can see the device.
func TestAPrimedMountIsProbedAgainWhenItsDataGoesThroughTheServer(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	p.done(p.due([]nfsclient.Mount{dataMount(6, 10, 10)})[0], nil)

	clock.advance(dataReprobeInterval)
	if got := p.due([]nfsclient.Mount{dataMount(6, 900, 400)}); !slices.Equal(got, []string{stagingMount}) {
		t.Errorf("due = %q while the mount's data goes through the server, want the staging mount", got)
	}
}

// Some I/O goes through the server by design, unaligned direct I/O among it,
// so a mount whose probe took its layout is not probed on every pass.
func TestAMountIsProbedForItsDataAtMostOncePerInterval(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	p.done(p.due([]nfsclient.Mount{dataMount(6, 10, 10)})[0], nil)

	clock.advance(primeInterval)
	if got := p.due([]nfsclient.Mount{dataMount(6, 900, 400)}); len(got) != 0 {
		t.Errorf("due = %q %s after a probe that took its layout, want nothing", got, primeInterval)
	}
}

// A mount whose data stays on the device is not probed again.
func TestAMountWhoseDataStaysOffTheServerIsNotProbedAgain(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	p.done(p.due([]nfsclient.Mount{dataMount(6, 10, 10)})[0], nil)

	clock.advance(time.Hour)
	if got := p.due([]nfsclient.Mount{dataMount(6, 10, 10)}); len(got) != 0 {
		t.Errorf("due = %q with no data through the server, want nothing", got)
	}
}

func overduePaths(u []unusableLayout) []string {
	paths := make([]string, 0, len(u))
	for _, l := range u {
		paths = append(paths, l.Path)
	}
	return paths
}

// failProbes fails a probe of every mount due now.
func failProbes(p *layoutPrimer, mounts []nfsclient.Mount) {
	for _, path := range p.due(mounts) {
		p.done(path, errProbeForTest)
	}
}

// passWithData runs one primer pass over the staging mount, its data at
// reads and writes, and ends every probe it starts with err.
func passWithData(p *layoutPrimer, reads, writes int64, err error) {
	for _, path := range p.due([]nfsclient.Mount{dataMount(6, reads, writes)}) {
		p.done(path, err)
	}
}

// Regression: 2026-11-18-pnfs-probe-ok-data-through-mds (F-21 on dev-ocp). A
// pod writing unaligned O_DIRECT sent its I/O through the metadata server while
// every probe took its layout, and a node whose kernel cannot open the device
// does the same with every probe failing. Both cost the same, and only the I/O
// through the server says so.
func TestDataThroughTheServerForTheReportIntervalIsReportedWhateverTheProbesSay(t *testing.T) {
	for _, probeErr := range []error{nil, errProbeForTest} {
		clock := &primerClock{t: time.Unix(1_000_000, 0)}
		p := primerAt(clock)
		passWithData(p, 0, 0, nil)

		var writes int64
		var got []unusableLayout
		for elapsed := time.Duration(0); elapsed <= unusableReportAfter+primeInterval; elapsed += primeInterval {
			clock.advance(primeInterval)
			writes += 100
			passWithData(p, 0, writes, probeErr)
			got = append(got, p.overdue()...)
		}
		if !slices.Equal(overduePaths(got), []string{stagingMount}) {
			t.Fatalf("probe error %v: overdue = %q over %s of data through the server, want the staging mount once",
				probeErr, overduePaths(got), unusableReportAfter)
		}
		if got[0].Hung || got[0].For < unusableReportAfter || !errors.Is(got[0].ProbeErr, probeErr) {
			t.Errorf("probe error %v: report = %+v, want data through the server for %s or more and the last "+
				"probe's outcome", probeErr, got[0], unusableReportAfter)
		}
	}
}

// A mount whose probes fail while none of its data goes through the server
// costs nothing yet, and is not reported.
func TestFailingProbesWithoutDataThroughTheServerAreNotReported(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	for elapsed := time.Duration(0); elapsed <= 2*unusableReportAfter; elapsed += primeInterval {
		passWithData(p, 10, 10, errProbeForTest)
		if got := p.overdue(); len(got) != 0 {
			t.Fatalf("overdue = %q with no data through the server, want nothing", overduePaths(got))
		}
		clock.advance(primeInterval)
	}
}

// Data that stops going through the server ends the run, and nothing is
// reported for it.
func TestDataThatStopsGoingThroughTheServerIsNotReported(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	passWithData(p, 0, 0, nil)
	var writes int64
	for elapsed := time.Duration(0); elapsed < unusableReportAfter; elapsed += primeInterval {
		clock.advance(primeInterval)
		if elapsed < unusableReportAfter/2 {
			writes += 100
		}
		passWithData(p, 0, writes, nil)
		if got := p.overdue(); len(got) != 0 {
			t.Fatalf("overdue = %q after the data stopped, want nothing", overduePaths(got))
		}
	}
	clock.advance(unusableReportAfter)
	passWithData(p, 0, writes, nil)
	if got := p.overdue(); len(got) != 0 {
		t.Errorf("overdue = %q after the data stopped, want nothing", overduePaths(got))
	}
}

// Regression: 2026-11-18-pnfs-probe-ok-data-through-mds. A probe counts as
// failed whenever the mount's WRITE count grows under it, which a pod's own
// writes through the server cause, so the failed probe was retried on every
// pass: 201 probes in 400 seconds, each with its own LAYOUTGET. Retries back
// off to dataReprobeInterval.
func TestFailedProbesBackOff(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	probes := 0
	for elapsed := time.Duration(0); elapsed < 10*time.Minute; elapsed += primeInterval {
		probes += len(p.due([]nfsclient.Mount{dataMount(6, 10, 10)}))
		for path := range p.running {
			p.done(path, errProbeForTest)
		}
		clock.advance(primeInterval)
	}
	if limit := int(10*time.Minute/dataReprobeInterval) + 6; probes > limit {
		t.Errorf("%d probes in 10 minutes of failures, want at most %d", probes, limit)
	}
}

// A failed probe is retried at once after a reconnect, whatever the back-off:
// the server's grace period is when a probe has to be first.
func TestAReconnectRetriesAFailedProbeAtOnce(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	for range 5 {
		failProbes(p, []nfsclient.Mount{dataMount(6, 10, 10)})
		clock.advance(dataReprobeInterval)
	}
	failProbes(p, []nfsclient.Mount{dataMount(6, 10, 10)})
	clock.advance(primeInterval)
	if got := p.due([]nfsclient.Mount{dataMount(7, 10, 10)}); !slices.Equal(got, []string{stagingMount}) {
		t.Errorf("due = %q after a reconnect, want the staging mount", got)
	}
}

// Regression: 2026-11-18-pnfs-probe-hung (lab cluster 111). Under heavy I/O
// through the server the probe sat in uninterruptible sleep in unlinkat and
// never returned. The mount was never probed again and nothing said why.
func TestAProbeThatDoesNotReturnIsReportedOnce(t *testing.T) {
	clock := &primerClock{t: time.Unix(1_000_000, 0)}
	p := primerAt(clock)
	p.due([]nfsclient.Mount{dataMount(6, 10, 10)})

	var got []unusableLayout
	for elapsed := time.Duration(0); elapsed <= unusableReportAfter+time.Minute; elapsed += primeInterval {
		clock.advance(primeInterval)
		p.due([]nfsclient.Mount{dataMount(6, 10, 10)})
		got = append(got, p.overdue()...)
	}
	if !slices.Equal(overduePaths(got), []string{stagingMount}) {
		t.Fatalf("overdue = %q for a probe running %s, want the staging mount once",
			overduePaths(got), unusableReportAfter+time.Minute)
	}
	if !got[0].Hung {
		t.Errorf("report = %+v, want a hung probe", got[0])
	}
}
