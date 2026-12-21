// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A LogicalBlock cluster's per-node configuration.
//
// Regression: 2026-09-24-block-paths-written-to-the-nvme-variable — a cluster
// built out of logical block devices rendered its entries as if it were an NVMe
// one. The device paths went to NVME_DEVICES, which the init container passes
// as --nvme-devices and the backend resolves against `nvme list` namespace
// names, and LBLK was never written at all, so the class the whole deployment
// was for never reached node_configure.py.
//
// The init container is what made it visible: unlike the NVMe case above, whose
// return value is discarded, this one is a `set -e` script that exits 1, so the
// storage-node pods sat in Init:CrashLoopBackOff and every node of the cluster
// stayed Provisioning until the deployment timed out.

package node

import (
	"strings"
	"testing"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// stated is the word the init container tests LBLK against. It is spelled once
// because the script spells it once: `[ "${LBLK}" = "true" ]` matches that and
// nothing else, so a case asserting some other truthy spelling would pass here
// and mean nothing on a node.
const stated = "true"

// renderedWithJournal is renderedFor with a journal share stated, which is the
// one setting the two classes read through different variables.
func renderedWithJournal(
	t *testing.T, class simplyblockv1alpha2.StorageClusterDeviceClass, percent int32,
) map[string]string {
	t.Helper()
	cluster := &simplyblockv1alpha2.StorageCluster{
		Spec: simplyblockv1alpha2.StorageClusterSpec{DeviceClass: class},
	}
	node := &simplyblockv1alpha2.StorageNode{
		Spec: simplyblockv1alpha2.StorageNodeSpec{
			Config: simplyblockv1alpha2.StorageNodeConfig{
				DeviceNames: &[]string{"/dev/sda"},
				JournalManager: &simplyblockv1alpha2.JournalManagerSpec{
					PercentPerDevice: ptr.To(percent),
				},
			},
		},
	}
	out := map[string]string{}
	for _, line := range strings.Split(renderNodeConfig(cluster, node), "\n") {
		if key, value, found := strings.Cut(line, "="); found {
			out[key] = strings.Trim(value, "'")
		}
	}
	return out
}

// A block cluster's devices go to BLK_NAMES, which is the channel --blk-names
// reads, and not to the one that resolves namespace names.
func TestBlockPathsReachTheBlockNameList(t *testing.T) {
	got := renderedFor(t, simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock,
		"/dev/sda", "/dev/sdb")

	// Whole: TestADevicesPersistentNameReachesTheBackendWhole is why.
	if names := got["BLK_NAMES"]; names != "/dev/sda,/dev/sdb" {
		t.Errorf("BLK_NAMES = %q, and --blk-names is the channel the block class "+
			"leaves through", names)
	}
	if devices := got["NVME_DEVICES"]; devices != "" {
		t.Errorf("NVME_DEVICES = %q, which the backend matches against `nvme list` "+
			"namespace names, so a block path there selects nothing", devices)
	}
}

// LBLK is the switch the init container tests to pass --lblk, and without it
// the backend is asked for NVMe devices whatever the paths say.
func TestABlockClusterSaysSo(t *testing.T) {
	got := renderedFor(t, simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock,
		"/dev/sda")

	if lblk := got["LBLK"]; lblk != stated {
		t.Errorf("LBLK = %q, and the init container passes --lblk on that word alone", lblk)
	}
}

// An NVMe cluster is unchanged: it says nothing about the block class, so the
// init container's block branches stay unvisited.
func TestAnNVMeClusterDoesNotSayItIsBlock(t *testing.T) {
	got := renderedFor(t, simplyblockv1alpha2.StorageClusterDeviceClassNVMe,
		"0000:01:00.0", "nvme0n1")

	if lblk := got["LBLK"]; lblk == stated {
		t.Error("LBLK is true on an NVMe cluster, which would ask the backend for the wrong class")
	}
	if names := got["BLK_NAMES"]; names != "" {
		t.Errorf("BLK_NAMES = %q on an NVMe cluster", names)
	}
	if devices := got["NVME_DEVICES"]; devices != "nvme0n1" {
		t.Errorf("NVME_DEVICES = %q, and a bare name is still a namespace name", devices)
	}
}

// A cluster that states no class is NVMe, which is what the field defaults to
// and what describes every cluster written before it existed.
func TestAnUnstatedClassIsNotBlock(t *testing.T) {
	got := renderedFor(t, "", "nvme0n1")

	if lblk := got["LBLK"]; lblk == stated {
		t.Error("an unstated device class rendered as the block one")
	}
}

// The journal share of a block cluster goes to LBLK_JM_PERCENT, which is the
// variable the init container reads. JM_PERCENT is what an NVMe cluster writes
// and what the block branch of the script never looks at.
func TestTheJournalShareOfABlockClusterIsReadable(t *testing.T) {
	got := renderedWithJournal(t, simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock, 7)

	if percent := got["LBLK_JM_PERCENT"]; percent != "7" {
		t.Errorf("LBLK_JM_PERCENT = %q, and --jm-percent is passed from that variable", percent)
	}
}

// An NVMe cluster keeps writing JM_PERCENT and says nothing under the block
// name, so the two classes cannot read each other's share.
func TestTheJournalShareOfAnNVMeClusterIsUnchanged(t *testing.T) {
	got := renderedWithJournal(t, simplyblockv1alpha2.StorageClusterDeviceClassNVMe, 7)

	if percent := got["JM_PERCENT"]; percent != "7" {
		t.Errorf("JM_PERCENT = %q", percent)
	}
	if percent := got["LBLK_JM_PERCENT"]; percent != "" {
		t.Errorf("LBLK_JM_PERCENT = %q on an NVMe cluster", percent)
	}
}

// The wipe reaches the init container, which is the only place it can: it is
// performed on the worker by node_configure.py before the node is added, unlike
// the NVMe reformat that rides on the node-add call itself.
func TestABlockClusterAsksForTheWipeWhenItWasApproved(t *testing.T) {
	got := renderedWithBlockFormat(t,
		simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock, true)

	if force := got["LBLK_FORCE_FORMAT"]; force != stated {
		t.Errorf("LBLK_FORCE_FORMAT = %q, and --force-format is passed on that word", force)
	}
}

// Destructive, so silence is no. A cluster that was not asked wipes nothing.
func TestABlockClusterThatWasNotAskedWipesNothing(t *testing.T) {
	got := renderedWithBlockFormat(t,
		simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock, false)

	if force, there := got["LBLK_FORCE_FORMAT"]; there && force == stated {
		t.Error("a cluster nobody asked to format wiped its disks")
	}
}

// An NVMe cluster never states it, whatever its own format setting says: its
// reformat is the control plane's and travels on the node-add call.
func TestAnNVMeClusterNeverAsksForTheWipe(t *testing.T) {
	got := renderedWithBlockFormat(t, simplyblockv1alpha2.StorageClusterDeviceClassNVMe, true)

	if force, there := got["LBLK_FORCE_FORMAT"]; there && force == stated {
		t.Error("an NVMe cluster asked for a block device's signatures to be wiped")
	}
}

// renderedWithBlockFormat is renderedFor with the cluster's block-format
// decision stated on its storage-node workload.
func renderedWithBlockFormat(
	t *testing.T, class simplyblockv1alpha2.StorageClusterDeviceClass, format bool,
) map[string]string {
	t.Helper()
	cluster := &simplyblockv1alpha2.StorageCluster{
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			DeviceClass: class,
			StorageNodes: &simplyblockv1alpha2.StorageNodesSpec{
				EnableBlockFormat: ptr.To(format),
			},
		},
	}
	node := &simplyblockv1alpha2.StorageNode{
		Spec: simplyblockv1alpha2.StorageNodeSpec{
			Config: simplyblockv1alpha2.StorageNodeConfig{DeviceNames: &[]string{"/dev/sda"}},
		},
	}
	out := map[string]string{}
	for _, line := range strings.Split(renderNodeConfig(cluster, node), "\n") {
		if key, value, found := strings.Cut(line, "="); found {
			out[key] = strings.Trim(value, "'")
		}
	}
	return out
}

// A device reaches the backend spelled the way the document spells it.
//
// Nothing here shortens a name any more. The document names a block device by
// the persistent name udev published for it, and the point of that name is that
// it identifies one physical device rather than a position in a boot's
// enumeration order: /dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi2 is
// one disk, and sda is whichever disk the kernel found first this boot. Taking
// the last path element would hand the backend "scsi-0QEMU_..." as though it
// were a kernel name, which selects nothing, and taking the device it currently
// resolves to would hand over the position again -- resolving it is the node's
// to do, because the link exists only where the device does.
func TestADevicesPersistentNameReachesTheBackendWhole(t *testing.T) {
	const (
		sda = "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi2"
		sdc = "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1"
	)
	got := renderedFor(t, simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock, sda, sdc)

	if names := got["BLK_NAMES"]; names != sda+","+sdc {
		t.Errorf("BLK_NAMES = %q, want the two names whole", names)
	}
}

// A partition is named the way its disk is, which is what lets a block
// deployment claim one at all. Its persistent name is the identifier in the
// partition table, which names neither the disk nor a position on it.
func TestAPartitionsPersistentNameReachesTheBackendWhole(t *testing.T) {
	const sdb4 = "/dev/disk/by-partuuid/28427de0-1916-4c05-895f-0829cd8790ba"

	got := renderedFor(t, simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock, sdb4)

	if names := got["BLK_NAMES"]; names != sdb4 {
		t.Errorf("BLK_NAMES = %q, want %s", names, sdb4)
	}
}

// A document that names a device the older way still says what it said. The
// backend takes a kernel path, a bare kernel name, and a persistent name alike,
// so a deployment written before the persistent names existed is not rewritten
// here and not refused.
func TestAKernelPathStillReachesTheBackend(t *testing.T) {
	got := renderedFor(t, simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock,
		"/dev/sdb", "sdc")

	if names := got["BLK_NAMES"]; names != "/dev/sdb,sdc" {
		t.Errorf("BLK_NAMES = %q, want /dev/sdb,sdc", names)
	}
}
