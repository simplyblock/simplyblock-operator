// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The deprecated spec.config.pcieAllowList is folded into spec.config.deviceNames
// by the StorageNode controller, so a node carries its device selection in the
// field that outlives the deprecation. A node migrated on a v26.4.0 beta has its
// target's drives in the allow list only, and would lose them with the field.

package node

import (
	"context"
	"slices"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// withAllowList stores the node with the given allow list and device names, on
// a cluster of the given class.
func withAllowList(
	t *testing.T, apiClient client.Client, class simplyblockv1alpha2.StorageClusterDeviceClass, allow, devices []string,
) {
	t.Helper()
	ctx := context.Background()
	cluster := &simplyblockv1alpha2.StorageCluster{}
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: opsNamespace, Name: opsCluster}, cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Spec.DeviceClass = class
	if err := apiClient.Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	node := nodeRead(t, apiClient)
	node.Spec.Config.PcieAllowList = allow //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	node.Spec.Config.DeviceNames = listedDevices(devices)
	if err := apiClient.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
}

func TestTheAllowListIsFoldedIntoTheDeviceNames(t *testing.T) {
	r, apiClient := aSteadyNode(t, aControlPlane())
	withAllowList(t, apiClient, simplyblockv1alpha2.StorageClusterDeviceClassNVMe,
		[]string{"0000:02:00.0", "0000:01:00.0"}, []string{"0000:01:00.0", "0000:03:00.0"})

	settle(t, r)

	config := nodeRead(t, apiClient).Spec.Config
	if len(config.PcieAllowList) != 0 { //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
		t.Errorf("pcieAllowList = %v, want it folded away", config.PcieAllowList) //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	}
	// The allow list leads, so PCI_ALLOWED renders the same text before and
	// after the fold.
	want := []string{"0000:02:00.0", "0000:01:00.0", "0000:03:00.0"}
	if !slices.Equal(config.Devices(), want) {
		t.Errorf("deviceNames = %v, want %v", config.Devices(), want)
	}
}

// A logical-block cluster names devices by path, so PCI addresses folded into
// its device names would mix the two classes the webhook keeps apart. The
// webhook refuses the allow list there, and one stored anyway is left alone.
func TestTheAllowListIsNotFoldedOnALogicalBlockCluster(t *testing.T) {
	r, apiClient := aSteadyNode(t, aControlPlane())
	withAllowList(t, apiClient, simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock,
		[]string{"0000:02:00.0"}, []string{"/dev/sdb"})

	settle(t, r)

	config := nodeRead(t, apiClient).Spec.Config
	if !slices.Equal(config.Devices(), []string{"/dev/sdb"}) || len(config.PcieAllowList) != 1 { //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
		t.Errorf("config = %+v, want it untouched", config)
	}
}
