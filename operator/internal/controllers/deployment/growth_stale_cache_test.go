// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Creating a document's nodes while the cache is behind the API server, and
// what a document keeps on its record when the nodes it built move, are
// removed, or are deleted.
//
// The step that creates nodes decides from the nodes that exist. Read from the
// cache, a node the pass before created, or a migration that has just re-pointed
// a node, is not there yet, and the step decided from a cluster that no longer
// was. It reads the API server instead (ClusterDeploymentConfigReconciler.Uncached).

package deployment

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

// behindItsCache is a reconciler whose cache holds no StorageNode at all,
// neither in a list nor by name, as an informer does that has not caught up,
// and whose uncached reader sees every node there is.
func behindItsCache(t *testing.T, objects ...client.Object) *ClusterDeploymentConfigReconciler {
	t.Helper()
	scheme := testsupport.NewScheme(t, corev1.AddToScheme)
	server := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&simplyblockv1alpha2.ClusterDeploymentConfig{},
			&simplyblockv1alpha2.StorageCluster{}).
		WithObjects(objects...).
		Build()
	cached := interceptor.NewClient(server, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, nodes := list.(*simplyblockv1alpha2.StorageNodeList); nodes {
				return nil
			}
			return c.List(ctx, list, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, node := obj.(*simplyblockv1alpha2.StorageNode); node {
				return apierrors.NewNotFound(simplyblockv1alpha2.GroupVersion.WithResource("storagenodes").GroupResource(), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	return &ClusterDeploymentConfigReconciler{
		Client:    cached,
		Uncached:  server,
		Scheme:    scheme,
		Recorder:  events.NewFakeRecorder(64),
		Namespace: theNamespace,
	}
}

// nodesOnTheServer lists the nodes as the API server has them.
func nodesOnTheServer(t *testing.T, r *ClusterDeploymentConfigReconciler) []simplyblockv1alpha2.StorageNode {
	t.Helper()
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.liveNodes().List(context.Background(), &nodes); err != nil {
		t.Fatalf("listing the nodes: %v", err)
	}
	return nodes.Items
}

// A cache that has not seen the migration, or the node the pass before
// created, decides nothing: the growth onto the vacated worker creates one
// node there, under the slot's next name, and the passes after it none.
//
// Regression: simplyblock-operator#1324 and #1328, review of #1327 and #1329.
// The holder of a taken name was read from the cache the list came from, so it
// was not found either, and the step took "not found" for a node of this slot
// created a moment ago: it recorded the node that runs on another worker.
func TestGrowthOntoAVacatedWorkerDoesNotDependOnTheCache(t *testing.T) {
	moved := aNodeBuiltOnWorker1("worker-9")
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	objects := append(workers("worker-1", "worker-2"), config, aCluster(nil), moved)
	r := behindItsCache(t, objects...)

	for pass := 0; pass < 3; pass++ {
		if _, err := r.createNodes(context.Background(), config); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}

	nodes := nodesOnTheServer(t, r)
	if len(nodes) != 3 {
		t.Fatalf("three passes left %d nodes, want the moved one and one per worker", len(nodes))
	}
	onWorker := liveOn(nodes, "worker-1")
	if len(onWorker) != 1 || onWorker[0] != nodeNameAt(theCluster, "worker-1", 0, 1) {
		t.Errorf("worker-1 has the nodes %v, want %s", onWorker, nodeNameAt(theCluster, "worker-1", 0, 1))
	}
	var stored simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(config), &stored); err != nil {
		t.Fatalf("reading the document: %v", err)
	}
	if slices.Contains(stored.Status.NodeRefs, moved.Name) {
		t.Errorf("the document recorded %v, which holds the node of worker-9", stored.Status.NodeRefs)
	}
}

// A node of the document's record whose object was deleted is built again, as
// every other missing node of the document is.
//
// Regression: review of #1327. Any recorded name counted as built, and the
// record is rebuilt from what counted, so the name stayed for good and the
// slot was never filled again.
func TestADocumentBuildsANodeOfItsRecordAgainWhoseObjectWasDeleted(t *testing.T) {
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	config.Status.NodeRefs = []string{nodeName(theCluster, "worker-1", 0), nodeName(theCluster, "worker-2", 0)}
	objects := append(workers("worker-1", "worker-2"), config, aCluster(nil))
	r := reconcilerFor(t, objects...)

	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}

	nodes := nodesOnTheServer(t, r)
	if len(liveOn(nodes, "worker-1")) != 1 || len(liveOn(nodes, "worker-2")) != 1 {
		t.Errorf("the document left the nodes %d, want one on each worker again", len(nodes))
	}
}

// A document that built a worker's first node keeps that node on its record
// after the node moved and another document gave the worker a new one.
//
// Regression: review of #1327. The slot's present node was looked for before
// the document's own record, so the first document recorded the replacement
// as its own and dropped the node it had built.
func TestADocumentKeepsItsOwnNodeWhenAnotherFilledTheSlotAfterIt(t *testing.T) {
	moved := aNodeBuiltOnWorker1("worker-9")
	replacement := aNodeBuiltOnWorker1("worker-1")
	replacement.Name = nodeNameAt(theCluster, "worker-1", 0, 1)
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	config.Status.NodeRefs = []string{moved.Name, nodeName(theCluster, "worker-2", 0)}
	objects := append(workers("worker-1", "worker-2"), config, aCluster(nil), moved, replacement)
	r := reconcilerFor(t, objects...)

	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}

	var stored simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(config), &stored); err != nil {
		t.Fatalf("reading the document: %v", err)
	}
	if !slices.Contains(stored.Status.NodeRefs, moved.Name) || slices.Contains(stored.Status.NodeRefs, replacement.Name) {
		t.Errorf("the document recorded %v, want the node it built (%s) and not the one another document built (%s)",
			stored.Status.NodeRefs, moved.Name, replacement.Name)
	}
}

// A node created under a later name of its slot says why on the document.
func TestANodeNamedAfterATakenNameIsAnnounced(t *testing.T) {
	moved := aNodeBuiltOnWorker1("worker-9")
	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	objects := append(workers("worker-1", "worker-2"), config, aCluster(nil), moved)
	r := reconcilerFor(t, objects...)

	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}

	recorder := r.Recorder.(*events.FakeRecorder)
	for {
		select {
		case event := <-recorder.Events:
			if strings.Contains(event, NodeNameTaken) {
				if !strings.Contains(event, moved.Name) || !strings.Contains(event, "worker-9") {
					t.Errorf("the event is %q, want the holder of the name and the worker it runs on", event)
				}
				return
			}
		default:
			t.Fatal("no event says why the node of worker-1 was not given the slot's first name")
		}
	}
}

// The names of one slot are distinct from each other and from every first name,
// and fit a label value, for inputs the limit cuts as for ones it does not.
func TestTheLaterNamesOfASlotAreValidAndDistinct(t *testing.T) {
	long := strings.Repeat("regional-cluster-name-", 3)
	for _, worker := range []string{"worker-1", "talos-worker-" + strings.Repeat("x", 60) + ".example.internal"} {
		for _, cluster := range []string{theCluster, long} {
			seen := map[string]string{}
			note := func(what, name string) {
				if len(name) > 63 {
					t.Errorf("%s is %q, %d bytes, over a label value's 63", what, name, len(name))
				}
				if other, taken := seen[name]; taken {
					t.Errorf("%s and %s are both %q", what, other, name)
				}
				seen[name] = what
			}
			for slot := int32(0); slot < 4; slot++ {
				for attempt := 0; attempt < nodeNameAttempts; attempt++ {
					note("slot "+string(rune('0'+slot))+" attempt "+string(rune('a'+attempt)),
						nodeNameAt(cluster, worker, slot, attempt))
				}
			}
			// A worker whose own name ends like a later name of another worker.
			note("the first name of worker "+worker+"-0-r1", nodeName(cluster, worker+"-0-r1", 0))
		}
	}
}
