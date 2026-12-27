// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A worker whose storage node was migrated away is a free worker, and the name
// that node was built under is no longer free.
//
// Talos lab, 2026-12-27: worker-3's node was migrated to worker-6 and kept its
// name, which says worker-3. A growth document for worker-3 then derived the
// same name, the create answered AlreadyExists, and the expansion recorded the
// moved node as the one it had built. The document reported "expanded into
// cluster ... and 1 node(s)" after 20 seconds and worker-3 had no node.

package deployment

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aMovedNode is the node built on worker-1 at slot 0, now running on movedTo.
func aMovedNode(movedTo string) *simplyblockv1alpha2.StorageNode {
	return &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName(theCluster, "worker-1", 0), Namespace: theNamespace},
		Spec: simplyblockv1alpha2.StorageNodeSpec{
			ClusterRef: theCluster,
			WorkerNode: movedTo,
			Slot:       ptr.To(int32(0)),
		},
	}
}

func nodesByWorker(t *testing.T, r *ClusterDeploymentConfigReconciler) map[string][]string {
	t.Helper()
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(context.Background(), &nodes); err != nil {
		t.Fatalf("listing the nodes: %v", err)
	}
	byWorker := map[string][]string{}
	for i := range nodes.Items {
		worker := nodes.Items[i].Spec.WorkerNode
		byWorker[worker] = append(byWorker[worker], nodes.Items[i].Name)
	}
	return byWorker
}

func expandOntoTheVacatedWorker(t *testing.T) (*ClusterDeploymentConfigReconciler, *simplyblockv1alpha2.ClusterDeploymentConfig) {
	t.Helper()
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	objects := append(workers("worker-1", "worker-2", "worker-9"), config, aCluster(nil), aMovedNode("worker-9"))
	r := reconcilerFor(t, objects...)
	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	return r, config
}

func TestAVacatedWorkerGetsANodeOfItsOwn(t *testing.T) {
	r, _ := expandOntoTheVacatedWorker(t)

	byWorker := nodesByWorker(t, r)
	if len(byWorker["worker-1"]) != 1 {
		t.Fatalf("worker-1 has %d node(s) after the expansion, want one: %v", len(byWorker["worker-1"]), byWorker)
	}
	if got := byWorker["worker-9"]; len(got) != 1 || got[0] != nodeName(theCluster, "worker-1", 0) {
		t.Errorf("the moved node is %v, want it left as it was on worker-9", got)
	}
	if byWorker["worker-1"][0] == nodeName(theCluster, "worker-1", 0) {
		t.Errorf("the new node took the moved node's name")
	}
}

func TestTheMovedNodeIsNotRecordedAsBuiltByTheDocument(t *testing.T) {
	r, config := expandOntoTheVacatedWorker(t)

	var written simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(config), &written); err != nil {
		t.Fatalf("reading the document: %v", err)
	}
	if slices.Contains(written.Status.NodeRefs, nodeName(theCluster, "worker-1", 0)) {
		t.Errorf("status.nodeRefs names the node that moved to worker-9: %v", written.Status.NodeRefs)
	}
	if len(written.Status.NodeRefs) != 2 {
		t.Errorf("status.nodeRefs holds %d node(s), want the two the document describes: %v",
			len(written.Status.NodeRefs), written.Status.NodeRefs)
	}
}

func TestASecondPassAddsNothingBesideTheVacatedWorkersNode(t *testing.T) {
	r, config := expandOntoTheVacatedWorker(t)
	first := nodesByWorker(t, r)

	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("second createNodes: %v", err)
	}
	second := nodesByWorker(t, r)
	if len(second["worker-1"]) != 1 || second["worker-1"][0] != first["worker-1"][0] {
		t.Errorf("the second pass left %v on worker-1, want the node of the first pass %v",
			second["worker-1"], first["worker-1"])
	}
}

func TestTheNameOfAFreeSlotIsTheDerivedOne(t *testing.T) {
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	objects := append(workers("worker-1", "worker-2"), config, aCluster(nil))
	r := reconcilerFor(t, objects...)
	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	if got := nodesByWorker(t, r)["worker-1"]; len(got) != 1 || got[0] != nodeName(theCluster, "worker-1", 0) {
		t.Errorf("worker-1's node is %v, want the derived name %s", got, nodeName(theCluster, "worker-1", 0))
	}
}
