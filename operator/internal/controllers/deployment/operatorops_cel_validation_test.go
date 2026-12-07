// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Validation of where an OperatorOps Discover run states the device class it
// scans, run against a real apiserver.
//
// It lives beside cel_validation_test.go because envtest is the only place in
// the tree that starts an apiserver, and both the class rules and the pruning
// of a field the schema does not carry are enforced by the apiserver rather
// than by a webhook.
//
// The runs are unstructured on purpose. What is under test is the shape a
// document is written in, spec.discover.enableLogicalBlockDevices against
// spec.discover.deviceFilter.enableLogicalBlockDevices, and a typed object
// can only express the shape the Go types happen to have.

package deployment

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aDiscoverRun is an OperatorOps Discover run carrying the given discover
// block, in the shape a manifest would state it.
func aDiscoverRun(discover map[string]any) *unstructured.Unstructured {
	run := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"generateName": "discover-", "namespace": "default"},
		"spec": map[string]any{
			"action":   string(simplyblockv1alpha2.OperatorOpsActionDiscover),
			"discover": discover,
		},
	}}
	run.SetGroupVersionKind(simplyblockv1alpha2.GroupVersion.WithKind("OperatorOps"))
	return run
}

// The class is a statement about the run, so it sits on spec.discover beside
// the run's other statements, and the block lists that need it are accepted
// with it there.
func TestABlockRunStatesItsClassOnTheDiscoverBlock(t *testing.T) {
	apiClient := apiServer(t)

	run := aDiscoverRun(map[string]any{
		"enableLogicalBlockDevices": true,
		"deviceFilter":              map[string]any{"blockAllowList": []any{"/dev/sdb"}},
	})
	if err := apiClient.Create(context.Background(), run, client.FieldValidation("Strict")); err != nil {
		t.Fatalf("a block run with an allow list was refused: %v", err)
	}
}

// A block filter may name a device by its by-path link, which carries the
// colons of the PCI address. A virtio disk without a serial has no other
// /dev/disk name, so refusing the colon left a VM nothing to write but the
// kernel name.
func TestABlockFilterAcceptsASlotLink(t *testing.T) {
	apiClient := apiServer(t)

	run := aDiscoverRun(map[string]any{
		"enableLogicalBlockDevices": true,
		"deviceFilter": map[string]any{
			"blockAllowList": []any{"/dev/disk/by-path/virtio-pci-0000:08:00.0"},
			"blockDenyList":  []any{"/dev/disk/by-path/pci-0000:00:1f.2-ata-1.0"},
		},
	})
	if err := apiClient.Create(context.Background(), run, client.FieldValidation("Strict")); err != nil {
		t.Fatalf("a block run naming devices by their slot link was refused: %v", err)
	}
}

// The filter narrows devices and does not choose their class, so the class
// stated inside it is a field the schema does not carry.
func TestTheDeviceFilterNoLongerCarriesTheClass(t *testing.T) {
	apiClient := apiServer(t)

	run := aDiscoverRun(map[string]any{
		"deviceFilter": map[string]any{"enableLogicalBlockDevices": true},
	})
	err := apiClient.Create(context.Background(), run, client.FieldValidation("Strict"))
	if err == nil {
		t.Fatal("a run stating its class inside deviceFilter was stored")
	}
	if !strings.Contains(err.Error(), "enableLogicalBlockDevices") {
		t.Errorf("refused for the wrong reason: %v", err)
	}
}

// The unit a logical block device run hands over, whole disks or partitions, is
// a statement about that class alone. An NVMe run takes every device whole, so
// one naming a unit is refused, and the refusal says what to set.
func TestTheBlockDeviceUnitNeedsTheBlockClass(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	for _, unit := range []string{"Disks", "Partitions"} {
		block := aDiscoverRun(map[string]any{"enableLogicalBlockDevices": true, "blockDeviceUnit": unit})
		if err := apiClient.Create(ctx, block, client.FieldValidation("Strict")); err != nil {
			t.Errorf("a block run of %s was refused: %v", unit, err)
		}
	}
	// The waiver beside the unit is accepted in both modes: it applies to a run
	// of whole disks and is ignored by a run of partitions.
	both := aDiscoverRun(map[string]any{
		"enableLogicalBlockDevices": true, "blockDeviceUnit": "Partitions", "enablePartitionedDevices": true,
	})
	if err := apiClient.Create(ctx, both, client.FieldValidation("Strict")); err != nil {
		t.Errorf("a block run of partitions that also sets the waiver was refused: %v", err)
	}

	for name, discover := range map[string]map[string]any{
		"with the class unset": {"blockDeviceUnit": "Partitions"},
		"with the class false": {"enableLogicalBlockDevices": false, "blockDeviceUnit": "Disks"},
	} {
		err := apiClient.Create(ctx, aDiscoverRun(discover), client.FieldValidation("Strict"))
		if err == nil {
			t.Errorf("an NVMe run %s naming a blockDeviceUnit was stored", name)
			continue
		}
		if !strings.Contains(err.Error(), "blockDeviceUnit") || !strings.Contains(err.Error(), "requires enableLogicalBlockDevices") {
			t.Errorf("an NVMe run %s was refused for the wrong reason: %v", name, err)
		}
	}

	unknown := aDiscoverRun(map[string]any{"enableLogicalBlockDevices": true, "blockDeviceUnit": "Volumes"})
	if err := apiClient.Create(ctx, unknown, client.FieldValidation("Strict")); err == nil {
		t.Error("a run naming a unit that is neither Disks nor Partitions was stored")
	}
}

// The partition waiver is a statement about the run as well: it waives one of
// the availability conditions for whichever class is scanned, and it widens
// what is reported where every member of the filter narrows it.
func TestTheRunStatesItsPartitionWaiverOnTheDiscoverBlock(t *testing.T) {
	apiClient := apiServer(t)

	run := aDiscoverRun(map[string]any{"enablePartitionedDevices": true})
	if err := apiClient.Create(context.Background(), run, client.FieldValidation("Strict")); err != nil {
		t.Fatalf("a run stating the waiver on spec.discover was refused: %v", err)
	}

	inside := aDiscoverRun(map[string]any{
		"deviceFilter": map[string]any{"enablePartitionedDevices": true},
	})
	err := apiClient.Create(context.Background(), inside, client.FieldValidation("Strict"))
	if err == nil {
		t.Fatal("a run stating the waiver inside deviceFilter was stored")
	}
	if !strings.Contains(err.Error(), "enablePartitionedDevices") {
		t.Errorf("refused for the wrong reason: %v", err)
	}
}

// The block lists still need the block class, and the PCI filters still refuse
// it, with the class read from spec.discover.
func TestTheFiltersOfTheClassNotScannedAreRefused(t *testing.T) {
	apiClient := apiServer(t)

	for _, testCase := range []struct {
		name     string
		discover map[string]any
		want     string
	}{
		{
			name:     "block lists on an NVMe run",
			discover: map[string]any{"deviceFilter": map[string]any{"blockAllowList": []any{"/dev/sdb"}}},
			want:     "require enableLogicalBlockDevices",
		},
		{
			name: "PCI filters on a block run",
			discover: map[string]any{
				"enableLogicalBlockDevices": true,
				"deviceFilter":              map[string]any{"pcieModel": "PM1733"},
			},
			want: "cannot be combined with enableLogicalBlockDevices",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := apiClient.Create(context.Background(), aDiscoverRun(testCase.discover))
			if err == nil {
				t.Fatal("the run was stored")
			}
			if !strings.Contains(err.Error(), testCase.want) {
				t.Errorf("refused for the wrong reason: %v", err)
			}
		})
	}
}

// A run may name the NetworkAttachmentDefinitions its storage nodes are to be
// attached through, the management one alone or both.
func TestARunNamesItsNetworkAttachments(t *testing.T) {
	apiClient := apiServer(t)

	for _, attachment := range []map[string]any{
		{"management": "storage-mgmt"},
		{"management": "storage-mgmt", "data": "storage-data"},
	} {
		run := aDiscoverRun(map[string]any{"networkAttachment": attachment})
		if err := apiClient.Create(context.Background(), run, client.FieldValidation("Strict")); err != nil {
			t.Errorf("a run naming %v was refused: %v", attachment, err)
		}
	}
}

// Data traffic flows through the management attachment when no data one is
// named, so a data attachment alone describes nothing that can be deployed.
func TestARunNamingOnlyADataAttachmentIsRefused(t *testing.T) {
	apiClient := apiServer(t)

	run := aDiscoverRun(map[string]any{"networkAttachment": map[string]any{"data": "storage-data"}})
	err := apiClient.Create(context.Background(), run, client.FieldValidation("Strict"))
	if err == nil {
		t.Fatal("a run naming only a data attachment was stored")
	}
	if !strings.Contains(err.Error(), "management") {
		t.Errorf("refused for the wrong reason: %v", err)
	}
}
