// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A migration of a node whose disks are named by their identity has to say
// which devices the node uses on the target.
//
// A by-id or by-partuuid link names one physical device and answers only on the
// host it is attached to, so the node's own list cannot be carried onto another
// worker. A by-path link names a slot and a kernel path a position, both of
// which every host has, and those lists are carried as they always were.

package webhook

import (
	"context"
	"strings"
	"testing"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aBlockNodeListing is sn-1 on worker-2, on the logical block test cluster,
// listing devices.
func aBlockNodeListing(devices ...string) *simplyblockv1alpha2.StorageNode {
	return testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices(devices)
	})
}

// Regression: 2026-12-22-lblk-migrate-by-id-names. A Migrate of a node whose
// devices were named by-id was admitted with nothing named for the target. The
// operator cloned the source's names onto the target, where no disk answers to
// them, and the migration waited at Preparing until its deadline with the
// target's agent pod failing to configure. It is refused at admission, with
// what to name instead.
func TestAMigrationOfANodeNamingItsDisksByIdentityNamesTheTargetsDevices(t *testing.T) {
	byID := []string{"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1441", "/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1442"}
	validator := opsValidatorFor(t, blockCluster(), aBlockNodeListing(byID...))

	response := validator.Handle(context.Background(), migrationOf(t))
	if response.Allowed {
		t.Fatalf("a migration was admitted that hands worker %s the names of worker-2's disks %v",
			migrationTarget, byID)
	}
	for _, want := range append([]string{"worker-2", migrationTarget, "spec.migrate.newSsdPcie"}, byID...) {
		if !strings.Contains(response.Result.Message, want) {
			t.Errorf("the refusal does not name %s: %s", want, response.Result.Message)
		}
	}
}

// Naming the target's devices is what admits the migration, and so is naming
// the node's own disks again, which is what a migration onto a host the disks
// were moved to does.
func TestAMigrationNamingTheTargetsDevicesIsAdmitted(t *testing.T) {
	byID := []string{"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1441"}
	for name, named := range map[string][]string{
		"the target's own disks":  {"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1451"},
		"the disks moved with it": byID,
	} {
		t.Run(name, func(t *testing.T) {
			validator := opsValidatorFor(t, blockCluster(), aBlockNodeListing(byID...))

			response := validator.Handle(context.Background(), migrationOf(t, named...))
			if !response.Allowed {
				t.Errorf("a migration naming %v for the target was refused: %s", named, response.Result.Message)
			}
		})
	}
}

// A disk that stays on the worker the node leaves is not brought onto the
// target, so a node of another cluster there that lists a disk of its own under
// the same name claims nothing the migration brings. Names repeat across hosts
// wherever a VM template or a cloud names every host's disks alike. A disk the
// migration names again is brought, and it is still asked about.
func TestADiskLeftBehindIsNoClaimOnTheTarget(t *testing.T) {
	leftBehind := "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1"
	named := "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi2"
	for _, tc := range []struct {
		name    string
		named   []string
		refused bool
	}{
		{"replaced by the migration's device", []string{named}, false},
		{"named again", []string{leftBehind, named}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validator := opsValidatorFor(t, blockCluster(), aBlockNodeListing(leftBehind),
				anotherNode("sn-7", migrationTarget, leftBehind))

			response := validator.Handle(context.Background(), migrationOf(t, tc.named...))
			switch {
			case tc.refused && response.Allowed:
				t.Errorf("a migration bringing %s onto %s, where sn-7 lists it, was admitted",
					leftBehind, migrationTarget)
			case !tc.refused && !response.Allowed:
				t.Errorf("a migration that leaves %s behind was refused over sn-7's disk of that name: %s",
					leftBehind, response.Result.Message)
			}
		})
	}
}

// A migration onto the worker the node is already on moves nothing: the
// operation's controller finishes it at once, as a re-run of one that already
// ran. Its disks stay where they are, and nothing is asked about them.
func TestAMigrationOntoTheNodesOwnWorkerIsAdmitted(t *testing.T) {
	byID := []string{"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_1441"}
	validator := opsValidatorFor(t, blockCluster(), aBlockNodeListing(byID...))

	response := validator.Handle(context.Background(), migrationOnto(t, "worker-2"))
	if !response.Allowed {
		t.Errorf("a migration of sn-1 onto worker-2, where it is, was refused: %s", response.Result.Message)
	}
}

// A node naming its disks by their slots, or one that lists no device and
// takes every device of whichever worker it is on, is migrated as before.
func TestAMigrationOfANodeNamingNoDiskByIdentityIsAdmittedAsItWas(t *testing.T) {
	for name, node := range map[string]*simplyblockv1alpha2.StorageNode{
		"slots": aBlockNodeListing("/dev/disk/by-path/pci-0000:00:02.0-nvme-1",
			"/dev/disk/by-path/pci-0000:00:03.0-nvme-1"),
		"every device": testNode(nil),
	} {
		t.Run(name, func(t *testing.T) {
			validator := opsValidatorFor(t, blockCluster(), node)

			response := validator.Handle(context.Background(), migrationOf(t))
			if !response.Allowed {
				t.Errorf("the migration was refused: %s", response.Result.Message)
			}
		})
	}
}
