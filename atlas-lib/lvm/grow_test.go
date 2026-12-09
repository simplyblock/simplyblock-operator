// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package lvm

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestManager_ExpandPhysicalVolume(t *testing.T) {
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{}}
	mgr := NewManagerWithRunner(fake.run)
	if err := mgr.ExpandPhysicalVolume(context.Background(), PhysicalVolume{DevicePath: "/dev/nvme0n1"}); err != nil {
		t.Fatalf("ExpandPhysicalVolume: %v", err)
	}
	want := []string{"pvresize", "/dev/nvme0n1"}
	if !reflect.DeepEqual(fake.mutating(), [][]string{want}) {
		t.Errorf("recorded call = %v, want %v", fake.calls, want)
	}
}

func TestManager_ExtendVolumeGroup(t *testing.T) {
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{}}
	mgr := NewManagerWithRunner(fake.run)
	vg := VolumeGroup{Name: "striped-vg"}
	if err := mgr.ExtendVolumeGroup(context.Background(), vg, PhysicalVolume{DevicePath: "/dev/nvme1n1"}); err != nil {
		t.Fatalf("ExtendVolumeGroup: %v", err)
	}
	want := []string{"vgextend", "striped-vg", "/dev/nvme1n1"}
	if !reflect.DeepEqual(fake.mutating(), [][]string{want}) {
		t.Errorf("recorded call = %v, want %v", fake.calls, want)
	}
}

func TestManager_ExtendVolumeGroup_WrapsRunnerError(t *testing.T) {
	wantErr := errors.New("insufficient free extents")
	key := joinKey([]string{"vgextend", "striped-vg", "/dev/nvme1n1"})
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{key: wantErr}}
	mgr := NewManagerWithRunner(fake.run)
	vg := VolumeGroup{Name: "striped-vg"}
	err := mgr.ExtendVolumeGroup(context.Background(), vg, PhysicalVolume{DevicePath: "/dev/nvme1n1"})
	if !errors.Is(err, wantErr) {
		t.Errorf("ExtendVolumeGroup() error = %v, want wrapping %v", err, wantErr)
	}
}

func TestManager_ExpandLogicalVolume(t *testing.T) {
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{}}
	mgr := NewManagerWithRunner(fake.run)
	lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vdo-abc123"}, Name: "vdopool"}
	err := mgr.ExpandLogicalVolume(context.Background(), lv)
	if err != nil {
		t.Fatalf("ExpandLogicalVolume: %v", err)
	}
	// The "+" prefix is what makes this additive rather than an absolute
	// target. See the method's doc comment for why an unprefixed 100%FREE
	// would be a real bug here.
	want := []string{"lvextend", "-l+100%FREE", "vdo-abc123/vdopool"}
	if !reflect.DeepEqual(fake.mutating(), [][]string{want}) {
		t.Errorf("recorded call = %v, want %v", fake.calls, want)
	}
}

func TestManager_LogicalVolumeSize(t *testing.T) {
	key := joinKey([]string{
		"lvs", "--noheadings", "--units", "b", "--nosuffix", "-o", "lv_size",
		"vdo-abc123/vdopool",
	})
	fake := &fakeRunner{out: map[string]string{key: "  8589934592\n"}, err: map[string]error{}}
	mgr := NewManagerWithRunner(fake.run)
	lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vdo-abc123"}, Name: "vdopool"}
	got, err := mgr.LogicalVolumeSize(context.Background(), lv)
	if err != nil {
		t.Fatalf("LogicalVolumeSize: %v", err)
	}
	if got != 8589934592 {
		t.Errorf("LogicalVolumeSize() = %d, want 8589934592", got)
	}
}

func TestManager_LogicalVolumeSize_UnparsableOutput(t *testing.T) {
	key := joinKey([]string{
		"lvs", "--noheadings", "--units", "b", "--nosuffix", "-o", "lv_size",
		"vdo-abc123/vdopool",
	})
	fake := &fakeRunner{out: map[string]string{key: "not a number"}, err: map[string]error{}}
	mgr := NewManagerWithRunner(fake.run)
	lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vdo-abc123"}, Name: "vdopool"}
	if _, err := mgr.LogicalVolumeSize(context.Background(), lv); err == nil {
		t.Error("expected an error for unparsable lvs output")
	}
}

func TestManager_ExtendLogicalVolumeToSize(t *testing.T) {
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{}}
	mgr := NewManagerWithRunner(fake.run)
	lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vdo-abc123"}, Name: "abc123"}
	err := mgr.ExtendLogicalVolumeToSize(context.Background(), lv, 8589934592)
	if err != nil {
		t.Fatalf("ExtendLogicalVolumeToSize: %v", err)
	}
	want := []string{"lvextend", "-L8589934592B", "vdo-abc123/abc123"}
	if !reflect.DeepEqual(fake.mutating(), [][]string{want}) {
		t.Errorf("recorded call = %v, want %v", fake.calls, want)
	}
}

func TestManager_ExtendLogicalVolumeToSize_WrapsRunnerError(t *testing.T) {
	wantErr := errors.New("insufficient free extents")
	key := joinKey([]string{"lvextend", "-L100B", "vdo-abc123/abc123"})
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{key: wantErr}}
	mgr := NewManagerWithRunner(fake.run)
	lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vdo-abc123"}, Name: "abc123"}
	err := mgr.ExtendLogicalVolumeToSize(context.Background(), lv, 100)
	if !errors.Is(err, wantErr) {
		t.Errorf("ExtendLogicalVolumeToSize() error = %v, want wrapping %v", err, wantErr)
	}
}

// A grow that finds the volume already at its target has done what was asked.
// kubelet reissues NodeExpandVolume after a successful one, and lvextend reports
// a no-op as a failure, so a caller taking it at face value fails an expansion
// that had already happened.
func TestManager_ExpandLogicalVolume_AlreadyAtTarget(t *testing.T) {
	key := joinKey([]string{"lvextend", "-l+100%FREE", "vg1/lv1"})
	fake := &fakeRunner{
		out: map[string]string{},
		err: map[string]error{key: errors.New(
			"New size (1535 extents) not larger than existing size (1535 extents)")},
	}
	mgr := NewManagerWithRunner(fake.run)

	lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vg1"}, Name: "lv1"}
	if err := mgr.ExpandLogicalVolume(context.Background(), lv); err != nil {
		t.Errorf("ExpandLogicalVolume on a volume already at its target = %v, want nil", err)
	}
}

func TestManager_ExtendLogicalVolumeToSize_AlreadyAtTarget(t *testing.T) {
	key := joinKey([]string{"lvextend", "-L4096B", "vg1/lv1"})
	fake := &fakeRunner{
		out: map[string]string{},
		err: map[string]error{key: errors.New("New size given (1 extents) not larger than existing size (1 extents)")},
	}
	mgr := NewManagerWithRunner(fake.run)

	lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vg1"}, Name: "lv1"}
	if err := mgr.ExtendLogicalVolumeToSize(context.Background(), lv, 4096); err != nil {
		t.Errorf("ExtendLogicalVolumeToSize on a volume already at its target = %v, want nil", err)
	}
}

// A grow that failed for any other reason still fails. Convergence covers the one
// message that means there was nothing to do, and widening it would swallow a
// volume group that ran out of space.
func TestManager_ExpandLogicalVolume_OtherFailuresStillFail(t *testing.T) {
	for _, msg := range []string{
		"Insufficient free space: 256 extents needed, but only 0 available",
		"Volume group vg1 not found",
	} {
		key := joinKey([]string{"lvextend", "-l+100%FREE", "vg1/lv1"})
		fake := &fakeRunner{out: map[string]string{}, err: map[string]error{key: errors.New(msg)}}
		mgr := NewManagerWithRunner(fake.run)

		lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vg1"}, Name: "lv1"}
		if err := mgr.ExpandLogicalVolume(context.Background(), lv); err == nil {
			t.Errorf("ExpandLogicalVolume swallowed %q", msg)
		}
	}
}

// Regression: 2026-11-26-lvextend-matches-existing-size. lvextend has a second
// wording for a volume already at its target, `matches existing size`, which it
// prints when the free space it was asked to add is zero. It is the same state
// as `not larger than existing size`, and both calls treated it as a failure:
// every bring-up of an LVM stack that grows onto the volume failed on a volume
// group with nothing free.
func TestManager_LvextendMatchingTheExistingSizeIsAlreadyAtTarget(t *testing.T) {
	const msg = "New size (254 extents) matches existing size (254 extents)."
	lv := LogicalVolume{VolumeGroup: VolumeGroup{Name: "vg1"}, Name: "lv1"}

	t.Run("relative", func(t *testing.T) {
		key := joinKey([]string{"lvextend", "-l+100%FREE", "vg1/lv1"})
		fake := &fakeRunner{out: map[string]string{}, err: map[string]error{key: errors.New(msg)}}
		if err := NewManagerWithRunner(fake.run).ExpandLogicalVolume(context.Background(), lv); err != nil {
			t.Errorf("ExpandLogicalVolume on a volume group with nothing free = %v, want nil", err)
		}
	})
	t.Run("absolute", func(t *testing.T) {
		key := joinKey([]string{"lvextend", "-L4096B", "vg1/lv1"})
		fake := &fakeRunner{out: map[string]string{}, err: map[string]error{key: errors.New(msg)}}
		if err := NewManagerWithRunner(fake.run).ExtendLogicalVolumeToSize(context.Background(), lv, 4096); err != nil {
			t.Errorf("ExtendLogicalVolumeToSize to the size the volume has = %v, want nil", err)
		}
	})
}
