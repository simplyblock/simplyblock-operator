// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// CreateVolume and DeleteVolume against a temporary root, with fallocate and
// mkfs.ext4 replaced by a recording runner and the loop devices by a fake.
// Scenarios U-05, U-08, and U-10 to U-29 of test-plan-controlplane-storage.md.

package controlplanestorage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeRunner records every command. fallocate creates the file at the size it
// was asked for, so the tests can see what was left behind, unless a failure
// is scripted for that command.
type fakeRunner struct {
	mu    sync.Mutex
	calls []string
	fail  map[string]int    // command name -> exit code
	hook  map[string]func() // command name -> what running it changes
}

func (r *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, int, error) {
	r.mu.Lock()
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	code := r.fail[name]
	hook := r.hook[name]
	r.mu.Unlock()
	if hook != nil && code == 0 {
		hook()
	}
	if name == "fallocate" {
		path := args[len(args)-1]
		// A failed fallocate can still leave the file it created behind.
		f, err := os.Create(path)
		if err != nil {
			return nil, 1, nil
		}
		_ = f.Close()
		if code == 0 {
			size, _ := strconv.ParseInt(args[1], 10, 64)
			_ = os.Truncate(path, size)
		}
	}
	if code != 0 {
		return []byte(name + ": No space left on device"), code, nil
	}
	return nil, 0, nil
}

func (r *fakeRunner) count(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if strings.HasPrefix(c, name+" ") {
			n++
		}
	}
	return n
}

// fakeLoops answers the probe and reports which files are attached.
type fakeLoops struct {
	mu        sync.Mutex
	probeErr  []error // consumed one per Probe, and the last one repeats
	attached  map[string]string
	attachErr error
	attaches  int
	released  int
}

func (l *fakeLoops) Probe() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.probeErr) == 0 {
		return nil
	}
	err := l.probeErr[0]
	if len(l.probeErr) > 1 {
		l.probeErr = l.probeErr[1:]
	}
	return err
}

func (l *fakeLoops) Attach(backing string) (string, func() error, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attaches++
	if err := l.attachErr; err != nil {
		return "", nil, err
	}
	dev := "/dev/loop9"
	l.attached[backing] = dev
	return dev, func() error { l.released++; return nil }, nil
}

func (l *fakeLoops) Find(backing string) (string, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	dev, ok := l.attached[backing]
	return dev, ok, nil
}

type harness struct {
	d     *Driver
	run   *fakeRunner
	loops *fakeLoops
	root  string
	sys   string
	// hostEtc stands for the host's /etc as the plugin mounts it.
	hostEtc string
}

func newHarness(t *testing.T, free int64) *harness {
	t.Helper()
	h := &harness{
		run:   &fakeRunner{fail: map[string]int{}, hook: map[string]func(){}},
		loops: &fakeLoops{attached: map[string]string{}},
	}
	h.root = t.TempDir()
	// The loop module is loaded unless a test says otherwise.
	h.sys = t.TempDir()
	h.hostEtc = t.TempDir()
	if err := os.MkdirAll(filepath.Join(h.sys, "module", "loop"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.d = New(Config{
		Version: "test", NodeID: testNode, Root: h.root,
		AllowedNamespace: "simplyblock", ReservePercent: 0,
	}, Deps{FS: fakeFS{size: free, free: free}, Run: h.run.run, Loops: h.loops, Sys: h.sys, HostEtc: h.hostEtc})
	return h
}

func createReq(name string, size int64) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:          name,
		CapacityRange: &csi.CapacityRange{RequiredBytes: size},
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
		Parameters: map[string]string{namespaceParameter: "simplyblock"},
	}
}

func (h *harness) create(t *testing.T, req *csi.CreateVolumeRequest) *csi.Volume {
	t.Helper()
	resp, err := h.d.Controller().CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateVolume(%s): %v", req.Name, err)
	}
	return resp.Volume
}

func delReq(id string) *csi.DeleteVolumeRequest { return &csi.DeleteVolumeRequest{VolumeId: id} }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestTheProbeChoosesTheBacking(t *testing.T) { // U-10, U-11, U-12
	for _, tc := range []struct {
		name  string
		probe error
		want  Backing
	}{
		{"a free index", nil, BackingLoopFile},
		{"no /dev/loop-control", errors.New("open /dev/loop-control: no such file or directory"), BackingDirectory},
		{"LOOP_CTL_GET_FREE fails", errors.New("LOOP_CTL_GET_FREE: operation not permitted"), BackingDirectory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 100*gib)
			h.loops.probeErr = []error{tc.probe}
			vol := h.create(t, createReq("pvc-a", gib))
			if got := Backing(vol.VolumeContext[BackingAttribute]); got != tc.want {
				t.Fatalf("backing = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestTheVolumeContextAndTheMetadataAgreeOnTheBacking(t *testing.T) { // U-13
	for _, probe := range []error{nil, errors.New("no loop devices")} {
		h := newHarness(t, 100*gib)
		h.loops.probeErr = []error{probe}
		vol := h.create(t, createReq("pvc-a", gib))
		m, found, err := h.d.readMeta("pvc-a")
		if err != nil || !found {
			t.Fatalf("readMeta: %v, %v", found, err)
		}
		if string(m.Backing) != vol.VolumeContext[BackingAttribute] {
			t.Fatalf("metadata says %s, the volume context %s", m.Backing, vol.VolumeContext[BackingAttribute])
		}
	}
}

func TestTheProbeRunsOnEveryCall(t *testing.T) { // U-14
	h := newHarness(t, 100*gib)
	h.loops.probeErr = []error{errors.New("module not loaded yet"), nil}
	first := h.create(t, createReq("pvc-a", gib))
	second := h.create(t, createReq("pvc-b", gib))
	if first.VolumeContext[BackingAttribute] != string(BackingDirectory) ||
		second.VolumeContext[BackingAttribute] != string(BackingLoopFile) {
		t.Fatalf("backings = %s then %s, want Directory then LoopFile",
			first.VolumeContext[BackingAttribute], second.VolumeContext[BackingAttribute])
	}
}

func TestALoopFileIsAllocatedAndFormatted(t *testing.T) { // U-15
	h := newHarness(t, 100*gib)
	vol := h.create(t, createReq("pvc-a", 10*gib))

	img := filepath.Join(h.root, "pvc-a.img")
	want := []string{
		"fallocate -l " + strconv.FormatInt(10*gib, 10) + " " + img,
		// nodiscard: mke2fs's default discard punches the whole file out
		// again, undoing the fallocate (U-125).
		"mkfs.ext4 -q -F -m 0 -E nodiscard " + img,
	}
	if len(h.run.calls) != 2 || h.run.calls[0] != want[0] || h.run.calls[1] != want[1] {
		t.Fatalf("runner calls = %q, want %q", h.run.calls, want)
	}
	if !exists(h.d.metaPath("pvc-a")) {
		t.Fatal("no metadata file")
	}
	if vol.VolumeId != "pvc-a" || vol.CapacityBytes != 10*gib {
		t.Fatalf("volume = %v", vol)
	}
	if len(vol.AccessibleTopology) != 1 || vol.AccessibleTopology[0].Segments[TopologyKey] != testNode {
		t.Fatalf("topology = %v, want this node's segment", vol.AccessibleTopology)
	}
}

func TestADirectoryVolumeIsCreatedAndNotFormatted(t *testing.T) { // U-16
	h := newHarness(t, 100*gib)
	h.loops.probeErr = []error{errors.New("no loop devices")}
	h.create(t, createReq("pvc-a", gib))
	if fi, err := os.Stat(filepath.Join(h.root, "pvc-a")); err != nil || !fi.IsDir() {
		t.Fatalf("directory: %v", err)
	}
	if len(h.run.calls) != 0 {
		t.Fatalf("runner calls = %q, want none", h.run.calls)
	}
	if !exists(h.d.metaPath("pvc-a")) {
		t.Fatal("no metadata file")
	}
}

func TestARepeatedCreateReturnsTheExistingVolume(t *testing.T) { // U-17
	h := newHarness(t, 100*gib)
	h.create(t, createReq("pvc-a", gib))
	again := h.create(t, createReq("pvc-a", gib))
	if again.CapacityBytes != gib {
		t.Fatalf("second create = %v", again)
	}
	if h.run.count("fallocate") != 1 || h.run.count("mkfs.ext4") != 1 {
		t.Fatalf("runner calls = %q, want one of each", h.run.calls)
	}
}

func TestARepeatedCreateWithAnotherSizeIsRefused(t *testing.T) { // U-18
	h := newHarness(t, 100*gib)
	h.create(t, createReq("pvc-a", gib))
	_, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", 2*gib))
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("CreateVolume = %v, want AlreadyExists", err)
	}
	if m, _, _ := h.d.readMeta("pvc-a"); m.Size != gib {
		t.Fatalf("metadata size = %d, want it unchanged", m.Size)
	}
}

func TestAnImageWithoutMetadataIsRemovedAndCreatedAgain(t *testing.T) { // U-19
	h := newHarness(t, 100*gib)
	img := filepath.Join(h.root, "pvc-a.img")
	if err := os.WriteFile(img, []byte("half a volume"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.create(t, createReq("pvc-a", gib))
	if fi, err := os.Stat(img); err != nil || fi.Size() != gib {
		t.Fatalf("image after create: %v, %v", fi, err)
	}
	if h.run.count("fallocate") != 1 {
		t.Fatalf("runner calls = %q", h.run.calls)
	}
}

func TestOnlyTheAllowedNamespaceMayCreate(t *testing.T) { // U-20
	for name, params := range map[string]map[string]string{
		"another namespace":  {namespaceParameter: "tenant-a"},
		"no namespace given": {},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, 100*gib)
			req := createReq("pvc-a", gib)
			req.Parameters = params
			_, err := h.d.Controller().CreateVolume(context.Background(), req)
			if status.Code(err) != codes.PermissionDenied {
				t.Fatalf("CreateVolume = %v, want PermissionDenied", err)
			}
			if exists(h.d.metaPath("pvc-a")) || len(h.run.calls) != 0 {
				t.Fatal("something was created")
			}
		})
	}
}

func TestBlockAndSharedAccessAreRefused(t *testing.T) { // U-21
	block := createReq("pvc-a", gib)
	block.VolumeCapabilities[0].AccessType = &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}
	shared := createReq("pvc-b", gib)
	shared.VolumeCapabilities[0].AccessMode.Mode = csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	for _, req := range []*csi.CreateVolumeRequest{block, shared} {
		h := newHarness(t, 100*gib)
		_, err := h.d.Controller().CreateVolume(context.Background(), req)
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("CreateVolume(%s) = %v, want InvalidArgument", req.Name, err)
		}
	}
}

func TestTheSizeIsRequiredAndRoundedToFourKiB(t *testing.T) { // U-22
	h := newHarness(t, 100*gib)
	req := createReq("pvc-a", 0)
	if _, err := h.d.Controller().CreateVolume(context.Background(), req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateVolume without a size = %v, want InvalidArgument", err)
	}
	vol := h.create(t, createReq("pvc-b", 4096+1))
	if vol.CapacityBytes != 8192 {
		t.Fatalf("capacity = %d, want 8192", vol.CapacityBytes)
	}
}

func TestAFailedAllocationLeavesNoImage(t *testing.T) { // U-23
	h := newHarness(t, 100*gib)
	h.run.fail["fallocate"] = 1
	_, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", gib))
	if err == nil || !strings.Contains(err.Error(), "No space left") {
		t.Fatalf("CreateVolume = %v, want the fallocate error", err)
	}
	if exists(filepath.Join(h.root, "pvc-a.img")) || exists(h.d.metaPath("pvc-a")) {
		t.Fatal("a partial image or its metadata was left behind")
	}
}

func TestAFailedFormatLeavesNoImage(t *testing.T) { // U-24
	h := newHarness(t, 100*gib)
	h.run.fail["mkfs.ext4"] = 1
	if _, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", gib)); err == nil {
		t.Fatal("CreateVolume succeeded with mkfs.ext4 failing")
	}
	if exists(filepath.Join(h.root, "pvc-a.img")) || exists(h.d.metaPath("pvc-a")) {
		t.Fatal("the image or its metadata was left behind")
	}
}

func TestARequestBeyondAvailableCreatesNothing(t *testing.T) { // U-05
	h := newHarness(t, 10*gib)
	_, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", 10*gib+4096))
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("CreateVolume = %v, want ResourceExhausted", err)
	}
	entries, _ := os.ReadDir(h.root)
	if len(entries) != 0 || len(h.run.calls) != 0 {
		t.Fatalf("left %d entries and ran %q", len(entries), h.run.calls)
	}
}

func TestConcurrentCreatesCannotBothTakeTheLastSpace(t *testing.T) { // U-08
	h := newHarness(t, 10*gib)
	h.loops.probeErr = []error{errors.New("no loop devices")} // directory volumes are counted from metadata
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, name := range []string{"pvc-a", "pvc-b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = h.d.Controller().CreateVolume(context.Background(), createReq(name, 6*gib))
		}()
	}
	wg.Wait()
	ok, exhausted := 0, 0
	for _, err := range errs {
		switch status.Code(err) {
		case codes.OK:
			ok++
		case codes.ResourceExhausted:
			exhausted++
		}
	}
	if ok != 1 || exhausted != 1 {
		t.Fatalf("results = %v, want one success and one ResourceExhausted", errs)
	}
}

func TestDeletingAnUnattachedLoopFileRemovesIt(t *testing.T) { // U-25
	h := newHarness(t, 100*gib)
	h.create(t, createReq("pvc-a", gib))
	if _, err := h.d.Controller().DeleteVolume(context.Background(), delReq("pvc-a")); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(h.root, "pvc-a.img")) || exists(h.d.metaPath("pvc-a")) {
		t.Fatal("the image or its metadata is still there")
	}
}

func TestDeletingAnAttachedLoopFileIsRefused(t *testing.T) { // U-26
	h := newHarness(t, 100*gib)
	h.create(t, createReq("pvc-a", gib))
	img := filepath.Join(h.root, "pvc-a.img")
	h.loops.attached[img] = "/dev/loop3"
	_, err := h.d.Controller().DeleteVolume(context.Background(), delReq("pvc-a"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DeleteVolume = %v, want FailedPrecondition", err)
	}
	if !exists(img) || !exists(h.d.metaPath("pvc-a")) {
		t.Fatal("something was removed")
	}
}

func TestDeletingADirectoryVolumeRemovesItsContents(t *testing.T) { // U-27
	h := newHarness(t, 100*gib)
	h.loops.probeErr = []error{errors.New("no loop devices")}
	h.create(t, createReq("pvc-a", gib))
	dir := filepath.Join(h.root, "pvc-a")
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.d.Controller().DeleteVolume(context.Background(), delReq("pvc-a")); err != nil {
		t.Fatal(err)
	}
	if exists(dir) || exists(h.d.metaPath("pvc-a")) {
		t.Fatal("the directory or its metadata is still there")
	}
}

func TestDeletingAVolumeThatDoesNotExistSucceeds(t *testing.T) { // U-28
	h := newHarness(t, 100*gib)
	if _, err := h.d.Controller().DeleteVolume(context.Background(), delReq("pvc-gone")); err != nil {
		t.Fatalf("DeleteVolume = %v, want success", err)
	}
	if len(h.run.calls) != 0 {
		t.Fatalf("runner calls = %q, want none", h.run.calls)
	}
}

// The metadata file is either absent or complete: it is written under a
// temporary name and renamed, so a write that stops halfway leaves only a
// temporary file, which no reader takes for a volume (U-29).
func TestAnInterruptedMetadataWriteLeavesNoPartialFile(t *testing.T) {
	h := newHarness(t, 100*gib)
	// A temporary file left by a write that never reached its rename.
	if err := os.WriteFile(filepath.Join(h.root, ".pvc-a.json.123"), []byte(`{"name":"pv`), 0o600); err != nil {
		t.Fatal(err)
	}
	metas, err := h.d.listMeta()
	if err != nil || len(metas) != 0 {
		t.Fatalf("listMeta = %v, %v; want nothing", metas, err)
	}
	if err := h.d.writeMeta(volumeMeta{Name: "pvc-a", Size: gib, Backing: BackingLoopFile}); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(h.root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".pvc-a.json.") && e.Name() != ".pvc-a.json.123" {
			t.Fatalf("writeMeta left its temporary file %s behind", e.Name())
		}
	}
}

func TestAVolumeIDThatIsNotAPlainNameIsRefused(t *testing.T) {
	h := newHarness(t, 100*gib)
	for _, id := range []string{"../etc", "a/b", ".hidden", ""} {
		_, err := h.d.Controller().CreateVolume(context.Background(), createReq(id, gib))
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateVolume(%q) = %v, want InvalidArgument", id, err)
		}
		_, err = h.d.Controller().DeleteVolume(context.Background(), delReq(id))
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("DeleteVolume(%q) = %v, want InvalidArgument", id, err)
		}
	}
}

// U-224. Any user on the node can reach the root, so a readable image would
// expose an unencrypted volume's content.
func TestImagesAreReadableOnlyByTheirOwner(t *testing.T) {
	h := newHarness(t, 100*gib)
	h.create(t, createReq("pvc-a", gib))
	e := newHarness(t, 100*gib)
	e.encrypt(t, &fakeKeyStore{})
	e.create(t, createReq("pvc-a", gib))

	for _, img := range []string{h.d.imagePath("pvc-a"), e.d.imagePath("pvc-a")} {
		fi, err := os.Stat(img)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != 0o600 {
			t.Errorf("%s has mode %#o, want 0600", img, got)
		}
	}
}

// U-225. The kubelet creates the hostPath root with mode 0755, and the plugin
// closes it at start.
func TestPrepareRootClosesTheRootToOtherUsers(t *testing.T) {
	existing := t.TempDir()
	if err := os.Chmod(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(t.TempDir(), "controlplane-storage")
	for _, root := range []string{existing, created} {
		if err := PrepareRoot(root); err != nil {
			t.Fatalf("PrepareRoot(%s): %v", root, err)
		}
		fi, err := os.Stat(root)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != 0o700 {
			t.Errorf("%s has mode %#o, want 0700", root, got)
		}
	}
}

// U-228. Only a missing image is never attached: an image that cannot be
// looked at fails, because not attached lets DeleteVolume remove it.
func TestAnImageThatCannotBeStatedIsNotReportedUnattached(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory of mode 0")
	}
	h := newHarness(t, 100*gib)
	h.create(t, createReq("pvc-a", gib))
	if err := os.Chmod(h.root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.root, 0o700) })

	if _, attached, err := h.d.attachedImage("pvc-a"); err == nil {
		t.Fatalf("attachedImage = %v, nil; want an error", attached)
	}
	if _, attached, err := h.d.attachedImage("pvc-missing"); err == nil || attached {
		t.Fatalf("attachedImage of a missing image under an unreadable root = %v, %v; want an error", attached, err)
	}
}
