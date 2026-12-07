// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which name a draft gives a logical block device.
//
// A draft is written once and read back on every configure the deployment ever
// performs, the first of them possibly after a reboot. The kernel name it used
// to carry is a position in one boot's enumeration order: on the lab worker
// this was developed against, the disk the kernel calls sdb is the one the
// hypervisor calls drive-scsi0, and sda is drive-scsi2. Nothing about the first
// spelling predicts the second, and a document naming a disk in the first would
// select a different disk after the order changed, silently, because both names
// exist and both resolve.

package discovery

import (
	"strings"
	"testing"

	"k8s.io/utils/ptr"

	"github.com/simplyblock/atlas/blockdev"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

// namedDisk is a free block device with both spellings the probe reports.
func namedDisk(name, stable string) nodeprobe.Device {
	return nodeprobe.Device{
		Name:       name,
		Path:       "/dev/" + name,
		StablePath: stable,
		SizeBytes:  1600321314816,
		Kind:       string(blockdev.KindDisk),
		Transport:  string(blockdev.TransportSCSI),
		NUMANode:   0,
		Available:  true,
		Content:    "Blank",
	}
}

func TestABlockDraftNamesADiskByItsPersistentName(t *testing.T) {
	const stable = "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi2"

	got := ClassBlock.Address(namedDisk("sda", stable))
	if got != stable {
		t.Errorf("the draft names the disk %q, want %q", got, stable)
	}
}

// A device udev published no link for has no name a draft can record. Its
// kernel path is a position in this boot's enumeration order, and sbcli refuses
// one in --blk-names for that reason, so drafting it would only move the
// failure from the review to the node's configure.
func TestADiskWithNoPersistentNameHasNoAddress(t *testing.T) {
	if got := ClassBlock.Address(namedDisk("sda", "")); got != "" {
		t.Errorf("the draft names the disk %q, want no name at all", got)
	}
}

// Such a disk is refused, and the refusal is one the administrator reads: it
// names what is missing and how to give the disk a name. An allow list naming it
// by its kernel path still selects it, so the refusal is what stops it rather
// than a list that silently matched nothing.
func TestADiskWithNoPersistentNameIsRefusedAndSaysWhy(t *testing.T) {
	const stable = "/dev/disk/by-id/virtio-data01"
	unnamed := namedDisk("vdb", "")
	unnamed.Transport = string(blockdev.TransportVirtio)
	named := namedDisk("vdc", stable)
	named.Transport = string(blockdev.TransportVirtio)

	run := &simplyblockv1alpha2.DiscoverSpec{
		EnableLogicalBlockDevices: ptr.To(true),
		DeviceFilter: &simplyblockv1alpha2.DeviceFilter{
			BlockAllowList: []string{"/dev/vdb", "/dev/vdc"},
		},
	}
	plan := Planner{}.Plan([]nodeprobe.Report{report("worker-1", unnamed, named)}, run)

	var drafted []string
	for _, set := range plan.NodeSets {
		for _, group := range set.Groups {
			if group.Devices != nil {
				drafted = append(drafted, group.Devices.Block...)
			}
		}
	}
	if len(drafted) != 1 || drafted[0] != stable {
		t.Errorf("the draft names %v, want only %s", drafted, stable)
	}

	var reason string
	for _, refusal := range plan.Refusals {
		if refusal.Device == "vdb" {
			reason = refusal.Reason
		}
	}
	if !strings.Contains(reason, "persistent") || !strings.Contains(reason, "serial") {
		t.Errorf("vdb was refused for %q, want a reason naming the missing persistent name "+
			"and the serial that would give it one", reason)
	}
}

// The NVMe class is unaffected. Its devices are named by the slot the
// controller sits in, which SPDK binds by address and which no udev link
// substitutes for.
func TestAnNVMeDraftStillNamesADiskByItsSlot(t *testing.T) {
	device := disk("nvme0n1", "0000:5e:00.0", 0, 3200631791616)
	device.StablePath = "/dev/disk/by-id/nvme-eui.34333930547014240025384300000001"

	if got := ClassNVMe.Address(device); got != "0000:5e:00.0" {
		t.Errorf("the draft names the disk %q, want its slot 0000:5e:00.0", got)
	}
}

// Two workers whose disks carry the same persistent names are one group, and
// two whose disks differ are two.
//
// The grouping key is the device list, so this is what the change costs and
// what it buys. A fleet of cloned virtual machines names its disks identically
// — drive-scsi0 is drive-scsi0 on every one of them — and groups as it did
// before. A fleet of real machines names each disk by something only that disk
// carries, so each worker describes its own group, which is the honest document:
// one device list shared between workers was only ever correct because kernel
// names repeat.
func TestWorkersGroupOnThePersistentNamesTheyShare(t *testing.T) {
	cloned := []Worker{
		{Name: "worker-1", Class: ClassBlock, Devices: []nodeprobe.Device{
			namedDisk("sda", "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi2"),
			namedDisk("sdc", "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1"),
		}},
		{Name: "worker-2", Class: ClassBlock, Devices: []nodeprobe.Device{
			namedDisk("sdb", "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi2"),
			namedDisk("sdd", "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1"),
		}},
	}
	if groups := (GroupByHardware{}).Group(cloned); len(groups) != 1 {
		t.Errorf("two clones made %d groups, want 1: they hand over the same "+
			"drive ids however the kernel numbered them this boot", len(groups))
	}

	distinct := []Worker{
		{Name: "worker-1", Class: ClassBlock, Devices: []nodeprobe.Device{
			namedDisk("sda", "/dev/disk/by-id/wwn-0x5000c500a1b2c3d4"),
		}},
		{Name: "worker-2", Class: ClassBlock, Devices: []nodeprobe.Device{
			namedDisk("sda", "/dev/disk/by-id/wwn-0x5000c500e5f6a7b8"),
		}},
	}
	if groups := (GroupByHardware{}).Group(distinct); len(groups) != 2 {
		t.Errorf("two machines with different disks made %d groups, want 2", len(groups))
	}
}

// A disk recorded by its slot is drafted, and the draft says what that costs:
// a by-path link names whichever disk sits in the slot, so a disk replaced
// there is taken as this one. The finding names the worker and its disks once,
// and a worker whose disks have names of their own raises none.
func TestADiskRecordedByItsSlotRaisesAFinding(t *testing.T) {
	const slot = "/dev/disk/by-path/pci-0000:00:08.0"
	bySlot := namedDisk("vdb", slot)
	bySlot.Transport = string(blockdev.TransportVirtio)
	byID := namedDisk("vdc", "/dev/disk/by-id/virtio-data01")
	byID.Transport = string(blockdev.TransportVirtio)

	run := &simplyblockv1alpha2.DiscoverSpec{EnableLogicalBlockDevices: ptr.To(true)}
	plan := Planner{}.Plan([]nodeprobe.Report{
		report("worker-1", bySlot, byID),
		report("worker-2", namedDisk("vdc", "/dev/disk/by-id/virtio-data02")),
	}, run)

	var found []Finding
	for _, finding := range plan.Findings {
		if finding.Reason == DeviceNamedBySlot {
			found = append(found, finding)
		}
	}
	if len(found) != 1 {
		t.Fatalf("raised %d %s findings, want 1 for worker-1: %+v", len(found), DeviceNamedBySlot, plan.Findings)
	}
	for _, want := range []string{"worker-1", "vdb", slot, "serial"} {
		if !strings.Contains(found[0].Message, want) {
			t.Errorf("the finding %q does not mention %q", found[0].Message, want)
		}
	}
	if strings.Contains(found[0].Message, "vdc") {
		t.Errorf("the finding %q names vdc, which has a by-id link", found[0].Message)
	}
}
