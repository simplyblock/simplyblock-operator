// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A Restart that adds devices to the node.
//
// The control plane adds the devices a restart names (new_ssd_pcie) to the node
// as new devices. They have to be on the node's spec.config.deviceNames too: the
// node's pod rebuilds its host configuration from that list on every start, so a
// device the list lacks is gone from the node again after its next pod restart.
//
// The list is written once the node is back online. The control plane checks
// the devices before it stops the node and drops a restart it refuses, so a node
// back online is one that took them. A device written before the call stayed
// listed whatever the control plane made of it, and a name it refuses then
// stopped the node's pod from configuring at all.
//
// On a worker that runs several nodes of the cluster, every one of them lists
// the device: the worker has one entry in the per-node configuration, which the
// host splits among its nodes, and it is rendered from any of them.

package node

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	return node.Spec.Config.Devices()
}

// nodeDevices reads a node's device list back from the API server.
func nodeDevices(t *testing.T, apiClient client.Client, name string) []string {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	if err := apiClient.Get(context.Background(), client.ObjectKey{Namespace: opsNamespace, Name: name}, &node); err != nil {
		t.Fatalf("reading node %s: %v", name, err)
	}
	return node.Spec.Config.Devices()
}

// aNodeOf is another storage node on a worker, of the given cluster, listing the
// given devices.
func aNodeOf(name, cluster, worker string, devices ...string) *simplyblockv1alpha2.StorageNode {
	node := &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: opsNamespace},
		Spec:       simplyblockv1alpha2.StorageNodeSpec{ClusterRef: cluster, WorkerNode: worker},
	}
	node.Spec.Config.DeviceNames = listedDevices(devices)
	return node
}

// addingDevices is a Restart adding the given devices.
func addingDevices(devices ...string) *simplyblockv1alpha2.StorageNodeOps {
	ops := anOperation("add-devices", simplyblockv1alpha2.StorageNodeOpsActionRestart)
	ops.Spec.Restart = &simplyblockv1alpha2.NodeRestartSpec{NewSsdPcie: devices}
	return ops
}

// listingDevices gives the node a device list.
func listingDevices(t *testing.T, apiClient client.Client, devices ...string) {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	node.Spec.Config.DeviceNames = listedDevices(devices)
	if err := apiClient.Update(context.Background(), &node); err != nil {
		t.Fatalf("listing the node's devices: %v", err)
	}
}

func TestARestartSendsTheDevicesItAdds(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "0000:02:00.0")

	if _, err := performing(t, r, addingDevices("0000:04:00.0", "0000:02:00.0"), stepRequesting); err != nil {
		t.Fatalf("the restart request: %v", err)
	}

	if len(api.restarts) != 1 {
		t.Fatalf("%d restart(s) issued, want one", len(api.restarts))
	}
	if got := api.restarts[0].NewSsdPcie; !slices.Equal(got, []string{"0000:04:00.0", "0000:02:00.0"}) {
		t.Errorf("the restart carried new_ssd_pcie %v, want the devices the operation names", got)
	}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:02:00.0"}) {
		t.Errorf("the node lists %v before the restart is back, want its own list alone", got)
	}
}

func TestARestartListsItsDevicesOnceTheNodeIsBackOnline(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "0000:02:00.0")

	done, err := performing(t, r, addingDevices("0000:04:00.0", "0000:02:00.0"), stepAwaiting)
	if err != nil || !done {
		t.Fatalf("the restart's wait: done %v, %v", done, err)
	}

	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:02:00.0", "0000:04:00.0"}) {
		t.Errorf("the node lists %v, want its own device and the added one", got)
	}
}

// A node that does not come back lists nothing: the control plane drops a
// restart whose devices it refuses, and the node stays where it was.
func TestARestartWhoseNodeIsNotBackListsNothing(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "/dev/disk/by-id/nvme-a")

	if done, err := performing(t, r, addingDevices("/dev/disk/by-id/nvme-b"), stepAwaiting); err != nil || done {
		t.Fatalf("the restart's wait: done %v, %v; want it waiting", done, err)
	}

	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"/dev/disk/by-id/nvme-a"}) {
		t.Errorf("the node lists %v while its restart is not back, want it unchanged", got)
	}
}

// A block device is listed by its path, the spelling a logical block cluster's
// list carries.
func TestARestartListsTheBlockDevicesItAdds(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "/dev/disk/by-id/nvme-a")

	if _, err := performing(t, r, addingDevices("/dev/disk/by-id/nvme-b"), stepAwaiting); err != nil {
		t.Fatalf("the restart's wait: %v", err)
	}

	want := []string{"/dev/disk/by-id/nvme-a", "/dev/disk/by-id/nvme-b"}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, want) {
		t.Errorf("the node lists %v, want %v", got, want)
	}
}

// An address is one device in either case. It is sent and listed in lower case,
// the spelling the control plane and the host compare by, so an address the
// node already lists is not listed twice.
func TestARestartSpellsAddressesInLowerCase(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "0000:3b:00.0")
	ops := addingDevices("0000:3B:00.0", "0000:5E:00.0")

	if _, err := performing(t, r, ops, stepRequesting); err != nil {
		t.Fatalf("the restart request: %v", err)
	}
	api.reporting(nodeStatusOnline)
	if _, err := performing(t, r, ops, stepAwaiting); err != nil {
		t.Fatalf("the restart's wait: %v", err)
	}

	if got := api.restarts[0].NewSsdPcie; !slices.Equal(got, []string{"0000:3b:00.0", "0000:5e:00.0"}) {
		t.Errorf("the restart carried new_ssd_pcie %v, want the addresses in lower case", got)
	}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:3b:00.0", "0000:5e:00.0"}) {
		t.Errorf("the node lists %v, want each address once, in lower case", got)
	}
}

// Every node of the cluster on the worker lists the device, because the worker
// has one entry in the per-node configuration. A node of another cluster on the
// worker is that cluster's, and keeps its list.
func TestARestartListsItsDevicesOnEveryNodeOfTheClusterOnTheWorker(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	slot := aNodeOf("a-node-slot-1", opsCluster, opsWorker, "0000:02:00.0")
	other := aNodeOf("another-clusters-node", "another-cluster", opsWorker, "0000:09:00.0")
	elsewhere := aNodeOf("a-node-elsewhere", opsCluster, "worker-2", "0000:02:00.0")
	r, apiClient := anOpsWorld(t, api, slot, other, elsewhere)
	listingDevices(t, apiClient, "0000:02:00.0")

	if _, err := performing(t, r, addingDevices("0000:04:00.0"), stepAwaiting); err != nil {
		t.Fatalf("the restart's wait: %v", err)
	}

	want := []string{"0000:02:00.0", "0000:04:00.0"}
	for _, name := range []string{opsNodeName, slot.Name} {
		if got := nodeDevices(t, apiClient, name); !slices.Equal(got, want) {
			t.Errorf("node %s lists %v, want %v", name, got, want)
		}
	}
	if got := nodeDevices(t, apiClient, other.Name); !slices.Equal(got, []string{"0000:09:00.0"}) {
		t.Errorf("another cluster's node lists %v, want its own list", got)
	}
	if got := nodeDevices(t, apiClient, elsewhere.Name); !slices.Equal(got, []string{"0000:02:00.0"}) {
		t.Errorf("a node on another worker lists %v, want its own list", got)
	}
}

// A restart naming no device sends none and leaves the list as it was.
func TestARestartNamingNoDeviceLeavesTheListAlone(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "0000:02:00.0")
	ops := anOperation("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart)

	if _, err := performing(t, r, ops, stepRequesting); err != nil {
		t.Fatalf("the restart request: %v", err)
	}
	api.reporting(nodeStatusOnline)
	if _, err := performing(t, r, ops, stepAwaiting); err != nil {
		t.Fatalf("the restart's wait: %v", err)
	}

	if len(api.restarts) != 1 || len(api.restarts[0].NewSsdPcie) != 0 {
		t.Errorf("the restarts carried %+v, want one with no new devices", api.restarts)
	}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:02:00.0"}) {
		t.Errorf("the node lists %v, want it unchanged", got)
	}
}

// A refused restart adds nothing: the node was online and the restart not
// forced, so the control plane never sees the devices.
func TestARefusedRestartListsNoDevice(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	r, apiClient := anOpsWorld(t, api)
	listingDevices(t, apiClient, "0000:02:00.0")

	if _, err := performing(t, r, addingDevices("0000:04:00.0"), stepRequesting); err == nil {
		t.Fatal("an unforced restart of an online node was issued")
	}

	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:02:00.0"}) {
		t.Errorf("the node lists %v after a refused restart, want it unchanged", got)
	}
}
