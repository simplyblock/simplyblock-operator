// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which devices a migration hands the target worker on a logical block cluster.
//
// A block device is named by a link under /dev/disk, and the links name two
// different things. A by-path link names a slot, which every host of the same
// build has, and a kernel path names a position in the enumeration order, which
// every host has too. A by-id or by-partuuid link names one physical device by
// something it carries, its serial or its WWN or the identifier in its
// partition table, and it answers only on the host that device is attached to.
//
// Discovery writes the second kind wherever a device has one, so a migration
// that clones the node's list onto the target hands it names that resolve to
// nothing there: the configure in the target's init container refuses a
// selection naming an absent device, the agent pod never becomes Ready, and the
// migration waits at Preparing until its deadline. Here, a device named by its
// identity is carried to the target only when the migration names it, the
// devices the migration names replace the rest, and a migration that names none
// for a node listing such devices is refused before anything is written.

package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlaskube "github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The source worker's disks, named the way discovery names them on QEMU
// workers: by the controller's serial, which no other worker carries.
var sourceDisksByID = []string{
	"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1441",
	"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1442",
}

// The target worker's own disks, named the same way.
var targetDisksByID = []string{
	"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1451",
	"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1452",
}

// The source worker's disks named by their slots, which name the disks in the
// same slots on the target.
var disksBySlot = []string{
	"/dev/disk/by-path/pci-0000:00:02.0-nvme-1",
	"/dev/disk/by-path/pci-0000:00:03.0-nvme-1",
}

// aBlockEntry is the source worker's entry as the render writes it for a node on
// a logical block cluster listing devices.
func aBlockEntry(devices ...string) string {
	return "MAX_SUBSYS_COUNT=10\n" +
		"PCI_ALLOWED=''\n" +
		"PCI_BLOCKED=''\n" +
		"LBLK=true\n" +
		"BLK_NAMES='" + strings.Join(devices, ",") + "'\n" +
		"NVME_DEVICES=''\n"
}

// onABlockCluster makes the fixture's cluster one built out of logical block
// devices and gives the node the devices it lists there.
func onABlockCluster(t *testing.T, apiClient client.Client, devices ...string) {
	t.Helper()
	ctx := context.Background()
	var cluster simplyblockv1alpha2.StorageCluster
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: opsNamespace, Name: opsCluster}, &cluster); err != nil {
		t.Fatalf("reading the cluster: %v", err)
	}
	cluster.Spec.DeviceClass = simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock
	if err := apiClient.Update(ctx, &cluster); err != nil {
		t.Fatalf("making the cluster a logical block one: %v", err)
	}
	listingDevices(t, apiClient, devices...)
}

// aBlockRelocation is the relocation onto opsTarget, naming devices for it.
func aBlockRelocation(devices ...string) *simplyblockv1alpha2.StorageNodeOps {
	ops := aRelocation()
	ops.Spec.Migrate.NewSsdPcie = devices
	return ops
}

// targetBlockNames is BLK_NAMES of the target's entry, and whether the target
// has an entry at all.
func targetBlockNames(t *testing.T, apiClient client.Client) ([]string, bool) {
	t.Helper()
	entry, cloned := entryFor(t, apiClient, opsTarget)
	if !cloned {
		return nil, false
	}
	for _, line := range strings.Split(entry, "\n") {
		if value, ok := strings.CutPrefix(line, "BLK_NAMES="); ok {
			return parseShellList(value), true
		}
	}
	return nil, true
}

// Regression: 2026-12-22-lblk-migrate-by-id-names. A Migrate of a node on a
// logical block cluster whose devices discovery had named by-id cloned those
// names onto the target, where no disk answers to them. The configure in the
// target's init container exited 1 on every start, the migration waited at
// Preparing until its deadline, and the target was left labeled into the
// storage plane with an entry naming another host's disks. A migration that
// names no device for the target is refused before anything is written.
func TestAMigrationOfANodeNamingItsDisksByIdentityNeedsTheTargetsDevices(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aPerNodeConfig(aBlockEntry(sourceDisksByID...)))
	onABlockCluster(t, apiClient, sourceDisksByID...)

	_, err := performing(t, r, aBlockRelocation(), stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) {
		t.Fatalf("err = %v, want the migration refused: the target has none of %v", err, sourceDisksByID)
	}
	for _, want := range append([]string{opsWorker, opsTarget, "spec.migrate.newSsdPcie"}, sourceDisksByID...) {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %s: %v", want, err)
		}
	}
	// An operation created before this refusal existed may have set the target
	// up on an earlier pass. The entry it wrote stays, and the label goes when
	// the operation has ended (Workload.ReleasePreparedWorkers).
	if !strings.Contains(err.Error(), "keeps the configuration entry") {
		t.Errorf("the refusal does not say what an earlier pass left on the target: %v", err)
	}
	if names, cloned := targetBlockNames(t, apiClient); cloned {
		t.Errorf("the target was given an entry naming %v before the refusal", names)
	}
	var worker corev1.Node
	if err := apiClient.Get(context.Background(), client.ObjectKey{Name: opsTarget}, &worker); err != nil {
		t.Fatalf("reading the target worker: %v", err)
	}
	if _, labeled := worker.Labels[atlaskube.LabelStorageNodeSet]; labeled {
		t.Errorf("the target was labeled into the storage plane for a migration that cannot run: %v",
			worker.Labels)
	}
}

// Regression: 2026-12-22-lblk-migrate-by-id-names. The devices a migration names
// for the target are what the target's configure is handed, and the source's
// disks named by identity are not: they are on the worker the node leaves, and
// a configure naming one of them selects nothing on the target.
func TestTheTargetIsHandedTheDevicesTheMigrationNamesForIt(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aPerNodeConfig(aBlockEntry(sourceDisksByID...)))
	onABlockCluster(t, apiClient, sourceDisksByID...)

	_, err := performing(t, r, aBlockRelocation(targetDisksByID...), stepPreparing)
	if !blockedOn(err, TargetNotPrepared) {
		t.Fatalf("preparing: %v, want the step waiting on the target's pod under %s", err, TargetNotPrepared)
	}

	names, cloned := targetBlockNames(t, apiClient)
	if !cloned {
		t.Fatal("the target has no entry, so its init container would find none")
	}
	if !slices.Equal(names, targetDisksByID) {
		t.Errorf("the target's configure is handed %v, want the target's own %v", names, targetDisksByID)
	}
}

// Regression: 2026-12-22-lblk-migrate-by-id-names. After the promote, the node
// lists the devices it runs on, the target's. A list still naming the source's
// disks by identity is rendered into the target's entry on the next pass, and
// the node's pod there stops configuring on its next start.
func TestARelocatedNodeListsTheTargetsDevicesAndNotTheSourcesDisks(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true))
	onABlockCluster(t, apiClient, sourceDisksByID...)

	done, err := performing(t, r, aBlockRelocation(targetDisksByID...), stepPromoting)
	if err != nil || !done {
		t.Fatalf("promoting: done %v, %v", done, err)
	}

	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, targetDisksByID) {
		t.Errorf("the relocated node lists %v, want the target's %v", got, targetDisksByID)
	}
}

// A disk that moved with the node is named by the migration with the name it
// had, and it is carried over under that name. That is also how a migration
// keeps one disk of the node and replaces another.
func TestADiskTheMigrationNamesAgainIsCarriedOver(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aPerNodeConfig(aBlockEntry(sourceDisksByID...)))
	onABlockCluster(t, apiClient, sourceDisksByID...)
	named := []string{sourceDisksByID[1], targetDisksByID[0]}

	if _, err := performing(t, r, aBlockRelocation(named...), stepPreparing); !blockedOn(err, TargetNotPrepared) {
		t.Fatalf("preparing: %v, want the step waiting on the target's pod", err)
	}

	want := []string{sourceDisksByID[1], targetDisksByID[0]}
	if names, _ := targetBlockNames(t, apiClient); !slices.Equal(names, want) {
		t.Errorf("the target's configure is handed %v, want %v", names, want)
	}
}

// A node naming its disks by their slots is relocated as before: the names are
// valid on every host of the same build, so the clone carries them whole, and a
// migration naming nothing for the target is admitted.
func TestANodeNamingItsDisksBySlotIsRelocatedAsItWas(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aPerNodeConfig(aBlockEntry(disksBySlot...)))
	onABlockCluster(t, apiClient, disksBySlot...)

	if _, err := performing(t, r, aBlockRelocation(), stepPreparing); !blockedOn(err, TargetNotPrepared) {
		t.Fatalf("preparing: %v, want the step waiting on the target's pod", err)
	}
	entry, cloned := entryFor(t, apiClient, opsTarget)
	if !cloned || entry != aBlockEntry(disksBySlot...) {
		t.Errorf("the target's entry is %q, want the source's byte for byte", entry)
	}

	done, err := performing(t, r, aBlockRelocation(), stepPromoting)
	if err != nil || !done {
		t.Fatalf("promoting: done %v, %v", done, err)
	}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, disksBySlot) {
		t.Errorf("the relocated node lists %v, want its slots %v", got, disksBySlot)
	}
}

// A device the migration adds joins a list of slots, as it did: nothing on the
// list names another host's disk.
func TestADeviceAMigrationAddsJoinsAListOfSlots(t *testing.T) {
	added := "/dev/disk/by-path/pci-0000:00:04.0-nvme-1"
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aPerNodeConfig(aBlockEntry(disksBySlot...)))
	onABlockCluster(t, apiClient, disksBySlot...)

	if _, err := performing(t, r, aBlockRelocation(added), stepPreparing); !blockedOn(err, TargetNotPrepared) {
		t.Fatalf("preparing: %v, want the step waiting on the target's pod", err)
	}

	want := append(slices.Clone(disksBySlot), added)
	if names, _ := targetBlockNames(t, apiClient); !slices.Equal(names, want) {
		t.Errorf("the target's configure is handed %v, want %v", names, want)
	}
}

// A disk that stays on the worker the node leaves is not brought onto the
// target, so a node of another cluster there listing a disk of its own under the
// same name claims nothing the migration brings, and Preparing goes on. Names
// repeat across hosts wherever a VM template or a cloud names every host's disks
// alike. A disk the migration names again is brought and still asked about.
func TestPreparingDoesNotAskAboutADiskLeftBehind(t *testing.T) {
	for _, tc := range []struct {
		name    string
		named   []string
		refused bool
	}{
		{"replaced by the migration's device", targetDisksByID[:1], false},
		{"named again", []string{sourceDisksByID[0], targetDisksByID[0]}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := aNodeOf("another-clusters-node", "another-cluster", opsTarget, sourceDisksByID[0])
			r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), other,
				aPerNodeConfig(aBlockEntry(sourceDisksByID[0])))
			onABlockCluster(t, apiClient, sourceDisksByID[0])

			_, err := performing(t, r, aBlockRelocation(tc.named...), stepPreparing)
			switch {
			case tc.refused && !isTerminal(err):
				t.Errorf("preparing: %v, want the migration refused: it brings %s, which %s lists",
					err, sourceDisksByID[0], other.Name)
			case !tc.refused && !blockedOn(err, TargetNotPrepared):
				t.Errorf("preparing: %v, want the step waiting on the target's pod: %s stays behind",
					err, sourceDisksByID[0])
			}
		})
	}
}

// Whether a migration is refused for the disks it would leave behind, and only
// on the cluster and for the migration where that can happen.
func TestRelocationRefusal(t *testing.T) {
	blockCluster := &simplyblockv1alpha2.StorageCluster{Spec: simplyblockv1alpha2.StorageClusterSpec{
		DeviceClass: simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock,
	}}
	arrayCluster := blockCluster.DeepCopy()
	arrayCluster.Spec.MultiAttach = &simplyblockv1alpha2.MultiAttachSpec{
		Array: &simplyblockv1alpha2.StorageArraySpec{},
	}
	nvmeCluster := &simplyblockv1alpha2.StorageCluster{}
	listing := func(devices ...string) *simplyblockv1alpha2.StorageNode {
		node := &simplyblockv1alpha2.StorageNode{
			Spec: simplyblockv1alpha2.StorageNodeSpec{ClusterRef: opsCluster, WorkerNode: opsWorker},
		}
		node.Name = opsNodeName
		node.Spec.Config.SetDevices(devices)
		return node
	}

	for _, tc := range []struct {
		name    string
		node    *simplyblockv1alpha2.StorageNode
		cluster *simplyblockv1alpha2.StorageCluster
		target  string
		named   []string
		refused bool
	}{
		{"disks named by identity and no device named", listing(sourceDisksByID...), blockCluster, opsTarget, nil, true},
		{"only an address named, which no block list takes", listing(sourceDisksByID...), blockCluster, opsTarget,
			[]string{"0000:04:00.0"}, true},
		{"a device named for the target", listing(sourceDisksByID...), blockCluster, opsTarget,
			targetDisksByID[:1], false},
		{"disks named by slot", listing(disksBySlot...), blockCluster, opsTarget, nil, false},
		{"every device", listing(), blockCluster, opsTarget, nil, false},
		{"onto the worker the node is on", listing(sourceDisksByID...), blockCluster, opsWorker, nil, false},
		{"journals on the array's LUNs", listing(sourceDisksByID...), arrayCluster, opsTarget, nil, false},
		{"an NVMe cluster", listing(sourceDisksByID...), nvmeCluster, opsTarget, nil, false},
		{"a cluster that is gone", listing(sourceDisksByID...), nil, opsTarget, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal := RelocationRefusal(tc.node, tc.cluster, tc.target, tc.named)
			if refused := refusal != ""; refused != tc.refused {
				t.Errorf("refused = %v (%q), want %v", refused, refusal, tc.refused)
			}
		})
	}
}

// Which entries of a list stay with the worker the node leaves, for every
// spelling a list carries.
func TestRelocatedDevices(t *testing.T) {
	for _, tc := range []struct {
		name       string
		listed     []string
		named      []string
		want       []string
		leftBehind []string
	}{
		{
			name:   "slots and kernel names are carried",
			listed: []string{disksBySlot[0], "/dev/sdb", "nvme0n1"},
			named:  []string{disksBySlot[1]},
			want:   []string{disksBySlot[0], "/dev/sdb", "nvme0n1", disksBySlot[1]},
		},
		{
			name:   "addresses are carried",
			listed: []string{"0000:02:00.0"},
			named:  []string{"0000:04:00.0"},
			want:   []string{"0000:02:00.0", "0000:04:00.0"},
		},
		{
			name:       "identities are replaced by what the migration names",
			listed:     []string{disksBySlot[0], sourceDisksByID[0], "/dev/disk/by-partuuid/6f7c8d91-2a3b"},
			named:      []string{targetDisksByID[0]},
			want:       []string{disksBySlot[0], targetDisksByID[0]},
			leftBehind: []string{sourceDisksByID[0], "/dev/disk/by-partuuid/6f7c8d91-2a3b"},
		},
		{
			name:       "nothing named leaves the list as it is and says what stays behind",
			listed:     sourceDisksByID,
			want:       sourceDisksByID,
			leftBehind: sourceDisksByID,
		},
		{
			name:   "an identity the migration names again is carried",
			listed: sourceDisksByID,
			named:  sourceDisksByID,
			want:   sourceDisksByID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, left := RelocatedDevices(tc.listed, tc.named)
			if !slices.Equal(got, tc.want) {
				t.Errorf("the target lists %v, want %v", got, tc.want)
			}
			if !slices.Equal(left, tc.leftBehind) {
				t.Errorf("left behind %v, want %v", left, tc.leftBehind)
			}
		})
	}
}
