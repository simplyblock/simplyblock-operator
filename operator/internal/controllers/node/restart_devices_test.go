// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A Restart that adds devices to the node.
//
// The control plane adds the devices a restart names (new_ssd_pcie) to the node
// as new devices. They have to be on the node's spec.config.deviceNames too: the
// node's pod rebuilds its host configuration from that list on every start, so a
// device the list lacks is gone from the node again after its next pod restart.
// The list is written before the restart is issued, so a crash between the two
// leaves a device the next start picks up rather than one the control plane
// knows and the list does not.

package node

import (
	"context"
	"slices"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// opsNodeDevices reads the node's device list back from the API server.
func opsNodeDevices(t *testing.T, apiClient client.Client) []string {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	return node.Spec.Config.DeviceNames
}

// listingDevices gives the node a device list.
func listingDevices(t *testing.T, apiClient client.Client, devices ...string) {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	node.Spec.Config.DeviceNames = devices
	if err := apiClient.Update(context.Background(), &node); err != nil {
		t.Fatalf("listing the node's devices: %v", err)
	}
}

func TestARestartSendsTheDevicesItAddsAndListsThem(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "0000:02:00.0")
	ops := anOperation("add-a-drive", simplyblockv1alpha2.StorageNodeOpsActionRestart)
	ops.Spec.Restart = &simplyblockv1alpha2.NodeRestartSpec{NewSsdPcie: []string{"0000:04:00.0", "0000:02:00.0"}}

	if _, err := performing(t, r, ops, stepRequesting); err != nil {
		t.Fatalf("the restart request: %v", err)
	}

	if len(api.restarts) != 1 {
		t.Fatalf("%d restart(s) issued, want one", len(api.restarts))
	}
	if got := api.restarts[0].NewSsdPcie; !slices.Equal(got, []string{"0000:04:00.0", "0000:02:00.0"}) {
		t.Errorf("the restart carried new_ssd_pcie %v, want the devices the operation names", got)
	}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:02:00.0", "0000:04:00.0"}) {
		t.Errorf("the node lists %v, want its own device and the added one", got)
	}
}

// A block device is listed by its path, the spelling a logical block cluster's
// list carries.
func TestARestartListsTheBlockDevicesItAdds(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "/dev/disk/by-id/nvme-a")
	ops := anOperation("add-a-disk", simplyblockv1alpha2.StorageNodeOpsActionRestart)
	ops.Spec.Restart = &simplyblockv1alpha2.NodeRestartSpec{NewSsdPcie: []string{"/dev/disk/by-id/nvme-b"}}

	if _, err := performing(t, r, ops, stepRequesting); err != nil {
		t.Fatalf("the restart request: %v", err)
	}

	want := []string{"/dev/disk/by-id/nvme-a", "/dev/disk/by-id/nvme-b"}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, want) {
		t.Errorf("the node lists %v, want %v", got, want)
	}
}

// A restart naming no device sends none and leaves the list as it was.
func TestARestartNamingNoDeviceLeavesTheListAlone(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "0000:02:00.0")

	if _, err := performing(t, r, anOperation("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart),
		stepRequesting); err != nil {
		t.Fatalf("the restart request: %v", err)
	}

	if len(api.restarts) != 1 || len(api.restarts[0].NewSsdPcie) != 0 {
		t.Errorf("the restarts carried %+v, want one with no new devices", api.restarts)
	}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:02:00.0"}) {
		t.Errorf("the node lists %v, want it unchanged", got)
	}
}

// A refused restart adds nothing: the node was online and the restart not
// forced, so the control plane would never see the devices, and listing them
// would add them at the node's next start without the operation that asked for
// them having succeeded.
func TestARefusedRestartListsNoDevice(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "0000:02:00.0")
	ops := anOperation("add-a-drive", simplyblockv1alpha2.StorageNodeOpsActionRestart)
	ops.Spec.Restart = &simplyblockv1alpha2.NodeRestartSpec{NewSsdPcie: []string{"0000:04:00.0"}}

	if _, err := performing(t, r, ops, stepRequesting); err == nil {
		t.Fatal("an unforced restart of an online node was issued")
	}

	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:02:00.0"}) {
		t.Errorf("the node lists %v after a refused restart, want it unchanged", got)
	}
}
