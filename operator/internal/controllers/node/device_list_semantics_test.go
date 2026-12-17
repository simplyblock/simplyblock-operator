// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a node's device list means, and what the operations that add devices do
// with it.
//
// An unset spec.config.deviceNames is no filter: the node's configure takes
// every eligible device of the worker. A device a restart or a migration adds
// is among them already, so the list stays unset; listing the device would
// narrow the node to it and lose the rest at the next pod start. An empty list
// names no device, which a configure cannot be told, so the node gets no entry.
//
// The devices an operation adds are checked against the nodes of other
// clusters on the worker once more right before they are committed, because a
// node created there after the operation was admitted passed its own check
// while the devices were not listed yet.

package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

// nodeConfig reads a node's configuration back from the API server.
func nodeConfig(t *testing.T, apiClient client.Client, name string) simplyblockv1alpha2.StorageNodeConfig {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	if err := apiClient.Get(context.Background(), client.ObjectKey{Namespace: opsNamespace, Name: name}, &node); err != nil {
		t.Fatalf("reading node %s: %v", name, err)
	}
	return node.Spec.Config
}

// allowingOnly gives the node the deprecated allow list and no device names.
func allowingOnly(t *testing.T, apiClient client.Client, addresses ...string) {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	node.Spec.Config.DeviceNames = nil
	node.Spec.Config.PcieAllowList = addresses //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	if err := apiClient.Update(context.Background(), &node); err != nil {
		t.Fatalf("giving the node an allow list: %v", err)
	}
}

// A node that lists no device keeps listing none after a restart adds one, and
// so does a node of its cluster on the worker that lists none. The added device
// is eligible on the next pod start without being listed.
func TestARestartLeavesAnUnsetListUnset(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	slot := aNodeOf("a-node-slot-1", opsCluster, opsWorker)
	r, apiClient := anOpsWorld(t, api, slot)
	listingDevices(t, apiClient)

	if done, err := performing(t, r, addingDevices("0000:04:00.0"), stepAwaiting); err != nil || !done {
		t.Fatalf("the restart's wait: done %v, %v", done, err)
	}

	for _, name := range []string{opsNodeName, slot.Name} {
		if config := nodeConfig(t, apiClient, name); config.DeviceNames != nil {
			t.Errorf("node %s lists %v, want its list unset so it keeps every device", name, *config.DeviceNames)
		}
	}
}

// A node whose devices are still in the deprecated allow list states a list:
// its added device joins deviceNames, which the render and the fold merge with
// the allow list.
func TestARestartListsTheDeviceBesideAnAllowList(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	r, apiClient := anOpsWorld(t, api)
	allowingOnly(t, apiClient, "0000:02:00.0")

	if _, err := performing(t, r, addingDevices("0000:04:00.0"), stepAwaiting); err != nil {
		t.Fatalf("the restart's wait: %v", err)
	}

	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:04:00.0"}) {
		t.Errorf("the node lists %v, want the added device beside its allow list", got)
	}
}

// A node of another cluster created on the worker after the restart was
// admitted, listing the device or listing none, stops the restart before it is
// issued.
func TestARestartIsNotIssuedForADeviceAnotherClusterClaimedSinceAdmission(t *testing.T) {
	for name, other := range map[string]*simplyblockv1alpha2.StorageNode{
		"listing it":   aNodeOf("another-clusters-node", "another-cluster", opsWorker, "0000:04:00.0"),
		"listing none": aNodeOf("another-clusters-node", "another-cluster", opsWorker),
	} {
		t.Run(name, func(t *testing.T) {
			api := aControlPlane().reporting(nodeStatusOffline)
			r, apiClient := anOpsWorld(t, api, other)
			listingDevices(t, apiClient, "0000:02:00.0")

			_, err := performing(t, r, addingDevices("0000:04:00.0"), stepRequesting)
			if err == nil {
				t.Fatal("the restart went ahead with a device another cluster's node claims")
			}
			if !strings.Contains(err.Error(), other.Name) {
				t.Errorf("the failure does not name the other node: %v", err)
			}
			if len(api.restarts) != 0 {
				t.Errorf("%d restart(s) issued, want none", len(api.restarts))
			}
		})
	}
}

// A node of another cluster that claims the device by the time the node is back
// keeps it off the list, and the operation says why.
func TestARestartBackOnlineDoesNotListADeviceAnotherClusterClaimed(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	other := aNodeOf("another-clusters-node", "another-cluster", opsWorker, "0000:04:00.0")
	r, apiClient := anOpsWorld(t, api, other)
	listingDevices(t, apiClient, "0000:02:00.0")

	done, err := performing(t, r, addingDevices("0000:04:00.0"), stepAwaiting)
	if err == nil || done {
		t.Fatalf("the wait finished (done %v, %v) although another cluster's node claims the device", done, err)
	}
	if !isTerminal(err) {
		t.Errorf("the failure is retried, want it final: %v", err)
	}
	if got := opsNodeDevices(t, apiClient); !slices.Equal(got, []string{"0000:02:00.0"}) {
		t.Errorf("the node lists %v, want its own list alone", got)
	}
}

// A migration whose node lists no device keeps listing none on the target.
func TestARepointLeavesAnUnsetListUnset(t *testing.T) {
	api := aControlPlane()
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))
	listingDevices(t, apiClient)
	ops := aRelocation()
	ops.Spec.Migrate.NewSsdPcie = []string{"0000:04:00.0"}

	if done, err := performing(t, r, ops, stepPromoting); err != nil || !done {
		t.Fatalf("promoting: done %v, %v", done, err)
	}

	config := nodeConfig(t, apiClient, opsNodeName)
	if config.DeviceNames != nil {
		t.Errorf("the node lists %v after the move, want its list unset", *config.DeviceNames)
	}
}

// A node of another cluster on the target that claims a device the migration
// brings there stops the migration in Preparing, where it can still stop.
func TestAMigrationStopsWhenAnotherClusterOnTheTargetClaimsItsDevices(t *testing.T) {
	for name, other := range map[string]*simplyblockv1alpha2.StorageNode{
		"a device it adds":  aNodeOf("another-clusters-node", "another-cluster", opsTarget, "0000:04:00.0"),
		"a device it lists": aNodeOf("another-clusters-node", "another-cluster", opsTarget, "0000:02:00.0"),
	} {
		t.Run(name, func(t *testing.T) {
			r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), other)
			listingDevices(t, apiClient, "0000:02:00.0")
			ops := aRelocation()
			ops.Spec.Migrate.NewSsdPcie = []string{"0000:04:00.0"}

			_, err := performing(t, r, ops, stepPreparing)
			if err == nil || !isTerminal(err) {
				t.Fatalf("preparing: %v, want a final refusal", err)
			}
			if !strings.Contains(err.Error(), other.Name) {
				t.Errorf("the refusal does not name the other node: %v", err)
			}
		})
	}
}

// A node stating an empty device list gets no entry, since an entry cannot say
// "no device"; the other workers' entries are written and the pass reports it.
func TestANodeListingNoDeviceGetsNoEntry(t *testing.T) {
	scheme := testsupport.NewScheme(t, corev1.AddToScheme)
	cluster := aSnapshotCluster()
	none := aClusterNode("n-w1", "w1")
	none.Spec.Config.SetDevices(nil)
	listed := aClusterNode("n-w2", "w2")
	listed.Spec.Config.SetDevices([]string{"0000:02:00.0"})
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	workload := &Workload{Client: apiClient}

	err := workload.ReconcileConfig(context.Background(), cluster,
		[]simplyblockv1alpha2.StorageNode{*none, *listed})
	if err == nil || !strings.Contains(err.Error(), "n-w1") {
		t.Errorf("the pass reported %v, want the node with no device named", err)
	}

	var config corev1.ConfigMap
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: PerNodeConfigMapName(cluster.Name)}
	if err := apiClient.Get(context.Background(), key, &config); err != nil {
		t.Fatalf("reading the per-node configuration: %v", err)
	}
	if _, ok := config.Data["w1"]; ok {
		t.Error("the node listing no device got an entry, which takes every device")
	}
	if _, ok := config.Data["w2"]; !ok {
		t.Error("the other worker's entry was not written")
	}
}

// isTerminal reports whether err ends the operation rather than being retried.
func isTerminal(err error) bool {
	var fatal *terminalStepError
	return errors.As(err, &fatal)
}
