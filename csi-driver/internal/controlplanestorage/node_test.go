// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node service against mount-utils' fake mounter and the fake loop
// devices of volume_test.go. Scenarios U-30 to U-38 of
// test-plan-controlplane-storage.md.

package controlplanestorage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"

	"github.com/simplyblock/atlas/loopdev"
)

type nodeHarness struct {
	*harness
	mounter *mount.FakeMounter
	staging string
	target  string
	now     time.Time
	walks   int
}

// newNodeHarness creates one volume of the given backing and returns the
// paths the kubelet would pass for it.
func newNodeHarness(t *testing.T, backing Backing) *nodeHarness {
	t.Helper()
	h := newHarness(t, 100*gib)
	n := &nodeHarness{harness: h, mounter: mount.NewFakeMounter(nil), now: time.Unix(1_800_000_000, 0)}
	h.d.deps.Mounter = n.mounter
	h.d.deps.Now = func() time.Time { return n.now }
	h.d.deps.Walk = func(string) (int64, error) { n.walks++; return 3 * gib, nil }
	if backing == BackingDirectory {
		h.loops.probeErr = []error{errors.New("no loop devices")}
	}
	h.create(t, createReq("pvc-a", 10*gib))
	h.run.calls = nil

	kubelet := t.TempDir()
	n.staging = filepath.Join(kubelet, "staging")
	n.target = filepath.Join(kubelet, "pods", "mount")
	for _, dir := range []string{n.staging, n.target} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return n
}

func (n *nodeHarness) context(backing Backing) map[string]string {
	return map[string]string{BackingAttribute: string(backing)}
}

func (n *nodeHarness) stage(backing Backing) error {
	_, err := n.d.Node().NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId: "pvc-a", StagingTargetPath: n.staging, VolumeContext: n.context(backing),
		VolumeCapability: createReq("x", 1).VolumeCapabilities[0],
	})
	return err
}

func (n *nodeHarness) publish(backing Backing) error {
	_, err := n.d.Node().NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId: "pvc-a", StagingTargetPath: n.staging, TargetPath: n.target,
		VolumeContext: n.context(backing), VolumeCapability: createReq("x", 1).VolumeCapabilities[0],
	})
	return err
}

// mountsAt lists the fake's mounts at path. The fake records paths with their
// symlinks resolved, and a temporary directory can sit behind one.
func (n *nodeHarness) mountsAt(path string) []mount.MountPoint {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	var found []mount.MountPoint
	for _, mp := range n.mounter.MountPoints {
		if mp.Path == path {
			found = append(found, mp)
		}
	}
	return found
}

func TestStagingALoopFileAttachesAndMountsIt(t *testing.T) { // U-30
	n := newNodeHarness(t, BackingLoopFile)
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatal(err)
	}
	mps := n.mountsAt(n.staging)
	if len(mps) != 1 || mps[0].Device != "/dev/loop9" || mps[0].Type != "ext4" {
		t.Fatalf("mounts at staging = %+v, want /dev/loop9 as ext4", mps)
	}
	// The device is released once it is mounted, so the mount is what holds
	// it and unmounting detaches it.
	if n.loops.attaches != 1 || n.loops.released != 1 {
		t.Fatalf("attaches = %d, releases = %d, want 1 and 1", n.loops.attaches, n.loops.released)
	}
}

func TestStagingMountsTheDeviceAlreadyAttached(t *testing.T) { // U-31
	n := newNodeHarness(t, BackingLoopFile)
	n.loops.attached[filepath.Join(n.root, "pvc-a.img")] = "/dev/loop2"
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatal(err)
	}
	if mps := n.mountsAt(n.staging); len(mps) != 1 || mps[0].Device != "/dev/loop2" {
		t.Fatalf("mounts at staging = %+v, want /dev/loop2", mps)
	}
	if n.loops.attaches != 0 {
		t.Fatalf("attaches = %d, want none", n.loops.attaches)
	}
}

func TestStagingWhatIsAlreadyMountedDoesNothing(t *testing.T) { // U-32
	n := newNodeHarness(t, BackingLoopFile)
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatal(err)
	}
	before := len(n.mounter.GetLog())
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatal(err)
	}
	if after := len(n.mounter.GetLog()); after != before || n.loops.attaches != 1 || len(n.run.calls) != 0 {
		t.Fatalf("second stage acted: mounts %d -> %d, attaches %d", before, after, n.loops.attaches)
	}
}

func TestStagingALoopFileWithoutLoopDevicesFails(t *testing.T) { // U-33
	n := newNodeHarness(t, BackingLoopFile)
	n.loops.attachErr = loopdev.ErrNoLoopDevices
	err := n.stage(BackingLoopFile)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("stage = %v, want FailedPrecondition", err)
	}
	if st, _ := status.FromError(err); st == nil || !strings.Contains(st.Message(), "no loop devices") {
		t.Fatalf("message %q does not name the cause", err)
	}
	if len(n.mountsAt(n.staging)) != 0 {
		t.Fatal("something was mounted")
	}
}

func TestStagingADirectoryDoesNothing(t *testing.T) { // U-34
	n := newNodeHarness(t, BackingDirectory)
	if err := n.stage(BackingDirectory); err != nil {
		t.Fatal(err)
	}
	if len(n.mounter.GetLog()) != 0 || len(n.run.calls) != 0 || n.loops.attaches != 0 {
		t.Fatal("staging a directory acted")
	}
}

func TestPublishingBindMountsTheVolume(t *testing.T) { // U-35
	for _, tc := range []struct {
		backing Backing
		source  func(n *nodeHarness) string
	}{
		{BackingLoopFile, func(n *nodeHarness) string { return n.staging }},
		{BackingDirectory, func(n *nodeHarness) string { return filepath.Join(n.root, "pvc-a") }},
	} {
		t.Run(string(tc.backing), func(t *testing.T) {
			n := newNodeHarness(t, tc.backing)
			if err := n.stage(tc.backing); err != nil {
				t.Fatal(err)
			}
			if err := n.publish(tc.backing); err != nil {
				t.Fatal(err)
			}
			// On Linux the fake mounter records a bind mount of a mount point
			// under that mount's device, so the staged loop device names the
			// staging directory as well.
			source := tc.source(n)
			sources := []string{source}
			for _, mp := range n.mountsAt(source) {
				sources = append(sources, mp.Device)
			}
			mps := n.mountsAt(n.target)
			names := func(s string) bool { return mps[0].Device == s || sameFile(mps[0].Device, s) }
			if len(mps) != 1 || !slices.ContainsFunc(sources, names) || !slices.Contains(mps[0].Opts, "bind") {
				t.Fatalf("mounts at target = %+v, want a bind mount of %s", mps, source)
			}
		})
	}
}

func TestPublishingWhatIsAlreadyMountedDoesNothing(t *testing.T) { // U-36
	n := newNodeHarness(t, BackingDirectory)
	if err := n.publish(BackingDirectory); err != nil {
		t.Fatal(err)
	}
	before := len(n.mounter.GetLog())
	if err := n.publish(BackingDirectory); err != nil {
		t.Fatal(err)
	}
	if after := len(n.mounter.GetLog()); after != before {
		t.Fatalf("second publish mounted again: %d -> %d", before, after)
	}
}

func TestUnmountingWhatIsNotMountedSucceeds(t *testing.T) { // U-37
	n := newNodeHarness(t, BackingLoopFile)
	ctx := context.Background()
	if _, err := n.d.Node().NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId: "pvc-a", TargetPath: n.target,
	}); err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	if _, err := n.d.Node().NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: "pvc-a", StagingTargetPath: n.staging,
	}); err != nil {
		t.Fatalf("unstage: %v", err)
	}
	if len(n.mounter.GetLog()) != 0 {
		t.Fatalf("mounter actions = %v, want none", n.mounter.GetLog())
	}
}

func TestUnpublishingAndUnstagingUnmount(t *testing.T) {
	n := newNodeHarness(t, BackingLoopFile)
	ctx := context.Background()
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatal(err)
	}
	if err := n.publish(BackingLoopFile); err != nil {
		t.Fatal(err)
	}
	if _, err := n.d.Node().NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId: "pvc-a", TargetPath: n.target,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.d.Node().NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: "pvc-a", StagingTargetPath: n.staging,
	}); err != nil {
		t.Fatal(err)
	}
	if len(n.mounter.MountPoints) != 0 {
		t.Fatalf("mounts left = %+v", n.mounter.MountPoints)
	}
}

func TestADirectoryIsWalkedAtMostOnceAMinute(t *testing.T) { // U-38
	n := newNodeHarness(t, BackingDirectory)
	ctx := context.Background()
	req := &csi.NodeGetVolumeStatsRequest{VolumeId: "pvc-a", VolumePath: n.target}

	stats := func() *csi.NodeGetVolumeStatsResponse {
		t.Helper()
		resp, err := n.d.Node().NodeGetVolumeStats(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	first := stats()
	n.now = n.now.Add(59 * time.Second)
	stats()
	if n.walks != 1 {
		t.Fatalf("walks within the minute = %d, want 1", n.walks)
	}
	n.now = n.now.Add(time.Second)
	stats()
	if n.walks != 2 {
		t.Fatalf("walks after the minute = %d, want 2", n.walks)
	}

	var bytes *csi.VolumeUsage
	for _, u := range first.Usage {
		if u.Unit == csi.VolumeUsage_BYTES {
			bytes = u
		}
	}
	if bytes == nil || bytes.Total != 10*gib || bytes.Used != 3*gib || bytes.Available != 7*gib {
		t.Fatalf("byte usage = %+v, want 10 GiB total, 3 used, 7 available", bytes)
	}
}

// sameFile reports whether two paths name the same file, either one possibly
// behind a symlink.
func sameFile(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// sameDeviceMounter answers IsLikelyNotMountPoint the way a kernel without
// statx mount-root support does for a bind mount from the same filesystem:
// not a mount point, because the device numbers match. Its mount table, which
// IsMountPoint consults, still lists the mount.
type sameDeviceMounter struct{ *mount.FakeMounter }

func (sameDeviceMounter) IsLikelyNotMountPoint(string) (bool, error) { return true, nil }

// A Directory volume is a bind mount from the root filesystem, which the
// cheap device-number check misses on kernels before 5.8. Unpublish still
// unmounts it, or removing the target fails with EBUSY and the pod stays
// Terminating (U-126).
func TestABindMountOnTheSameFilesystemIsUnpublished(t *testing.T) {
	n := newNodeHarness(t, BackingDirectory)
	ctx := context.Background()
	if err := n.stage(BackingDirectory); err != nil {
		t.Fatal(err)
	}
	if err := n.publish(BackingDirectory); err != nil {
		t.Fatal(err)
	}
	n.d.deps.Mounter = sameDeviceMounter{n.mounter}
	if _, err := n.d.Node().NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId: "pvc-a", TargetPath: n.target,
	}); err != nil {
		t.Fatal(err)
	}
	if len(n.mounter.MountPoints) != 0 {
		t.Fatalf("mounts left = %+v", n.mounter.MountPoints)
	}
}
