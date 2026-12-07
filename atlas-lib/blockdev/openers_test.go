// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which processes hold a device open, and what the candidacy pass makes of it.
//
// The exclusive open finds every holder that excluded the others. These tests
// are about the holder that did not: SPDK opens a logical block device without
// O_EXCL, so the disk of a running storage node is one the kernel hands over,
// and the open files under /proc are what still find it.

package blockdev

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// heldByNobody is an opener reading for a host on which no process holds any
// device open.
func heldByNobody() (map[DeviceNumber][]Process, error) { return nil, nil }

// spdk is the process a running storage node shows in /proc: SPDK's main thread
// is reactor_0, and its comm is what the process is called.
var spdk = Process{PID: 4182, Command: "reactor_0"}

// heldOpenBy is an opener reading that reports the given holders.
func heldOpenBy(held map[DeviceNumber][]Process) ProcessReader {
	return func() (map[DeviceNumber][]Process, error) { return held, nil }
}

func TestReadUsageReportsAProcessHoldingADeviceOpen(t *testing.T) {
	cfg, disks := usageHost(t)

	// SPDK holds the free SAS disk, and a database holds the boot disk's root
	// partition by its device node. Neither excluded anyone, so the exclusive
	// open hands both over.
	postgres := Process{PID: 77, Command: "postgres"}
	usage, err := ReadUsage(cfg, disks, free, heldOpenBy(map[DeviceNumber][]Process{
		{8, 16}:  {spdk},
		{259, 4}: {postgres},
	}))
	if err != nil {
		t.Fatalf("read the usage: %v", err)
	}

	if got := usage["sdb"].OpenBy; !slices.Equal(got, []Process{spdk}) {
		t.Errorf("sdb is held open by %v, want %v", got, []Process{spdk})
	}
	if !usage["sdb"].InUse() {
		t.Error("a device a process holds open was not reported in use")
	}
	if got := usage["nvme1n1p2"].OpenBy; !slices.Equal(got, []Process{postgres}) {
		t.Errorf("nvme1n1p2 is held open by %v, want %v", got, []Process{postgres})
	}
	// The disk is what a run decides about, and the partition a process holds
	// goes with it.
	if got := usage["nvme1n1"].OpenBy; !slices.Equal(got, []Process{postgres}) {
		t.Errorf("nvme1n1, whose partition postgres holds, is held open by %v, want %v",
			got, []Process{postgres})
	}
	if got := usage["nvme0n1"]; len(got.OpenBy) > 0 || got.OpenersErr != nil {
		t.Errorf("nvme0n1, which nothing holds, reads as held by %v (%v)", got.OpenBy, got.OpenersErr)
	}
}

func TestReadUsageCountsAProcessHoldingADiskAndItsPartitionOnce(t *testing.T) {
	cfg, disks := usageHost(t)

	usage, err := ReadUsage(cfg, disks, free, heldOpenBy(map[DeviceNumber][]Process{
		{259, 2}: {spdk},
		{259, 3}: {spdk},
	}))
	if err != nil {
		t.Fatalf("read the usage: %v", err)
	}
	if got := usage["nvme1n1"].OpenBy; !slices.Equal(got, []Process{spdk}) {
		t.Errorf("nvme1n1 is held open by %v, want %v once", got, spdk)
	}
}

func TestReadUsageKeepsUnreadableOpenersApartFromNone(t *testing.T) {
	cfg, disks := usageHost(t)

	// Open files that could not be read say nothing about the devices. Failing
	// the whole reading would cost the host's other findings, and reporting
	// the devices free would hand over the one a process holds.
	unreadable := errors.New("permission denied")
	usage, err := ReadUsage(cfg, disks, free, func() (map[DeviceNumber][]Process, error) {
		return nil, unreadable
	})
	if err != nil {
		t.Fatalf("read the usage: %v", err)
	}
	for _, name := range []string{"nvme0n1", "sdb", "vda"} {
		if !errors.Is(usage[name].OpenersErr, unreadable) {
			t.Errorf("%s carries the openers error %v, want %v", name, usage[name].OpenersErr, unreadable)
		}
	}
}

// procTree is a procfs with the given open files: each key is "<pid>/fd/<n>"
// and its value the link text, as the kernel shows it in the process's own
// mount namespace. Each process's comm is written from comms.
func procTree(t *testing.T, fds map[string]string, comms map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, target := range fds {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("this platform cannot create the links a procfs carries: %v", err)
		}
	}
	for pid, comm := range comms {
		if err := os.MkdirAll(filepath.Join(root, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, pid, "comm"), []byte(comm+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// devicesByTarget resolves an open file by the text of its link, standing in
// for the stat that follows the link on a real procfs. A target it does not
// know fails the test: readOpeners must not follow what is not under a /dev.
func devicesByTarget(t *testing.T, devices map[string]DeviceNumber) func(string) (DeviceNumber, bool, error) {
	t.Helper()
	return func(link string) (DeviceNumber, bool, error) {
		target, err := os.Readlink(link)
		if err != nil {
			return DeviceNumber{}, false, err
		}
		if target == "/dev/null" {
			return DeviceNumber{}, false, nil // a character device
		}
		number, ok := devices[target]
		if !ok {
			t.Errorf("followed %s to %s, which is not a device node", link, target)
			return DeviceNumber{}, false, nil
		}
		return number, true, nil
	}
}

func TestReadOpenersFindsTheProcessesHoldingEachDevice(t *testing.T) {
	proc := procTree(t, map[string]string{
		// SPDK in its container, naming the host's sdb through its own /dev,
		// beside a socket and its log file.
		"4182/fd/0":  "/dev/null",
		"4182/fd/3":  "socket:[90210]",
		"4182/fd/4":  "/var/log/spdk.log",
		"4182/fd/27": "/dev/sdb",
		"4182/fd/28": "/dev/sdb",
		// A host process holding the same disk under another mount of /dev.
		"77/fd/5": "/host/dev/sdb",
		// A process holding only pipes.
		"1/fd/0": "pipe:[12]",
	}, map[string]string{"4182": "reactor_0", "77": "dd"})
	// procfs carries more than processes, and a process can exit between the
	// listing and the reading.
	for _, extra := range []string{"self", "sys", "999"} {
		if err := os.MkdirAll(filepath.Join(proc, extra), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	held, err := readOpeners(proc, devicesByTarget(t, map[string]DeviceNumber{
		"/dev/sdb":      {8, 16},
		"/host/dev/sdb": {8, 16},
	}))
	if err != nil {
		t.Fatalf("read the openers: %v", err)
	}

	want := []Process{{PID: 77, Command: "dd"}, spdk}
	if got := held[DeviceNumber{8, 16}]; !slices.Equal(got, want) {
		t.Errorf("sdb is held by %v, want %v: by PID, each process once", got, want)
	}
	if len(held) != 1 {
		t.Errorf("read %d devices held, want only sdb: %v", len(held), held)
	}
}

func TestReadOpenersSkipsAFileThatVanished(t *testing.T) {
	proc := procTree(t, map[string]string{"4182/fd/27": "/dev/sdb"}, nil)

	gone := func(string) (DeviceNumber, bool, error) { return DeviceNumber{}, false, fs.ErrNotExist }
	held, err := readOpeners(proc, gone)
	if err != nil {
		t.Fatalf("a file closed between the listing and the stat failed the reading: %v", err)
	}
	if len(held) != 0 {
		t.Errorf("a file that vanished was reported as held: %v", held)
	}
}

func TestReadOpenersFailsOnAFileItCouldNotResolve(t *testing.T) {
	proc := procTree(t, map[string]string{"4182/fd/27": "/dev/sdb"}, nil)

	denied := errors.New("permission denied")
	refuse := func(string) (DeviceNumber, bool, error) { return DeviceNumber{}, false, denied }
	if _, err := readOpeners(proc, refuse); !errors.Is(err, denied) {
		t.Errorf("read the openers with an open file nobody could resolve as %v, want %v", err, denied)
	}
}

func TestReadOpenersFailsWithoutAProcfs(t *testing.T) {
	if _, err := ReadOpeners(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("read the openers of a procfs that does not exist, and found none; " +
			"that is an unknown answer, not an empty one")
	}
}

func TestCandidatesRefusesADeviceAProcessHoldsOpenWithoutReadingIt(t *testing.T) {
	in := inspectorOver(t, map[string]sparse{"sdb": blank(3750748848 * 512)}, nil)
	in.Openers = heldOpenBy(map[DeviceNumber][]Process{{8, 16}: {spdk}})

	cands, err := in.Candidates(context.Background())
	if err != nil {
		t.Fatalf("collect the candidates: %v", err)
	}

	got := found(t, cands, "sdb")
	if !got.RejectedFor(ReasonHeldOpen) {
		t.Fatalf("refused a disk SPDK holds open for %v, want %s", got.Rejections, ReasonHeldOpen)
	}
	for _, rejection := range got.Rejections {
		if rejection.Reason == ReasonHeldOpen && rejection.Detail != "held open by reactor_0 (pid 4182)" {
			t.Errorf("the detail reads %q; it names the process so the reader knows what holds it",
				rejection.Detail)
		}
	}
	if got.Reading.Content != ContentUnknown {
		t.Errorf("a disk a process holds was read as %v; refused on its usage, it is not read",
			got.Reading.Content)
	}
	if got.OnlyRejectedFor(ReasonPartitioned, ReasonNotAWholeDisk) {
		t.Error("a held device must not be accepted by any override")
	}
	if nvme := found(t, cands, "nvme0n1"); nvme.RejectedFor(ReasonHeldOpen) {
		t.Errorf("nvme0n1, which nothing holds, was refused as held open: %v", nvme.Rejections)
	}
}

func TestCandidatesRefusesEveryDeviceWhenTheOpenersCouldNotBeRead(t *testing.T) {
	in := inspectorOver(t, map[string]sparse{"nvme0n1": blank(6251233968 * 512)}, nil)
	in.Openers = func() (map[DeviceNumber][]Process, error) {
		return nil, errors.New("permission denied")
	}

	cands, err := in.Candidates(context.Background())
	if err != nil {
		t.Fatalf("collect the candidates: %v", err)
	}
	got := found(t, cands, "nvme0n1")
	if got.Available() || !got.RejectedFor(ReasonUnreadable) {
		t.Errorf("a disk whose openers could not be read was judged %v, want %s", got.Rejections, ReasonUnreadable)
	}
}

func TestHeldOpenDetailCountsWhatItDoesNotName(t *testing.T) {
	openers := []Process{{1, "a"}, {2, "b"}, {3, ""}, {4, "d"}, {5, "e"}}
	got := heldOpenDetail(openers)
	want := "held open by a (pid 1), b (pid 2), pid 3 and 2 more"
	if got != want {
		t.Errorf("the detail reads %q, want %q", got, want)
	}
	if !strings.HasPrefix(heldOpenDetail(openers[:1]), "held open by a (pid 1)") {
		t.Errorf("one opener reads %q", heldOpenDetail(openers[:1]))
	}
}
