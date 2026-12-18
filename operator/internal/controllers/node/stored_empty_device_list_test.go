// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A node stored with an explicit `deviceNames: []` before the field told empty
// from unset.
//
// The CRD and the webhook admitted such a node from a YAML client (kubectl,
// Helm, GitOps), and it rendered as an empty filter: every eligible device of
// the worker. Go decodes it as a non-nil empty slice, which now reads as "no
// device", a meaning admission only takes on a multi-attach cluster whose
// journals are LUNs on the array. Everywhere else the stored list still means
// what it meant when it was admitted, and every reader of the list has to agree
// on that: the per-node configuration, the claim, and the writers that add
// devices to it. spec.config is operator-only on update, so nobody can fix the
// list in place.

package node

import (
	"context"
	"encoding/json"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	atlaskube "github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

// storedWithAnEmptyList gives the node the list a YAML `deviceNames: []`
// decodes to, through the decoder rather than by hand.
func storedWithAnEmptyList(t *testing.T, node *simplyblockv1alpha2.StorageNode) *simplyblockv1alpha2.StorageNode {
	t.Helper()
	node.Spec.Config.DeviceNames = nil
	if err := json.Unmarshal([]byte(`{"deviceNames":[]}`), &node.Spec.Config); err != nil {
		t.Fatalf("decoding the stored list: %v", err)
	}
	if node.Spec.Config.DeviceNames == nil {
		t.Fatal("the decoder left the list unset, so this proves nothing")
	}
	return node
}

// storingAnEmptyList rewrites the ops fixture's node as one stored before this
// change with an empty list.
func storingAnEmptyList(t *testing.T, apiClient client.Client) {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	storedWithAnEmptyList(t, &node)
	if err := apiClient.Update(context.Background(), &node); err != nil {
		t.Fatalf("storing the node with an empty list: %v", err)
	}
}

// The node's entry is written, and it is the entry of a node that lists no
// device: every eligible device, which is what the node's pod has been taking.
func TestAStoredEmptyListRendersAsEveryDevice(t *testing.T) {
	scheme := testsupport.NewScheme(t, corev1.AddToScheme)
	cluster := aSnapshotCluster()
	stored := storedWithAnEmptyList(t, aClusterNode("n-w1", "w1"))
	unset := aClusterNode("n-w1", "w1")
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	workload := &Workload{Client: apiClient}

	if err := workload.ReconcileConfig(context.Background(), cluster,
		[]simplyblockv1alpha2.StorageNode{*stored}); err != nil {
		t.Fatalf("the pass failed on a node stored with an empty list: %v", err)
	}

	var config corev1.ConfigMap
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: PerNodeConfigMapName(cluster.Name)}
	if err := apiClient.Get(context.Background(), key, &config); err != nil {
		t.Fatalf("reading the per-node configuration: %v", err)
	}
	entry, ok := config.Data["w1"]
	if !ok {
		t.Fatal("the node stored with an empty list got no entry")
	}
	if want := renderNodeConfig(cluster, unset); entry != want {
		t.Errorf("the entry is\n%s\nwant the entry of a node with the list unset\n%s", entry, want)
	}
}

// One node stored with an empty list does not stop the cluster's workload pass:
// the pass reaches the DaemonSet and enrolls every worker.
func TestAStoredEmptyListDoesNotStopTheWorkloadPass(t *testing.T) {
	cluster := aSizedCluster()
	objects := []client.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-2"}},
		cluster, storedWithAnEmptyList(t, aNodeOn("worker-1")), aNodeOn("worker-2"),
	}
	r := aWorkloadReconciler(t, objects...)

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: enrollNamespace, Name: enrollCluster},
	}); err != nil {
		t.Fatalf("the workload pass stopped on a node stored with an empty list: %v", err)
	}

	var daemonSets appsv1.DaemonSetList
	if err := r.List(context.Background(), &daemonSets, client.InNamespace(enrollNamespace)); err != nil {
		t.Fatalf("listing the DaemonSets: %v", err)
	}
	if len(daemonSets.Items) == 0 {
		t.Error("the pass did not reach the DaemonSet")
	}
	for _, name := range []string{"worker-1", "worker-2"} {
		var worker corev1.Node
		if err := r.Get(context.Background(), client.ObjectKey{Name: name}, &worker); err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		if worker.Labels[atlaskube.LabelStorageNodeSet] != enrollCluster {
			t.Errorf("%s was not enrolled", name)
		}
	}
}

// A restart adding a device to a node stored with an empty list leaves it
// taking every device. Listing the added device would narrow the node to it.
func TestARestartLeavesAStoredEmptyListTakingEveryDevice(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOnline)
	r, apiClient := anOpsWorld(t, api)
	storingAnEmptyList(t, apiClient)

	if done, err := performing(t, r, addingDevices("0000:04:00.0"), stepAwaiting); err != nil || !done {
		t.Fatalf("the restart's wait: done %v, %v", done, err)
	}

	if got := opsNodeDevices(t, apiClient); len(got) != 0 {
		t.Errorf("the node lists %v, want it to keep taking every device", got)
	}
}

// A migration adding a device to a node stored with an empty list leaves it
// taking every device on the target.
func TestARepointLeavesAStoredEmptyListTakingEveryDevice(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true))
	storingAnEmptyList(t, apiClient)
	ops := aRelocation()
	ops.Spec.Migrate.NewSsdPcie = []string{"0000:04:00.0"}

	if done, err := performing(t, r, ops, stepPromoting); err != nil || !done {
		t.Fatalf("promoting: done %v, %v", done, err)
	}

	if got := opsNodeDevices(t, apiClient); len(got) != 0 {
		t.Errorf("the node lists %v after the move, want it to keep taking every device", got)
	}
}

// A node stored with an empty list takes every device wherever it runs, so
// moving it next to another cluster's list is a double claim.
func TestAMigrationOfAStoredEmptyListClaimsEveryDeviceOfTheTarget(t *testing.T) {
	other := aNodeOf("another-clusters-node", "another-cluster", opsTarget, "0000:09:00.0")
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), other)
	storingAnEmptyList(t, apiClient)

	_, err := performing(t, r, aRelocation(), stepPreparing)
	if err == nil || !isTerminal(err) {
		t.Fatalf("preparing: %v, want a final refusal", err)
	}
}

// Another cluster's node stored with an empty list claims every device of the
// worker, so a restart adding one there is stopped.
func TestAStoredEmptyListOfAnotherClusterClaimsEveryDevice(t *testing.T) {
	otherCluster := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "another-cluster", Namespace: opsNamespace},
	}
	other := storedWithAnEmptyList(t, aNodeOf("another-clusters-node", "another-cluster", opsWorker))
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api, otherCluster, other)
	listingDevices(t, apiClient, "0000:02:00.0")

	if _, err := performing(t, r, addingDevices("0000:04:00.0"), stepRequesting); err == nil {
		t.Fatal("the restart went ahead although another cluster's node takes every device")
	}
	if len(api.restarts) != 0 {
		t.Errorf("%d restart(s) issued, want none", len(api.restarts))
	}
}
