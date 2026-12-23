// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the sweep that deletes volumes no PV describes
// (design-controlplane-storage.md §5.8, test plan U-133 to U-145).

package controlplanestorage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/mount-utils"
)

// sweepNow is the clock every sweep test reads.
var sweepNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// sweepHarness is a harness whose driver can sweep: a fixed clock, a mount
// table, a scripted PV list, and the events it records.
type sweepHarness struct {
	*harness
	mounter *mount.FakeMounter
	pvs     []corev1.PersistentVolume
	listErr error
	pvcs    []corev1.PersistentVolumeClaim
	pvcErr  error
	events  []string
}

func newSweepHarness(t *testing.T) *sweepHarness {
	t.Helper()
	h := &sweepHarness{harness: newHarness(t, 100*gib), mounter: mount.NewFakeMounter(nil)}
	h.d.deps.Now = func() time.Time { return sweepNow }
	h.d.deps.Mounter = h.mounter
	h.d.deps.PersistentVolumes = func(context.Context) ([]corev1.PersistentVolume, error) {
		return h.pvs, h.listErr
	}
	h.d.deps.PersistentVolumeClaims = func(context.Context) ([]corev1.PersistentVolumeClaim, error) {
		return h.pvcs, h.pvcErr
	}
	h.d.deps.Event = func(reason, message string) { h.events = append(h.events, reason+": "+message) }
	return h
}

// volume records a volume of the given backing whose metadata was written
// age ago, with its image or directory.
func (h *sweepHarness) volume(t *testing.T, name string, backing Backing, size int64, age time.Duration) {
	t.Helper()
	if err := h.d.writeMeta(volumeMeta{Name: name, Size: size, Backing: backing}); err != nil {
		t.Fatal(err)
	}
	switch backing {
	case BackingLoopFile:
		if err := os.WriteFile(h.d.imagePath(name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	case BackingDirectory:
		if err := os.Mkdir(h.d.dirPath(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	at := sweepNow.Add(-age)
	if err := os.Chtimes(h.d.metaPath(name), at, at); err != nil {
		t.Fatal(err)
	}
}

// pv returns a PV of driver for the volume handle, pinned to node.
func pv(driver, handle, node string) corev1.PersistentVolume {
	return corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: handle},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: handle},
			},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key: TopologyKey, Operator: corev1.NodeSelectorOpIn, Values: []string{node},
				}}}},
			}},
		},
	}
}

func (h *sweepHarness) sweep(t *testing.T) []string {
	t.Helper()
	deleted, err := h.d.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	return deleted
}

// gone reports whether nothing of the volume is left under the root.
func (h *sweepHarness) gone(name string) bool {
	return !exists(h.d.metaPath(name)) && !exists(h.d.imagePath(name)) && !exists(h.d.dirPath(name))
}

// U-133, U-134.
func TestTheSweepDeletesAVolumeNoPVDescribes(t *testing.T) {
	h := newSweepHarness(t)
	h.volume(t, "pvc-loop", BackingLoopFile, gib, 11*time.Minute)
	h.volume(t, "pvc-dir", BackingDirectory, gib, 11*time.Minute)

	deleted := h.sweep(t)

	slices.Sort(deleted)
	if want := []string{"pvc-dir", "pvc-loop"}; !slices.Equal(deleted, want) {
		t.Fatalf("deleted = %v, want %v", deleted, want)
	}
	for _, name := range []string{"pvc-loop", "pvc-dir"} {
		if !h.gone(name) {
			t.Errorf("%s still has files under the root", name)
		}
	}
	if len(h.events) != 2 {
		t.Fatalf("events = %v, want one per deleted volume", h.events)
	}
	for _, e := range h.events {
		if !slices.Contains([]string{
			leftoverDeletedReason + ": " + leftoverMessage("pvc-loop"),
			leftoverDeletedReason + ": " + leftoverMessage("pvc-dir"),
		}, e) {
			t.Errorf("unexpected event %q", e)
		}
	}
}

// U-135, U-144.
func TestTheSweepKeepsAVolumeItsPVPlacesHere(t *testing.T) {
	t.Run("empty root", func(t *testing.T) {
		h := newSweepHarness(t)
		if deleted := h.sweep(t); len(deleted) != 0 || len(h.events) != 0 {
			t.Fatalf("deleted %v with events %v from an empty root", deleted, h.events)
		}
	})
	t.Run("every volume has its PV here", func(t *testing.T) {
		h := newSweepHarness(t)
		h.volume(t, "pvc-a", BackingLoopFile, gib, time.Hour)
		h.volume(t, "pvc-b", BackingDirectory, gib, time.Hour)
		h.pvs = []corev1.PersistentVolume{pv(DriverName, "pvc-a", testNode), pv(DriverName, "pvc-b", testNode)}

		if deleted := h.sweep(t); len(deleted) != 0 || len(h.events) != 0 {
			t.Fatalf("deleted %v with events %v", deleted, h.events)
		}
		if !exists(h.d.imagePath("pvc-a")) || !exists(h.d.dirPath("pvc-b")) ||
			!exists(h.d.metaPath("pvc-a")) || !exists(h.d.metaPath("pvc-b")) {
			t.Fatal("a volume with a PV on this node lost files")
		}
	})
}

// U-136.
func TestTheSweepDeletesAVolumeWhosePVIsElsewhere(t *testing.T) {
	h := newSweepHarness(t)
	h.volume(t, "pvc-a", BackingLoopFile, gib, time.Hour)
	h.pvs = []corev1.PersistentVolume{pv(DriverName, "pvc-a", "another-node")}

	if deleted := h.sweep(t); !slices.Equal(deleted, []string{"pvc-a"}) {
		t.Fatalf("deleted = %v, want [pvc-a]", deleted)
	}
	if !h.gone("pvc-a") {
		t.Fatal("pvc-a still has files under the root")
	}
}

// U-137.
func TestTheSweepReadsOnlyThisDriversPVs(t *testing.T) {
	h := newSweepHarness(t)
	h.volume(t, "pvc-a", BackingDirectory, gib, time.Hour)
	h.pvs = []corev1.PersistentVolume{pv("csi.simplyblock.io", "pvc-a", testNode)}

	if deleted := h.sweep(t); !slices.Equal(deleted, []string{"pvc-a"}) {
		t.Fatalf("deleted = %v, want [pvc-a]: another driver's PV describes no volume of this one", deleted)
	}
}

// U-138, U-139.
func TestTheSweepWaitsOutTheGracePeriod(t *testing.T) {
	for _, tc := range []struct {
		name    string
		age     time.Duration
		deleted bool
	}{
		{"five minutes", 5 * time.Minute, false},
		{"exactly ten minutes", sweepGrace, false},
		{"a second past ten minutes", sweepGrace + time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSweepHarness(t)
			h.volume(t, "pvc-a", BackingLoopFile, gib, tc.age)

			deleted := h.sweep(t)

			if got := len(deleted) == 1; got != tc.deleted {
				t.Fatalf("deleted = %v, want deleted %v", deleted, tc.deleted)
			}
			if h.gone("pvc-a") != tc.deleted {
				t.Fatalf("files gone = %v, want %v", h.gone("pvc-a"), tc.deleted)
			}
		})
	}
}

// U-140, U-141.
func TestTheSweepKeepsAVolumeInUse(t *testing.T) {
	t.Run("attached loop file", func(t *testing.T) {
		h := newSweepHarness(t)
		h.volume(t, "pvc-a", BackingLoopFile, gib, time.Hour)
		h.loops.attached[h.d.imagePath("pvc-a")] = "/dev/loop3"

		if deleted := h.sweep(t); len(deleted) != 0 {
			t.Fatalf("deleted %v while its image is attached", deleted)
		}
		if h.gone("pvc-a") {
			t.Fatal("an attached volume lost its files")
		}
	})
	t.Run("bind-mounted directory", func(t *testing.T) {
		h := newSweepHarness(t)
		h.volume(t, "pvc-a", BackingDirectory, gib, time.Hour)
		// The mount table holds resolved paths, and the temporary root can sit
		// behind a symlink (/var on macOS).
		source, err := filepath.EvalSymlinks(h.d.dirPath("pvc-a"))
		if err != nil {
			t.Fatal(err)
		}
		h.mounter.MountPoints = append(h.mounter.MountPoints, mount.MountPoint{
			Device: source,
			Path:   "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pvc-a/mount",
			Type:   "none",
			Opts:   []string{"bind"},
		})

		if deleted := h.sweep(t); len(deleted) != 0 {
			t.Fatalf("deleted %v while its directory is mounted", deleted)
		}
		if h.gone("pvc-a") {
			t.Fatal("a mounted volume lost its files")
		}
	})
}

// U-142.
func TestTheSweepDeletesNothingWithoutThePVList(t *testing.T) {
	h := newSweepHarness(t)
	h.volume(t, "pvc-a", BackingLoopFile, gib, time.Hour)
	h.listErr = errors.New("the API server is unreachable")

	deleted, err := h.d.Sweep(context.Background())

	if err == nil {
		t.Fatal("Sweep returned no error for a failed PV list")
	}
	if len(deleted) != 0 || h.gone("pvc-a") || len(h.events) != 0 {
		t.Fatalf("deleted %v, events %v, without a PV list", deleted, h.events)
	}
}

// U-143.
func TestTheSweepLeavesAnImageWithoutMetadata(t *testing.T) {
	h := newSweepHarness(t)
	if err := os.WriteFile(h.d.imagePath("pvc-a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := sweepNow.Add(-time.Hour)
	if err := os.Chtimes(h.d.imagePath("pvc-a"), old, old); err != nil {
		t.Fatal(err)
	}

	if deleted := h.sweep(t); len(deleted) != 0 {
		t.Fatalf("deleted %v", deleted)
	}
	if !exists(h.d.imagePath("pvc-a")) {
		t.Fatal("an image without metadata was removed")
	}
}

// U-145.
func TestTheSweepReturnsTheCapacity(t *testing.T) {
	h := newSweepHarness(t)
	h.volume(t, "pvc-a", BackingDirectory, 10*gib, time.Hour)
	before := mustAvailable(t, h.d)

	h.sweep(t)

	if got, want := mustAvailable(t, h.d), before+10*gib; got != want {
		t.Fatalf("available = %d after the sweep, want %d", got, want)
	}
}

// claim returns a claim with the given UID, which names the volume
// `pvc-<uid>` the provisioner asks for.
func claim(uid string) corev1.PersistentVolumeClaim {
	return corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "data", Namespace: "simplyblock", UID: types.UID(uid),
	}}
}

// U-146.
func TestTheSweepKeepsAVolumeWhoseClaimExists(t *testing.T) {
	h := newSweepHarness(t)
	h.volume(t, "pvc-1111", BackingLoopFile, gib, time.Hour)
	h.volume(t, "pvc-2222", BackingLoopFile, gib, time.Hour)
	h.pvcs = []corev1.PersistentVolumeClaim{claim("1111")}

	if deleted := h.sweep(t); !slices.Equal(deleted, []string{"pvc-2222"}) {
		t.Fatalf("deleted = %v, want [pvc-2222]: pvc-1111's claim still exists, so its PV may still be on the way", deleted)
	}
	if h.gone("pvc-1111") {
		t.Fatal("the volume of an existing claim lost its files")
	}
}

// U-147.
func TestARepeatedCreateRestartsTheGracePeriod(t *testing.T) {
	h := newSweepHarness(t)
	req := createReq("pvc-a", gib)
	h.create(t, req)
	old := sweepNow.Add(-time.Hour)
	if err := os.Chtimes(h.d.metaPath("pvc-a"), old, old); err != nil {
		t.Fatal(err)
	}

	// The provisioner retries and gets the existing volume back, so the
	// volume is wanted again from now on.
	h.create(t, req)

	if deleted := h.sweep(t); len(deleted) != 0 {
		t.Fatalf("deleted %v right after the provisioner asked for it again", deleted)
	}
}

// U-148.
func TestTheSweepDeletesNothingWithoutTheClaimList(t *testing.T) {
	h := newSweepHarness(t)
	h.volume(t, "pvc-a", BackingLoopFile, gib, time.Hour)
	h.pvcErr = errors.New("the API server is unreachable")

	deleted, err := h.d.Sweep(context.Background())

	if err == nil {
		t.Fatal("Sweep returned no error for a failed claim list")
	}
	if len(deleted) != 0 || h.gone("pvc-a") {
		t.Fatalf("deleted %v without a claim list", deleted)
	}
}
