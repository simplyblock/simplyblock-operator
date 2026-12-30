// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Growing a cluster onto a worker that has hosted a node before.
//
// A node keeps the name it was built with, and the name carries the worker it
// was built on. A node migrated away leaves its worker free and its name taken,
// and a removed node leaves both its object and its name behind. Either way the
// worker's slot is empty, and a growth document naming the worker owes it a node.

package deployment

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aNodeBuiltOnWorker1 is a node of the cluster built on worker-1, which its
// name says, and running on worker now.
func aNodeBuiltOnWorker1(worker string) *simplyblockv1alpha2.StorageNode {
	return &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName(theCluster, "worker-1", 0), Namespace: theNamespace},
		Spec: simplyblockv1alpha2.StorageNodeSpec{
			ClusterRef: theCluster,
			WorkerNode: worker,
			Slot:       ptr.To(int32(0)),
		},
		Status: simplyblockv1alpha2.StorageNodeStatus{Phase: simplyblockv1alpha2.StorageNodePhaseOnline},
	}
}

// grown runs the node creation of a growth document over worker-1 and
// worker-2 the given number of times, and returns the nodes there are and the
// nodes the document recorded.
func grown(t *testing.T, passes int, before ...client.Object) ([]simplyblockv1alpha2.StorageNode, []string) {
	t.Helper()
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	objects := append(workers("worker-1", "worker-2"), config, aCluster(nil))
	r := reconcilerFor(t, append(objects, before...)...)

	for pass := 0; pass < passes; pass++ {
		if _, err := r.createNodes(context.Background(), config); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}

	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(context.Background(), &nodes); err != nil {
		t.Fatalf("listing the nodes: %v", err)
	}
	var stored simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(config), &stored); err != nil {
		t.Fatalf("reading the document: %v", err)
	}
	return nodes.Items, stored.Status.NodeRefs
}

// liveOn names the nodes on worker that are not removed.
func liveOn(nodes []simplyblockv1alpha2.StorageNode, worker string) []string {
	var names []string
	for i := range nodes {
		if nodes[i].Spec.WorkerNode == worker &&
			nodes[i].Status.Phase != simplyblockv1alpha2.StorageNodePhaseRemoved {
			names = append(names, nodes[i].Name)
		}
	}
	return names
}

// Regression: 2026-12-25, simplyblock-operator#1324.
func TestAGrowthDocumentGivesANodeToAWorkerItsFirstNodeMovedAwayFrom(t *testing.T) {
	moved := aNodeBuiltOnWorker1("worker-9")

	nodes, recorded := grown(t, 1, moved)

	onWorker := liveOn(nodes, "worker-1")
	if len(onWorker) != 1 {
		t.Fatalf("worker-1 has the nodes %v, want one new node", onWorker)
	}
	if onWorker[0] == moved.Name {
		t.Errorf("the node on worker-1 is %s, the node that runs on worker-9", moved.Name)
	}
	if slices.Contains(recorded, moved.Name) {
		t.Errorf("the document recorded %v, which holds the node of another worker", recorded)
	}
	if !slices.Contains(recorded, onWorker[0]) {
		t.Errorf("the document recorded %v, without the node it created on worker-1", recorded)
	}
}

// The name a second node of a worker takes is found again on every pass, so
// the passes after the first create nothing.
func TestGrowingOntoAWorkerWhoseNameIsTakenIsIdempotent(t *testing.T) {
	nodes, _ := grown(t, 3, aNodeBuiltOnWorker1("worker-9"))

	if len(nodes) != 3 {
		t.Fatalf("three passes left %d nodes, want the moved one and one per worker", len(nodes))
	}
}

// A node the document itself built and somebody then removed is not built a
// second time by a document that is still creating its other nodes.
func TestADocumentDoesNotRebuildANodeOfItsOwnThatWasRemoved(t *testing.T) {
	removed := aNodeBuiltOnWorker1("worker-1")
	removed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	config.Status.NodeRefs = []string{removed.Name}
	objects := append(workers("worker-1", "worker-2"), config, aCluster(nil), removed)
	r := reconcilerFor(t, objects...)

	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}

	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(context.Background(), &nodes); err != nil {
		t.Fatalf("listing the nodes: %v", err)
	}
	if onWorker := liveOn(nodes.Items, "worker-1"); len(onWorker) != 0 {
		t.Errorf("the document built %v on worker-1 again, after its node there was removed", onWorker)
	}
}

// Regression: 2026-12-25, simplyblock-operator#1326.
func TestAGrowthDocumentGivesANodeToAWorkerWhoseNodeWasRemoved(t *testing.T) {
	removed := aNodeBuiltOnWorker1("worker-1")
	removed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved

	nodes, recorded := grown(t, 2, removed)

	onWorker := liveOn(nodes, "worker-1")
	if len(onWorker) != 1 {
		t.Fatalf("worker-1 has the live nodes %v, want one new node", onWorker)
	}
	if slices.Contains(recorded, removed.Name) {
		t.Errorf("the document recorded %v, which holds the removed node", recorded)
	}
	if !slices.Contains(recorded, onWorker[0]) {
		t.Errorf("the document recorded %v, without the node it created on worker-1", recorded)
	}
}

// A document one of whose nodes was removed while it was still creating the
// rest keeps that node on its record and goes on to finish: nothing waits for
// the removed node to come online.
//
// Regression: review of simplyblock-operator#1327 and #1318.
func TestADocumentWithARemovedNodeOnRecordStillFinishes(t *testing.T) {
	ctx := context.Background()
	removed := aNodeBuiltOnWorker1("worker-1")
	removed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	config.Status.NodeRefs = []string{removed.Name}
	r := reconcilerFor(t, append(workers("worker-1", "worker-2"), config, aCluster(nil), removed)...)

	if done, err := r.createNodes(ctx, config); err != nil || !done {
		t.Fatalf("createNodes = %v, %v, want the step done", done, err)
	}
	setNodePhase(t, r.Client, "worker-2", simplyblockv1alpha2.StorageNodePhaseOnline)
	config = readDocument(t, r)
	if !slices.Contains(config.Status.NodeRefs, removed.Name) {
		t.Fatalf("the record is %v, want it to keep %s", config.Status.NodeRefs, removed.Name)
	}
	if done, err := r.activateCluster(ctx, config); err != nil || !done {
		t.Errorf("activateCluster = %v, %v, want the document finished on the node that is left", done, err)
	}
}

// A growth document approved while the worker's node is on its way out waits
// for it to be gone, and then gives the worker its new node.
//
// Regression: review of simplyblock-operator#1327. The control plane had
// removed the node and its object still said Removing, so the document took it
// for the worker's node, recorded it, and finished without creating one.
func TestAGrowthDocumentWaitsForANodeThatIsLeavingTheWorker(t *testing.T) {
	ctx := context.Background()
	leaving := aNodeBuiltOnWorker1("worker-1")
	leaving.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoving
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	r := reconcilerFor(t, append(workers("worker-1", "worker-2"), config, aCluster(nil), leaving)...)

	done, err := r.createNodes(ctx, config)
	if err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	config = readDocument(t, r)
	if done || slices.Contains(config.Status.NodeRefs, leaving.Name) {
		t.Fatalf("done = %v with %v on record, want to wait for %s without recording it",
			done, config.Status.NodeRefs, leaving.Name)
	}
	if len(config.Status.NodeRefs) != 1 {
		t.Errorf("the record is %v, want the node of worker-2, which waits for nothing", config.Status.NodeRefs)
	}
	recorder := r.Recorder.(*events.FakeRecorder)
	said := ""
	for len(recorder.Events) > 0 {
		said += <-recorder.Events + "\n"
	}
	if !strings.Contains(said, AwaitingNodes) || !strings.Contains(said, leaving.Name) {
		t.Errorf("the events are %q, want %s naming %s", said, AwaitingNodes, leaving.Name)
	}

	setNodePhase(t, r.Client, "worker-1", simplyblockv1alpha2.StorageNodePhaseRemoved)
	if done, err = r.createNodes(ctx, config); err != nil || !done {
		t.Fatalf("createNodes once the node is removed = %v, %v, want the step done", done, err)
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes); err != nil {
		t.Fatalf("listing the nodes: %v", err)
	}
	if onWorker := liveOn(nodes.Items, "worker-1"); len(onWorker) != 1 {
		t.Errorf("worker-1 has the live nodes %v, want one new node", onWorker)
	}
}

// A node of the document itself that is being removed is not waited for: it is
// on the record, and the document does not build the slot again.
func TestADocumentDoesNotWaitForANodeOfItsOwnThatIsLeaving(t *testing.T) {
	leaving := aNodeBuiltOnWorker1("worker-1")
	leaving.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoving
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	config.Status.NodeRefs = []string{leaving.Name}
	r := reconcilerFor(t, append(workers("worker-1", "worker-2"), config, aCluster(nil), leaving)...)

	if done, err := r.createNodes(context.Background(), config); err != nil || !done {
		t.Errorf("createNodes = %v, %v, want the step done", done, err)
	}
}
