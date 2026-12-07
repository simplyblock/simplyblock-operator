// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package lvm

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestManager_ImportClonedVolumeGroup(t *testing.T) {
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{}}
	mgr := NewManagerWithRunner(fake.run)
	vg := VolumeGroup{Name: "vdo-clone1"}
	pv := PhysicalVolume{DevicePath: "/dev/nvme1n1"}
	if err := mgr.ImportClonedVolumeGroup(context.Background(), vg, pv); err != nil {
		t.Fatalf("ImportClonedVolumeGroup: %v", err)
	}
	want := []string{"vgimportclone", "--devices", "/dev/nvme1n1", "--basevgname", "vdo-clone1", "/dev/nvme1n1"}
	if !reflect.DeepEqual(fake.mutating(), [][]string{want}) {
		t.Errorf("recorded call = %v, want %v", fake.calls, want)
	}
}

func TestManager_ImportClonedVolumeGroup_WrapsRunnerError(t *testing.T) {
	wantErr := errors.New("device or resource busy")
	key := joinKey([]string{"vgimportclone", "--devices", "/dev/nvme1n1", "--basevgname", "vdo-clone1", "/dev/nvme1n1"})
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{key: wantErr}}
	mgr := NewManagerWithRunner(fake.run)
	vg := VolumeGroup{Name: "vdo-clone1"}
	pv := PhysicalVolume{DevicePath: "/dev/nvme1n1"}
	err := mgr.ImportClonedVolumeGroup(context.Background(), vg, pv)
	if !errors.Is(err, wantErr) {
		t.Errorf("ImportClonedVolumeGroup() error = %v, want wrapping %v", err, wantErr)
	}
}

func TestManager_RenameLogicalVolume(t *testing.T) {
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{}}
	mgr := NewManagerWithRunner(fake.run)
	vg := VolumeGroup{Name: "vdo-clone1"}
	err := mgr.RenameLogicalVolume(context.Background(), vg, "source-lv", "clone1")
	if err != nil {
		t.Fatalf("RenameLogicalVolume: %v", err)
	}
	want := []string{"lvrename", "vdo-clone1", "source-lv", "clone1"}
	if !reflect.DeepEqual(fake.mutating(), [][]string{want}) {
		t.Errorf("recorded call = %v, want %v", fake.calls, want)
	}
}

// The composite's whole value is the order and the conditions, so these tests
// assert the recorded command sequence, not just individual calls.
func TestManager_ResolveClonedVolumeGroup_ResolvesAForeignIdentity(t *testing.T) {
	pvs := joinKey([]string{
		"pvs", "--devices", "/dev/nvme1n1", "--reportformat", "json", "-o", "vg_name", "/dev/nvme1n1",
	})
	lvs := joinKey([]string{"lvs", "--reportformat", "json", "-o", "lv_name", "vdo-clone1"})
	fake := &fakeRunner{
		out: map[string]string{
			pvs: `{"report":[{"pv":[{"vg_name":"vdo-source"}]}]}`,
			lvs: `{"report":[{"lv":[{"lv_name":"vdopool"},{"lv_name":"source-lv"}]}]}`,
		},
		err: map[string]error{},
	}
	mgr := NewManagerWithRunner(fake.run)

	pv := PhysicalVolume{DevicePath: "/dev/nvme1n1"}
	vg := VolumeGroup{Name: "vdo-clone1"}
	previous, err := mgr.ResolveClonedVolumeGroup(context.Background(), pv, vg, "clone1", nil, "vdopool")
	if err != nil {
		t.Fatalf("ResolveClonedVolumeGroup: %v", err)
	}
	if want := (VolumeGroup{Name: "vdo-source"}); previous != want {
		t.Errorf("previous VG = %v, want %v", previous, want)
	}
	want := [][]string{
		{"pvscan", "--devices", "/dev/nvme1n1", "--cache"},
		{"vgimportclone", "--devices", "/dev/nvme1n1", "--basevgname", "vdo-clone1", "/dev/nvme1n1"},
		{"lvrename", "vdo-clone1", "source-lv", "clone1"},
	}
	if !reflect.DeepEqual(fake.mutating(), want) {
		t.Errorf("recorded calls =\n%v\nwant\n%v", fake.mutating(), want)
	}
}

// A device already carrying this volume's own identity, and a blank one, are
// both left completely alone: no import, no rename.
func TestManager_ResolveClonedVolumeGroup_NoOps(t *testing.T) {
	pvs := joinKey([]string{
		"pvs", "--devices", "/dev/nvme1n1", "--reportformat", "json", "-o", "vg_name", "/dev/nvme1n1",
	})
	tests := []struct {
		name string
		out  string
	}{
		{"already this volume's identity", `{"report":[{"pv":[{"vg_name":"vdo-clone1"}]}]}`},
		{"blank device", `{"report":[{"pv":[]}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeRunner{out: map[string]string{pvs: tt.out}, err: map[string]error{}}
			mgr := NewManagerWithRunner(fake.run)
			pv := PhysicalVolume{DevicePath: "/dev/nvme1n1"}
			vg := VolumeGroup{Name: "vdo-clone1"}
			previous, err := mgr.ResolveClonedVolumeGroup(context.Background(), pv, vg, "clone1", nil, "vdopool")
			if err != nil {
				t.Fatalf("ResolveClonedVolumeGroup: %v", err)
			}
			if previous != (VolumeGroup{}) {
				t.Errorf("previous VG = %v, want the zero value (nothing resolved)", previous)
			}
			for _, call := range fake.calls {
				if call[0] == "vgimportclone" || call[0] == "lvrename" {
					t.Errorf("ran %v against a device that needed no resolution", call)
				}
			}
		})
	}
}

// The structural LV a stack names identically in every volume (VDO's pool) must
// survive: renaming it would break the stack the clone is supposed to become.
func TestManager_ResolveClonedVolumeGroup_PreservesStructuralLVs(t *testing.T) {
	pvs := joinKey([]string{
		"pvs", "--devices", "/dev/nvme1n1", "--reportformat", "json", "-o", "vg_name", "/dev/nvme1n1",
	})
	lvs := joinKey([]string{"lvs", "--reportformat", "json", "-o", "lv_name", "vdo-clone1"})
	fake := &fakeRunner{
		out: map[string]string{
			pvs: `{"report":[{"pv":[{"vg_name":"vdo-source"}]}]}`,
			lvs: `{"report":[{"lv":[{"lv_name":"vdopool"}]}]}`,
		},
		err: map[string]error{},
	}
	mgr := NewManagerWithRunner(fake.run)

	pv := PhysicalVolume{DevicePath: "/dev/nvme1n1"}
	vg := VolumeGroup{Name: "vdo-clone1"}
	if _, err := mgr.ResolveClonedVolumeGroup(context.Background(), pv, vg, "clone1", nil, "vdopool"); err != nil {
		t.Fatalf("ResolveClonedVolumeGroup: %v", err)
	}
	for _, call := range fake.calls {
		if call[0] == "lvrename" {
			t.Errorf("renamed the preserved pool LV: %v", call)
		}
	}
}

// A failed cache refresh is not fatal: the content probe that follows reads the
// device directly.
func TestManager_ResolveClonedVolumeGroup_SurvivesAFailedRescan(t *testing.T) {
	pvs := joinKey([]string{
		"pvs", "--devices", "/dev/nvme1n1", "--reportformat", "json", "-o", "vg_name", "/dev/nvme1n1",
	})
	fake := &fakeRunner{
		out: map[string]string{pvs: `{"report":[{"pv":[{"vg_name":"vdo-clone1"}]}]}`},
		err: map[string]error{
			joinKey([]string{"pvscan", "--devices", "/dev/nvme1n1", "--cache"}): errors.New("pvscan failed"),
		},
	}
	mgr := NewManagerWithRunner(fake.run)
	pv := PhysicalVolume{DevicePath: "/dev/nvme1n1"}
	vg := VolumeGroup{Name: "vdo-clone1"}
	if _, err := mgr.ResolveClonedVolumeGroup(context.Background(), pv, vg, "clone1", nil); err != nil {
		t.Errorf("ResolveClonedVolumeGroup: %v, want the failed pvscan to be non-fatal", err)
	}
}

func TestManager_ResolveClonedVolumeGroup_WrapsAProbeFailure(t *testing.T) {
	wantErr := errors.New("input/output error")
	pvs := joinKey([]string{
		"pvs", "--devices", "/dev/nvme1n1", "--reportformat", "json", "-o", "vg_name", "/dev/nvme1n1",
	})
	fake := &fakeRunner{out: map[string]string{}, err: map[string]error{pvs: wantErr}}
	mgr := NewManagerWithRunner(fake.run)
	pv := PhysicalVolume{DevicePath: "/dev/nvme1n1"}
	vg := VolumeGroup{Name: "vdo-clone1"}
	_, err := mgr.ResolveClonedVolumeGroup(context.Background(), pv, vg, "clone1", nil)
	if !errors.Is(err, wantErr) {
		t.Errorf("ResolveClonedVolumeGroup() error = %v, want wrapping %v", err, wantErr)
	}
}

// A group on several devices is imported by one vgimportclone naming them all,
// scoped to them all: LVM refuses a group whose other devices a command was
// scoped away from.
func TestManager_ResolveClonedVolumeGroupSet_ImportsEveryDeviceAtOnce(t *testing.T) {
	probe := func(dev string) string {
		return joinKey([]string{"pvs", "--devices", dev, "--reportformat", "json", "-o", "vg_name", dev})
	}
	lvs := joinKey([]string{"lvs", "--reportformat", "json", "-o", "lv_name", "vol-clone"})
	fake := &fakeRunner{
		out: map[string]string{
			probe("/dev/nvme0n1"): `{"report":[{"pv":[{"vg_name":"vol-source"}]}]}`,
			probe("/dev/nvme1n1"): `{"report":[{"pv":[{"vg_name":"vol-source"}]}]}`,
			lvs:                   `{"report":[{"lv":[{"lv_name":"lv-source"}]}]}`,
		},
		err: map[string]error{},
	}
	mgr := NewManagerWithRunner(fake.run)

	pvs := []PhysicalVolume{{DevicePath: "/dev/nvme0n1"}, {DevicePath: "/dev/nvme1n1"}}
	previous, err := mgr.ResolveClonedVolumeGroupSet(context.Background(), pvs, VolumeGroup{Name: "vol-clone"}, "lv-clone", nil)
	if err != nil {
		t.Fatalf("ResolveClonedVolumeGroupSet: %v", err)
	}
	if want := (VolumeGroup{Name: "vol-source"}); previous != want {
		t.Errorf("previous VG = %v, want %v", previous, want)
	}
	want := [][]string{
		{"pvscan", "--devices", "/dev/nvme0n1,/dev/nvme1n1", "--cache"},
		{"vgimportclone", "--devices", "/dev/nvme0n1,/dev/nvme1n1", "--basevgname", "vol-clone", "/dev/nvme0n1", "/dev/nvme1n1"},
		{"lvrename", "vol-clone", "lv-source", "lv-clone"},
	}
	if !reflect.DeepEqual(fake.mutating(), want) {
		t.Errorf("recorded calls =\n%v\nwant\n%v", fake.mutating(), want)
	}
}

// Devices that disagree about their group are not one clone, whichever way
// they disagree, and nothing is imported or renamed.
func TestManager_ResolveClonedVolumeGroupSet_RefusesASplitSet(t *testing.T) {
	probe := func(dev string) string {
		return joinKey([]string{"pvs", "--devices", dev, "--reportformat", "json", "-o", "vg_name", dev})
	}
	for name, second := range map[string]string{
		"one already re-stamped": `{"report":[{"pv":[{"vg_name":"vol-clone"}]}]}`,
		"two different sources":  `{"report":[{"pv":[{"vg_name":"vol-other"}]}]}`,
		"one blank":              `{"report":[{"pv":[]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeRunner{
				out: map[string]string{
					probe("/dev/nvme0n1"): `{"report":[{"pv":[{"vg_name":"vol-source"}]}]}`,
					probe("/dev/nvme1n1"): second,
				},
				err: map[string]error{},
			}
			mgr := NewManagerWithRunner(fake.run)
			pvs := []PhysicalVolume{{DevicePath: "/dev/nvme0n1"}, {DevicePath: "/dev/nvme1n1"}}
			_, err := mgr.ResolveClonedVolumeGroupSet(context.Background(), pvs, VolumeGroup{Name: "vol-clone"}, "lv-clone", nil)
			if !errors.Is(err, ErrSplitClone) {
				t.Fatalf("error = %v, want ErrSplitClone", err)
			}
			for _, call := range fake.mutating() {
				if call[0] == "vgimportclone" || call[0] == "lvrename" {
					t.Errorf("a split set was changed: %v", call)
				}
			}
		})
	}
}
