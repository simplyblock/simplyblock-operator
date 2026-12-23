// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The loop-device primitives against a fake /sys/block tree and a recording
// ioctl layer, so no loop device on the machine running the tests is touched.
// Scenarios L-01 to L-06 of test-plan-controlplane-storage.md.

package loopdev

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// fakeKernel hands out indexes in order and records every ioctl as a string.
type fakeKernel struct {
	calls      []string
	free       []int
	freeErr    error
	busy       map[string]bool
	directIOFn func() error
	// files and devices give the identities Stat and Backing report. A file
	// missing from files does not exist.
	files      map[string]FileID
	devices    map[string]FileID
	backingErr error
}

func (k *fakeKernel) Stat(path string) (FileID, error) {
	id, ok := k.files[filepath.Clean(path)]
	if !ok {
		return FileID{}, &os.PathError{Op: "stat", Path: path, Err: syscall.ENOENT}
	}
	return id, nil
}

func (k *fakeKernel) Backing(device string) (FileID, error) {
	k.calls = append(k.calls, "backing "+filepath.Base(device))
	if k.backingErr != nil {
		return FileID{}, k.backingErr
	}
	id, ok := k.devices[filepath.Base(device)]
	if !ok {
		return FileID{}, syscall.ENXIO
	}
	return id, nil
}

func (k *fakeKernel) FreeIndex(control string) (int, error) {
	k.calls = append(k.calls, "free "+filepath.Base(control))
	if k.freeErr != nil {
		return 0, k.freeErr
	}
	index := k.free[0]
	k.free = k.free[1:]
	return index, nil
}

func (k *fakeKernel) Open(device string) (Handle, error) {
	k.calls = append(k.calls, "open "+filepath.Base(device))
	return &fakeHandle{k: k, device: filepath.Base(device)}, nil
}

type fakeHandle struct {
	k      *fakeKernel
	device string
}

func (h *fakeHandle) record(call string) { h.k.calls = append(h.k.calls, call+" "+h.device) }

func (h *fakeHandle) SetBacking(string) error {
	h.record("set-fd")
	if h.k.busy[h.device] {
		return syscall.EBUSY
	}
	return nil
}

func (h *fakeHandle) SetAutoclear() error { h.record("autoclear"); return nil }

func (h *fakeHandle) SetDirectIO() error {
	h.record("direct-io")
	if h.k.directIOFn != nil {
		return h.k.directIOFn()
	}
	return nil
}

func (h *fakeHandle) Clear() error { h.record("clear"); return nil }
func (h *fakeHandle) Close() error { h.record("close"); return nil }

// sysTree writes /sys/block/<name>/loop/backing_file for each entry, and an
// empty /sys/block/<name> for each device without one.
func sysTree(t *testing.T, backing map[string]string, free ...string) string {
	t.Helper()
	root := t.TempDir()
	for name, file := range backing {
		dir := filepath.Join(root, "block", name, "loop")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "backing_file"), []byte(file+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range free {
		if err := os.MkdirAll(filepath.Join(root, "block", name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestFindReturnsTheDeviceAFileIsAttachedTo(t *testing.T) { // L-01
	sys := sysTree(t, map[string]string{
		"loop0": "/var/lib/simplyblock/controlplane-storage/pvc-a.img",
		"loop1": "/var/lib/simplyblock/controlplane-storage/pvc-b.img",
		"sda":   "/not/a/loop/device",
	}, "loop2")
	k := &fakeKernel{
		files: map[string]FileID{"/var/lib/simplyblock/controlplane-storage/pvc-b.img": {Device: 2049, Inode: 12}},
		devices: map[string]FileID{
			"loop0": {Device: 2049, Inode: 11},
			"loop1": {Device: 2049, Inode: 12},
			"sda":   {Device: 2049, Inode: 12},
		},
	}
	m := &Manager{Sys: sys, Dev: "/dev", Kernel: k}

	device, found, err := m.Find("/var/lib/simplyblock/controlplane-storage//pvc-b.img")
	if err != nil || !found || device != "/dev/loop1" {
		t.Fatalf("Find = %q, %v, %v; want /dev/loop1, true, nil", device, found, err)
	}
}

func TestFindReportsAnUnattachedFileAsNotFound(t *testing.T) { // L-02
	sys := sysTree(t, map[string]string{"loop0": "/elsewhere.img"}, "loop1")
	k := &fakeKernel{
		files:   map[string]FileID{"/var/lib/simplyblock/controlplane-storage/pvc-a.img": {Device: 2049, Inode: 5}},
		devices: map[string]FileID{"loop0": {Device: 2049, Inode: 6}},
	}
	m := &Manager{Sys: sys, Dev: "/dev", Kernel: k}

	device, found, err := m.Find("/var/lib/simplyblock/controlplane-storage/pvc-a.img")
	if err != nil || found || device != "" {
		t.Fatalf("Find = %q, %v, %v; want \"\", false, nil", device, found, err)
	}
}

func TestFindDoesNotMatchADeletedBackingFile(t *testing.T) { // L-03
	// The device still holds the deleted file's inode, and a new file at the
	// same path has another one.
	path := "/var/lib/simplyblock/controlplane-storage/pvc-a.img"
	sys := sysTree(t, map[string]string{"loop0": path + " (deleted)"})
	k := &fakeKernel{
		files:   map[string]FileID{path: {Device: 2049, Inode: 90}},
		devices: map[string]FileID{"loop0": {Device: 2049, Inode: 41}},
	}
	m := &Manager{Sys: sys, Dev: "/dev", Kernel: k}

	if device, found, err := m.Find(path); err != nil || found {
		t.Fatalf("Find = %q, %v, %v; want not found", device, found, err)
	}
}

func TestFindMatchesByIdentityWhenTheKernelReportsAnotherPath(t *testing.T) { // L-16
	// After the plugin restarts, the mount the file was opened through is
	// gone, and the kernel reports the backing file relative to that mount.
	path := "/var/lib/simplyblock/controlplane-storage/pvc-a.img"
	sys := sysTree(t, map[string]string{"loop0": "/pvc-b.img", "loop1": "/pvc-a.img"}, "loop2")
	k := &fakeKernel{
		files:   map[string]FileID{path: {Device: 2049, Inode: 77}},
		devices: map[string]FileID{"loop0": {Device: 2049, Inode: 78}, "loop1": {Device: 2049, Inode: 77}},
	}
	m := &Manager{Sys: sys, Dev: "/dev", Kernel: k}

	device, found, err := m.Find(path)
	if err != nil || !found || device != "/dev/loop1" {
		t.Fatalf("Find = %q, %v, %v; want /dev/loop1, true, nil", device, found, err)
	}
}

func TestFindFailsWhenADeviceCannotBeRead(t *testing.T) { // L-17
	// Not found lets the caller delete the image, so a device whose backing
	// file is unknown fails the lookup. One detached meanwhile is skipped.
	path := "/var/lib/simplyblock/controlplane-storage/pvc-a.img"
	sys := sysTree(t, map[string]string{"loop0": "/pvc-b.img", "loop1": "/pvc-a.img"})
	k := &fakeKernel{files: map[string]FileID{path: {Device: 2049, Inode: 77}}}
	m := &Manager{Sys: sys, Dev: "/dev", Kernel: k}

	if _, found, err := m.Find(path); err != nil || found {
		t.Fatalf("Find with both detached meanwhile = %v, %v; want not found and no error", found, err)
	}
	k.backingErr = syscall.EACCES
	if _, found, err := m.Find(path); !errors.Is(err, syscall.EACCES) || found {
		t.Fatalf("Find = %v, %v; want EACCES", found, err)
	}
}

func TestFindAsksOnlyDevicesWhoseFileHasTheSameName(t *testing.T) { // L-18
	// Reading a device's identity stats its backing file, which hangs on a
	// hung NFS mount, so a device backed by another file is not asked.
	path := "/var/lib/simplyblock/controlplane-storage/pvc-a.img"
	sys := sysTree(t, map[string]string{"loop0": "/mnt/nfs/other.img", "loop1": "/pvc-a.img"})
	k := &fakeKernel{
		files:   map[string]FileID{path: {Device: 2049, Inode: 77}},
		devices: map[string]FileID{"loop0": {Device: 41, Inode: 1}, "loop1": {Device: 2049, Inode: 77}},
	}
	m := &Manager{Sys: sys, Dev: "/dev", Kernel: k}

	if device, found, err := m.Find(path); err != nil || !found || device != "/dev/loop1" {
		t.Fatalf("Find = %q, %v, %v; want /dev/loop1", device, found, err)
	}
	if slices.Contains(k.calls, "backing loop0") {
		t.Fatalf("calls = %v, want loop0 not asked", k.calls)
	}
}

func TestAttachSetsAutoclearAndDirectIOAndKeepsTheDeviceOpen(t *testing.T) { // L-04
	k := &fakeKernel{free: []int{4}}
	m := &Manager{Sys: t.TempDir(), Dev: "/dev", Kernel: k}

	dev, err := m.Attach("/var/lib/simplyblock/controlplane-storage/pvc-a.img")
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if dev.Path != "/dev/loop4" {
		t.Fatalf("Path = %q, want /dev/loop4", dev.Path)
	}
	want := []string{"free loop-control", "open loop4", "set-fd loop4", "autoclear loop4", "direct-io loop4"}
	if !slices.Equal(k.calls, want) {
		t.Fatalf("calls = %v, want %v", k.calls, want)
	}
	// Autoclear acts on the last close, so the device stays open until the
	// caller has mounted it.
	if err := dev.Close(); err != nil {
		t.Fatal(err)
	}
	if got := k.calls[len(k.calls)-1]; got != "close loop4" {
		t.Fatalf("last call = %q, want close loop4", got)
	}
}

func TestAttachTakesTheNextIndexWhenTheDeviceWasTaken(t *testing.T) {
	k := &fakeKernel{free: []int{0, 1}, busy: map[string]bool{"loop0": true}}
	m := &Manager{Sys: t.TempDir(), Dev: "/dev", Kernel: k}

	dev, err := m.Attach("/f.img")
	if err != nil || dev.Path != "/dev/loop1" {
		t.Fatalf("Attach = %v, %v; want /dev/loop1", dev, err)
	}
}

func TestProbeWithoutAControlDeviceReportsNoLoopDevices(t *testing.T) { // L-05
	k := &fakeKernel{freeErr: &os.PathError{Op: "open", Path: "/dev/loop-control", Err: syscall.ENOENT}}
	m := &Manager{Sys: t.TempDir(), Dev: "/dev", Kernel: k}

	err := m.Probe()
	if !errors.Is(err, ErrNoLoopDevices) {
		t.Fatalf("Probe = %v, want ErrNoLoopDevices", err)
	}
	if !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("Probe = %v, want the cause kept", err)
	}
	if _, err := m.Attach("/f.img"); !errors.Is(err, ErrNoLoopDevices) {
		t.Fatalf("Attach = %v, want ErrNoLoopDevices", err)
	}
}

func TestProbeSucceedsWhenAFreeIndexIsHandedOut(t *testing.T) {
	m := &Manager{Sys: t.TempDir(), Dev: "/dev", Kernel: &fakeKernel{free: []int{0}}}
	if err := m.Probe(); err != nil {
		t.Fatalf("Probe = %v, want nil", err)
	}
}

func TestAttachDetachesAgainWhenDirectIOFails(t *testing.T) { // L-06
	k := &fakeKernel{free: []int{2}, directIOFn: func() error { return syscall.EINVAL }}
	m := &Manager{Sys: t.TempDir(), Dev: "/dev", Kernel: k}

	dev, err := m.Attach("/f.img")
	if !errors.Is(err, syscall.EINVAL) || dev != nil {
		t.Fatalf("Attach = %v, %v; want nil and EINVAL", dev, err)
	}
	tail := k.calls[len(k.calls)-2:]
	if !slices.Equal(tail, []string{"clear loop2", "close loop2"}) {
		t.Fatalf("calls = %v, want the device cleared and closed last", k.calls)
	}
}

func TestDetachClearsAndClosesTheDevice(t *testing.T) {
	k := &fakeKernel{}
	m := &Manager{Sys: t.TempDir(), Dev: "/dev", Kernel: k}
	if err := m.Detach("/dev/loop7"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(k.calls, []string{"open loop7", "clear loop7", "close loop7"}) {
		t.Fatalf("calls = %v", k.calls)
	}
}
