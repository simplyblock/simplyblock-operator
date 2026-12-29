// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The second review of simplyblock-operator#1323: where the mark of a Migrate's
// preparation and the release that goes by it went by a copy that was behind,
// by another cluster's objects, or at the wrong moment.

package node

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	atlaskube "github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aCacheBehind is a client that answers reads of the workers as cached does,
// and passes everything else to apiClient.
func aCacheBehind(apiClient client.Client, cached func(*corev1.Node)) client.Client {
	return interceptor.NewClient(apiClient.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if worker, ok := obj.(*corev1.Node); ok {
				cached(worker)
			}
			return nil
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if workers, ok := list.(*corev1.NodeList); ok {
				for i := range workers.Items {
					cached(&workers.Items[i])
				}
			}
			return nil
		},
	})
}

func unmarkedInTheCache(worker *corev1.Node) {
	delete(worker.Annotations, AnnotationPreparedByMigrate)
}

func stillPreparedInTheCache(worker *corev1.Node) {
	if worker.Name != opsTarget {
		return
	}
	worker.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	worker.Annotations = map[string]string{AnnotationPreparedByMigrate: preparedFor(opsNamespace, opsCluster)}
}

// Finding 1. The step is Preparing until its advance is stored, and Preparing
// runs again when that write is refused or the operator restarts. With the
// mark gone at the end of the first run, the second found the label, marked
// nothing, and a Migrate that then ended in Preparing left the label behind.
func TestPreparingThatIsThroughKeepsTheMark(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget(), aPerNodeConfig("PCI_ALLOWED=''\n"),
		aReadyStoragePod(opsTarget), aPublishedName(opsTarget))

	done, err := performing(t, r, aRelocation(), stepPreparing)
	if err != nil || !done {
		t.Fatalf("preparing: done = %v, err = %v", done, err)
	}
	if !markedAsPrepared(t, apiClient) {
		t.Error("the mark went while the step was still Preparing")
	}
}

// The mark goes where the restart is about to be made.
func TestRelocatingTakesTheMarkOffBeforeItsRestart(t *testing.T) {
	api := aControlPlane().onTheWorkerItWasOn()
	r, apiClient := anOpsWorld(t, api, aPreparedTarget())

	if _, err := performing(t, r, aRelocation(), stepRelocating); err != nil {
		t.Fatalf("relocating: %v", err)
	}
	if len(api.restarts) != 1 {
		t.Fatalf("%d restarts were issued, want one", len(api.restarts))
	}
	if markedAsPrepared(t, apiClient) || !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("a target a restart is aimed at is still marked as only prepared, or lost its label")
	}
}

// Finding 2. A Migrate created while the release pass was removing the label
// saw the worker labeled and marked in its cache, wrote nothing, found the pod
// that was about to go still Ready, and went on to restart the node there.
func TestPreparingIsNotThroughOnATargetTheAPIServerHasUnlabeled(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), aPerNodeConfig("PCI_ALLOWED=''\n"),
		aReadyStoragePod(opsTarget), aPublishedName(opsTarget))
	r.Workload = &Workload{Client: aCacheBehind(apiClient, stillPreparedInTheCache), Uncached: apiClient}

	done, err := performing(t, r, aRelocation(), stepPreparing)
	if done {
		t.Errorf("Preparing was through (err = %v) on a worker the release had just taken out of the storage plane", err)
	}
}

// And should the label go after Preparing, the restart is not made at a
// worker without it: the label is put back and the step waits a pass.
func TestRelocatingDoesNotRestartOntoATargetThatLostItsLabel(t *testing.T) {
	api := aControlPlane().onTheWorkerItWasOn()
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))
	r.Workload = &Workload{Client: aCacheBehind(apiClient, stillPreparedInTheCache), Uncached: apiClient}

	done, _ := performing(t, r, aRelocation(), stepRelocating)

	if done || len(api.restarts) != 0 {
		t.Fatalf("done = %v, %d restarts: the node was restarted onto a worker outside the storage plane",
			done, len(api.restarts))
	}
	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the label was not put back")
	}
	if !markedAsPrepared(t, apiClient) {
		t.Error("a label put back ahead of the restart is not marked: nothing removes it if the Migrate ends here")
	}
}

// Third review of simplyblock-operator#1323. The label Relocating put back was
// not marked, so a Migrate that ended before its restart left it on the worker,
// which is simplyblock-operator#1321 again.
func TestATargetLabeledAgainInRelocatingIsReleasedWhenTheMigrateEndsThere(t *testing.T) {
	api := aControlPlane().onTheWorkerItWasOn()
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))
	r.Workload = &Workload{Client: aCacheBehind(apiClient, stillPreparedInTheCache), Uncached: apiClient}

	if done, _ := performing(t, r, aRelocation(), stepRelocating); done {
		t.Fatal("the restart was made onto a worker outside the storage plane")
	}
	// The Migrate ends here: no operation is aimed at the worker any more.
	if err := apiClient.Delete(context.Background(), aRelocation()); err != nil {
		t.Fatalf("deleting the relocation: %v", err)
	}
	r.Workload = &Workload{Client: apiClient, Uncached: apiClient}
	if waiting := released(t, r); waiting != 0 {
		t.Fatalf("the release waits on %d workers with no Migrate left", waiting)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the label Relocating put back stayed on a worker no node came to")
	}
}

// Third review of simplyblock-operator#1323. A node found online on the target
// ends Relocating before the mark is taken off. Its object still names the
// worker it left, so a Migrate that then failed had the label released from
// under the running node.
func TestANodeAlreadyOnlineOnTheTargetTakesTheMarkOff(t *testing.T) {
	api := aControlPlane()
	r, apiClient := anOpsWorld(t, api, aPreparedTarget())

	done, err := performing(t, r, aRelocation(), stepRelocating)

	if err != nil || !done || len(api.restarts) != 0 {
		t.Fatalf("done = %v, err = %v, %d restarts, want the step finished with no restart",
			done, err, len(api.restarts))
	}
	if markedAsPrepared(t, apiClient) || !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the worker a node runs on is still marked as only prepared, or lost its label")
	}
}

// Finding 3. The marked workers were taken from the cache. With the mark not
// in it yet, the pass found nothing, did not look again, and no event of a
// worker woke it. The mark arriving in the cache wakes the pass of the cluster
// it names now, and the marked workers found when the operator starts do too.
func TestAMarkArrivingInTheCacheWakesTheClustersPass(t *testing.T) {
	wakes := markedAsPreparedNow()
	unmarked, marked := aLabeledTarget(), aPreparedTarget()

	if !wakes.Update(event.UpdateEvent{ObjectOld: unmarked, ObjectNew: marked}) {
		t.Error("a mark that was just written did not wake the pass")
	}
	if !wakes.Create(event.CreateEvent{Object: marked}) {
		t.Error("a worker found marked when the operator started did not wake the pass")
	}

	woken := clusterPreparedFor(context.Background(), marked)
	if len(woken) != 1 || woken[0].Namespace != opsNamespace || woken[0].Name != opsCluster {
		t.Errorf("the mark woke %v, want the cluster it names", woken)
	}
}

// The release finds the marked workers among those the cache shows labeled. A
// worker whose label was removed and whose mark stayed (the release of the
// worker a node left, or a label removed by hand) is labeled again under the
// same mark, and that write woke no pass: a Migrate that ended before it
// reached the cache left the worker labeled until something else happened.
func TestALabelArrivingOnAMarkedWorkerWakesTheClustersPass(t *testing.T) {
	wakes := markedAsPreparedNow()
	unlabeled, labeled := aPreparedTarget(), aPreparedTarget()
	unlabeled.Labels = nil

	if !wakes.Update(event.UpdateEvent{ObjectOld: unlabeled, ObjectNew: labeled}) {
		t.Error("a marked worker that was just labeled did not wake the pass")
	}
}

// Every kubelet rewrites its Node every few minutes, and none of that is a
// reason to run the pass: only the mark being written is.
func TestAWorkerChangingWithoutANewMarkWakesNoPass(t *testing.T) {
	wakes := markedAsPreparedNow()
	unmarked, marked := aLabeledTarget(), aPreparedTarget()

	for name, woke := range map[string]bool{
		"a marked worker whose status changed": wakes.Update(event.UpdateEvent{ObjectOld: marked, ObjectNew: marked}),
		"a worker without a mark":              wakes.Update(event.UpdateEvent{ObjectOld: unmarked, ObjectNew: unmarked}),
		"a worker whose mark was removed":      wakes.Update(event.UpdateEvent{ObjectOld: marked, ObjectNew: unmarked}),
		"an unmarked worker that appears":      wakes.Create(event.CreateEvent{Object: unmarked}),
		"a marked worker that is deleted":      wakes.Delete(event.DeleteEvent{Object: marked}),
	} {
		if woke {
			t.Errorf("%s woke the pass", name)
		}
	}
	if woken := clusterPreparedFor(context.Background(), unmarked); len(woken) != 0 {
		t.Errorf("a worker without a mark was mapped to %v", woken)
	}
}

// The release it wakes still decides on the API server's worker: a mark the
// cache shows after it went is not acted on.
func TestAMarkOnlyTheCacheStillShowsReleasesNothing(t *testing.T) {
	_, apiClient := anOpsWorld(t, aControlPlane(), aLabeledTarget())
	workload := &Workload{Client: aCacheBehind(apiClient, stillPreparedInTheCache), Uncached: apiClient}

	if _, err := workload.ReleasePreparedWorkers(context.Background(), opsNamespace, opsCluster); err != nil {
		t.Fatalf("ReleasePreparedWorkers: %v", err)
	}
	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the release went by a mark only the cache still showed")
	}
}

// Finding 4. The mark was looked for in the cache, and one not there yet was
// left on the worker: a Migrate that then failed in Relocating had the label
// taken from under the restart it had made.
func TestTheMarkIsTakenOffTheWorkerAsTheAPIServerHasIt(t *testing.T) {
	_, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget())
	workload := &Workload{Client: aCacheBehind(apiClient, unmarkedInTheCache), Uncached: apiClient}

	kept, err := workload.KeepTarget(context.Background(), opsNamespace, opsCluster, opsTarget)
	if err != nil || !kept {
		t.Fatalf("KeepTarget: kept = %v, err = %v", kept, err)
	}
	if markedAsPrepared(t, apiClient) {
		t.Error("the mark stayed on the worker because the cache did not show it")
	}
}

// Finding 5. A worker in another cluster's storage plane was marked like one
// in none, and the release then took the label off: it ended in neither.
func TestATargetLabeledForAnotherClusterIsNotMarked(t *testing.T) {
	target := aWorker(opsTarget, true)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsOtherCluster}
	r, apiClient := anOpsWorld(t, aControlPlane(), target)

	if err := r.Workload.LabelTarget(context.Background(), opsNamespace, opsCluster, opsTarget); err != nil {
		t.Fatalf("LabelTarget: %v", err)
	}
	if markedAsPrepared(t, apiClient) {
		t.Error("a label that replaced another cluster's is marked as one the release may remove")
	}
}

// Finding 6. Every unfinished Migrate of the namespace aimed at a worker of
// that name held the label, another cluster's included.
func TestAnotherClustersRelocationDoesNotHoldTheLabel(t *testing.T) {
	theirs := aNodeOfTheClusterOn("their-node", "worker-9")
	theirs.Spec.ClusterRef = opsOtherCluster
	queued := anOperation("their-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate)
	queued.Spec.NodeRef = theirs.Name
	queued.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	r, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget(), theirs, queued)

	if waiting := released(t, r); waiting != 0 {
		t.Errorf("waiting = %d on a relocation of another cluster's node", waiting)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("another cluster's relocation held this cluster's label on the worker")
	}
}

// A Migrate whose node is gone belongs to no cluster that can be named. It
// holds the label for each of them until it has ended, which its reconciler
// sees to, and its end wakes the pass of each.
func TestARelocationWhoseNodeIsGoneHoldsTheLabelUntilItHasEnded(t *testing.T) {
	orphan := anOperation("an-orphan", simplyblockv1alpha2.StorageNodeOpsActionMigrate)
	orphan.Spec.NodeRef = "a-node-that-is-gone"
	orphan.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	r, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget(), orphan)

	if waiting := released(t, r); waiting != 1 || !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Fatalf("waiting = %d: an unfinished relocation that names no node must hold the label", waiting)
	}
}

// Finding 7. The release ran last in the pass and only when every step before
// it had gone through: anything else that failed there, or a pass that had
// nothing to build yet, kept a prepared worker labeled.
func TestAWorkloadPassThatBuildsNothingStillReleasesAPreparedWorker(t *testing.T) {
	// The cluster has recorded no workload names, so the pass builds nothing.
	r, apiClient := aMigrationWorld(t)
	r.Workload = &Workload{Client: apiClient}
	target := workerRead(t, apiClient, opsTarget)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	target.Annotations = map[string]string{AnnotationPreparedByMigrate: preparedFor(opsNamespace, opsCluster)}
	if err := apiClient.Update(context.Background(), target); err != nil {
		t.Fatalf("preparing the target: %v", err)
	}

	// Whatever the pass itself answers.
	_, _ = r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: opsNamespace, Name: opsCluster}})

	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("a pass that ended early left the prepared worker labeled")
	}
}
