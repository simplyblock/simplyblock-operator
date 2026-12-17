// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a document's storage network does: it reaches the StorageCluster it
// creates with its address pool, the nodes it creates state no address because
// the operator assigns one from the pool, and a document that states no network
// expands exactly as it did before the field existed.

package deployment

import (
	"context"
	"fmt"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// groupsInterface is the management interface the document fixture gives its group.
const groupsInterface = "eth1"

func aNetwork() *simplyblockv1alpha2.StorageNetworkSpec {
	return &simplyblockv1alpha2.StorageNetworkSpec{
		PodNetwork: true,
		Data: []simplyblockv1alpha2.StorageNetwork{{
			NetworkAttachmentRef: simplyblockv1alpha2.NetworkDefinitionReference{Name: "fabric-data"},
		}},
	}
}

// withNetwork states the network on the cluster template and drops the
// data interfaces the network replaces.
func withNetwork(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
	c.Spec.Cluster.Network = aNetwork()
	group := &c.Spec.NodeSets[0].Groups[0]
	group.DataInterfaces = nil
}

func TestADocumentWithoutANetworkExpandsAsItAlwaysDid(t *testing.T) {
	config := aDocument(nil)
	r := reconcilerFor(t)

	cluster, err := r.buildCluster(config, config.Spec.Cluster.Name)
	if err != nil {
		t.Fatal(err)
	}
	node := r.buildNode(config, cluster, config.Spec.NodeSets[0], config.Spec.NodeSets[0].Groups[0], "worker-1", 0)

	if cluster.Spec.StorageNodes.Network != nil {
		t.Errorf("the cluster carries network %+v for a document that states none", cluster.Spec.StorageNodes.Network)
	}
	if node.Spec.WorkerNode != "worker-1" {
		t.Errorf("the node is on worker %q, want worker-1", node.Spec.WorkerNode)
	}
	if cluster.Spec.StorageNodes.MgmtInterface != "" {
		t.Errorf("the cluster carries mgmtInterface %q, want the node to", cluster.Spec.StorageNodes.MgmtInterface)
	}
	if node.Spec.Config.MgmtInterface != groupsInterface {
		t.Errorf("the node's mgmtInterface = %q, want the group's %s", node.Spec.Config.MgmtInterface, groupsInterface)
	}
}

func TestTheDocumentsNetworkReachesTheClusterItCreates(t *testing.T) {
	config := aDocument(withNetwork)
	r := reconcilerFor(t)

	cluster, err := r.buildCluster(config, config.Spec.Cluster.Name)
	if err != nil {
		t.Fatal(err)
	}

	got := cluster.Spec.StorageNodes.Network
	if got == nil || len(got.Data) != 1 || got.Data[0].Name() != "fabric-data" {
		t.Fatalf("cluster network = %+v, want the document's", got)
	}
	if got == config.Spec.Cluster.Network {
		t.Error("the cluster shares the document's network, so an edit to one would change the other")
	}
	if len(cluster.Spec.StorageNodes.DataInterfaces) != 0 {
		t.Errorf("the cluster carries data interfaces %v beside a network", cluster.Spec.StorageNodes.DataInterfaces)
	}
	if cluster.Spec.StorageNodes.MgmtInterface != "" {
		t.Errorf("the cluster carries mgmtInterface %q beside a network, want the nodes to", cluster.Spec.StorageNodes.MgmtInterface)
	}
}

func validated(t *testing.T, mutate func(*simplyblockv1alpha2.ClusterDeploymentConfig)) []finding {
	t.Helper()
	config := aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Approved = false
		withNetwork(c)
		if mutate != nil {
			mutate(c)
		}
	})
	r := reconcilerFor(t, append(workers("worker-1", "worker-2"), config)...)
	found, err := r.validate(context.Background(), config)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	return found
}

// A document on a network states no address for any node: the operator takes
// each one from the pool when the node is added.
func TestADocumentWithItsNetworkAndNoNodeAddressesIsValid(t *testing.T) {
	if found := validated(t, nil); len(found) != 0 {
		t.Fatalf("findings = %+v, want none", found)
	}
}

// Two groups whose workers call their NICs different things each hand their nodes
// their own, which is what lets a fleet like that be one cluster.
func TestEachNodeCarriesItsGroupsInterfaces(t *testing.T) {
	config := aDocument(nil)
	group := config.Spec.NodeSets[0].Groups[0]
	group.MgmtInterface, group.DataInterfaces = "ens5f0", []string{"ens6f0"}
	r := reconcilerFor(t)
	cluster, err := r.buildCluster(config, config.Spec.Cluster.Name)
	if err != nil {
		t.Fatal(err)
	}

	node := r.buildNode(config, cluster, config.Spec.NodeSets[0], group, "worker-1", 0)

	if node.Spec.Config.MgmtInterface != "ens5f0" ||
		len(node.Spec.Config.DataInterfaces) != 1 || node.Spec.Config.DataInterfaces[0] != "ens6f0" {
		t.Errorf("the node carries %q %v, want its group's ens5f0 and [ens6f0]",
			node.Spec.Config.MgmtInterface, node.Spec.Config.DataInterfaces)
	}
	if cluster.Spec.StorageNodes.MgmtInterface != "" || len(cluster.Spec.StorageNodes.DataInterfaces) != 0 {
		t.Errorf("the cluster carries %q %v, want the nodes to", cluster.Spec.StorageNodes.MgmtInterface,
			cluster.Spec.StorageNodes.DataInterfaces)
	}
}

// The initial deployment adds its first nodes the way a growth adds later ones:
// one node-add per node, each naming its own NICs. A cluster whose groups name
// different NICs therefore expands into nodes that keep their group's names, and
// the cluster it creates carries none of them.
func TestTheNodesOfTwoGroupsKeepTheirOwnInterfaces(t *testing.T) {
	config := aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.NodeSets[0].Groups = append(c.Spec.NodeSets[0].Groups, simplyblockv1alpha2.NodeGroup{
			Name:           "jupiter",
			Workers:        []string{"worker-3"},
			MgmtInterface:  "ens1f0",
			DataInterfaces: []string{"ens1f1", "ens2f1"},
			Devices:        &simplyblockv1alpha2.DeviceSelection{NVMe: []string{"0000:88:00.0"}},
		})
	})
	objects := append(workers("worker-1", "worker-2", "worker-3"), config)
	r := reconcilerFor(t, objects...)

	if done, err := r.createCluster(context.Background(), config); err != nil || !done {
		t.Fatalf("createCluster: done=%v err=%v", done, err)
	}
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: theNamespace, Name: theCluster}, &cluster); err != nil {
		t.Fatalf("the cluster was not created: %v", err)
	}
	if workload := cluster.Spec.StorageNodes; workload != nil &&
		(workload.MgmtInterface != "" || len(workload.DataInterfaces) != 0) {
		t.Errorf("the cluster carries %q %v, want the nodes to", workload.MgmtInterface, workload.DataInterfaces)
	}

	config.Status.ClusterRef = theCluster
	if done, err := r.createNodes(context.Background(), config); err != nil || !done {
		t.Fatalf("createNodes: done=%v err=%v", done, err)
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(context.Background(), &nodes); err != nil {
		t.Fatalf("listing the nodes: %v", err)
	}

	want := map[string]string{
		"worker-1": "eth1 [eth2]",
		"worker-2": "eth1 [eth2]",
		"worker-3": "ens1f0 [ens1f1 ens2f1]",
	}
	if len(nodes.Items) != len(want) {
		t.Fatalf("created %d nodes, want one per worker", len(nodes.Items))
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		got := fmt.Sprintf("%s %v", node.Spec.Config.MgmtInterface, node.Spec.Config.DataInterfaces)
		if got != want[node.Spec.WorkerNode] {
			t.Errorf("the node on %s carries %s, want its group's %s", node.Spec.WorkerNode, got, want[node.Spec.WorkerNode])
		}
	}
}
