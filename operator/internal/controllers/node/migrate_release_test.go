// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a Migrate that ends in Preparing leaves on its target
// (simplyblock-operator#1321).
//
// Talos lab, 2026-12-25: a Migrate aimed at a worker with no NVMe devices
// labeled it into the storage plane, and the agent pod the DaemonSet started
// there failed its init container in a loop. The operation was aborted, and the
// label and the pod stayed: nothing takes a label off a worker no node was
// ever on.
//
// The label a Migrate writes is marked on the worker, and the workload pass of
// the cluster takes it off once no node names the worker and no Migrate is
// aimed at it.

package node

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	atlaskube "github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aPreparedTarget is the target as a Migrate's Preparing leaves it: Ready,
// labeled into the cluster's storage plane, and marked as labeled by a Migrate.
func aPreparedTarget() *corev1.Node {
	target := aLabeledTarget()
	target.Annotations = map[string]string{AnnotationPreparedByMigrate: preparedFor(opsNamespace, opsCluster)}
	return target
}

// aLabeledTarget is a target that is in the storage plane for a reason no
// Migrate recorded: a node an earlier relocation left on it, or an
// administrator's preparation of it.
func aLabeledTarget() *corev1.Node {
	target := aWorker(opsTarget, true)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	return target
}

// aRelocationAbortedInPreparing is a Migrate at Preparing whose abort was asked.
func aRelocationAbortedInPreparing() *simplyblockv1alpha2.StorageNodeOps {
	ops := anAdvancingOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
	ops.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	ops.Spec.Abort = true
	return ops
}

func workerRead(t *testing.T, apiClient client.Client, worker string) *corev1.Node {
	t.Helper()
	var node corev1.Node
	if err := apiClient.Get(context.Background(), client.ObjectKey{Name: worker}, &node); err != nil {
		t.Fatalf("reading worker %s: %v", worker, err)
	}
	return &node
}

func carriesTheStoragePlane(t *testing.T, apiClient client.Client, worker string) bool {
	t.Helper()
	return workerRead(t, apiClient, worker).Labels[atlaskube.LabelStorageNodeSet] == opsCluster
}

func markedAsPrepared(t *testing.T, apiClient client.Client, worker string) bool {
	t.Helper()
	_, marked := workerRead(t, apiClient, worker).Annotations[AnnotationPreparedByMigrate]
	return marked
}

// released runs the part of the cluster's workload pass that releases prepared
// workers, and returns how many it still waits on.
func released(t *testing.T, r *StorageNodeOpsReconciler) int {
	t.Helper()
	waiting, err := r.Workload.ReleasePreparedWorkers(context.Background(), opsNamespace, opsCluster)
	if err != nil {
		t.Fatalf("ReleasePreparedWorkers: %v", err)
	}
	return waiting
}

// Regression: 2026-12-25, simplyblock-operator#1321.
func TestAnAbortInPreparingTakesTheTargetOutOfTheStoragePlane(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(), aPreparedTarget())
	lockedBy(t, apiClient, "a-relocation")

	if waiting := released(t, r); waiting != 1 || !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Fatalf("waiting = %d, labeled = %v: a target a running relocation prepares must stay",
			waiting, carriesTheStoragePlane(t, apiClient, opsTarget))
	}

	pass(t, r, "a-relocation")

	got := operationRead(t, apiClient, "a-relocation")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
		t.Fatalf("phase = %q (%s), want Aborted", got.Status.Phase, got.Status.Message)
	}
	if waiting := released(t, r); waiting != 0 {
		t.Errorf("waiting = %d after the only relocation ended", waiting)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the storage-plane label of a migration that never moved a node onto it")
	}
	if markedAsPrepared(t, apiClient, opsTarget) {
		t.Error("the target keeps the mark of a preparation that is over")
	}
}

// A Migrate that fails in Preparing leaves the target the same way.
func TestAFailureInPreparingTakesTheTargetOutOfTheStoragePlane(t *testing.T) {
	ops := aRelocationAbortedInPreparing()
	ops.Spec.Abort = false
	target := aPreparedTarget()
	// A target sharing its first label with the node's worker is refused in
	// Preparing, on every pass.
	target.Name = opsWorker + ".example.internal"
	ops.Spec.Migrate.TargetWorkerNode = target.Name
	r, apiClient := anOpsWorld(t, aControlPlane(), ops, target)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	got := operationRead(t, apiClient, "a-relocation")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed {
		t.Fatalf("phase = %q (%s), want Failed", got.Status.Phase, got.Status.Message)
	}
	released(t, r)
	if carriesTheStoragePlane(t, apiClient, target.Name) {
		t.Error("the target keeps the storage-plane label of a migration that failed before the move")
	}
}

// Deleting the operation is the other way out of it, and leaves the target
// the same way an abort does, once the object is gone.
func TestDeletingARelocationInPreparingTakesTheTargetOutOfTheStoragePlane(t *testing.T) {
	ops := aRelocationAbortedInPreparing()
	ops.Spec.Abort = false
	r, apiClient := anOpsWorld(t, aControlPlane(), ops, aPreparedTarget())
	lockedBy(t, apiClient, "a-relocation")
	if err := apiClient.Delete(context.Background(), ops); err != nil {
		t.Fatalf("deleting the operation: %v", err)
	}
	if waiting := released(t, r); waiting != 1 {
		t.Fatalf("waiting = %d: an operation that is still being unwound holds its target", waiting)
	}

	pass(t, r, "a-relocation")

	released(t, r)
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the storage-plane label of a migration that was deleted before the move")
	}
}

// The label is the cluster's and not the operation's. A worker a node of the
// cluster names keeps it, and loses the mark: the label is that node's now.
func TestATargetANodeOfTheClusterIsOnKeepsTheStoragePlane(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget(), aNodeOfTheClusterOn("a-peer", opsTarget))

	if waiting := released(t, r); waiting != 0 {
		t.Errorf("waiting = %d", waiting)
	}
	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the label was taken off a worker that hosts a node of the cluster")
	}
	if markedAsPrepared(t, apiClient, opsTarget) {
		t.Error("a worker that hosts a node is still marked as only prepared")
	}
}

// A node that is being removed still has its agent talked to.
func TestATargetANodeBeingDeletedIsOnKeepsTheStoragePlane(t *testing.T) {
	leaving := aNodeOfTheClusterOn("a-peer", opsTarget)
	leaving.Finalizers = []string{"test.simplyblock.io/held"}
	r, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget(), leaving)
	if err := apiClient.Delete(context.Background(), leaving); err != nil {
		t.Fatalf("deleting the node: %v", err)
	}

	released(t, r)

	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the label was taken off a worker whose node is still being removed")
	}
}

// A worker that was in the storage plane before the operation is there for a
// reason of its own. On OpenShift taking it out moves it to another
// machine-config pool and reboots it.
func TestALabelNoMigrateWroteIsLeftAlone(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(), aLabeledTarget())
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")
	released(t, r)

	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("a label no migration had written was taken off")
	}
}

// A worker another cluster's Migrate prepared is that cluster's pass's.
func TestAWorkerPreparedForAnotherClusterIsLeftAlone(t *testing.T) {
	target := aPreparedTarget()
	target.Annotations[AnnotationPreparedByMigrate] = preparedFor(opsNamespace, "another-cluster")
	r, apiClient := anOpsWorld(t, aControlPlane(), target)

	released(t, r)

	if !carriesTheStoragePlane(t, apiClient, opsTarget) || !markedAsPrepared(t, apiClient, opsTarget) {
		t.Error("the pass of one cluster released a worker prepared for another")
	}
}

// Preparing marks the label it writes, in the write that adds it, and marks
// nothing on a worker it found labeled.
func TestPreparingMarksTheTargetItLabels(t *testing.T) {
	prepare := func(t *testing.T, target *corev1.Node) client.Client {
		t.Helper()
		ops := anAdvancingOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
		ops.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
		r, apiClient := anOpsWorld(t, aControlPlane(), ops, target, aPerNodeConfig("MAX_SUBSYS_COUNT=10\n"))
		lockedBy(t, apiClient, "a-relocation")
		pass(t, r, "a-relocation")
		return apiClient
	}

	t.Run("an unlabeled target", func(t *testing.T) {
		apiClient := prepare(t, aWorker(opsTarget, true))
		if !carriesTheStoragePlane(t, apiClient, opsTarget) {
			t.Fatal("the target was not labeled")
		}
		if !markedAsPrepared(t, apiClient, opsTarget) {
			t.Error("the label the migration wrote is not marked as its own")
		}
	})

	t.Run("a target already in the storage plane", func(t *testing.T) {
		apiClient := prepare(t, aLabeledTarget())
		if markedAsPrepared(t, apiClient, opsTarget) {
			t.Error("the migration marked a label it found on the target")
		}
	})
}

// Regression: review of simplyblock-operator#1323. The mark is written with
// the label and by the write that adds it. Written first and on its own, a
// label write that then failed left a mark for a label somebody else wrote.
func TestALabelWriteThatFailsLeavesNoMark(t *testing.T) {
	funcs := interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object,
		opts ...client.UpdateOption) error {
		if _, worker := obj.(*corev1.Node); worker {
			return context.DeadlineExceeded
		}
		return c.Update(ctx, obj, opts...)
	}}
	r, apiClient := anOpsWorldWith(t, aControlPlane(), funcs, aWorker(opsTarget, true))

	if err := r.Workload.LabelTarget(context.Background(), opsNamespace, opsCluster, opsTarget); err == nil {
		t.Fatal("the label write did not fail")
	}
	if markedAsPrepared(t, apiClient, opsTarget) || carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("a failed label write left the worker marked or labeled")
	}
}

// From Relocating on a restart aimed at the target may be on its way: the mark
// goes when Preparing is through, and the label stays whatever follows.
func TestATargetPastItsPreparationIsNotReleased(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget())

	if _, err := r.Workload.KeepTarget(context.Background(), opsNamespace, opsCluster, opsTarget); err != nil {
		t.Fatalf("KeepTarget: %v", err)
	}
	released(t, r)

	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the label was taken off a target whose preparation was through")
	}
	if markedAsPrepared(t, apiClient, opsTarget) {
		t.Error("the mark stayed")
	}
}

// The enrollment of a worker for a node it hosts takes the mark off too.
func TestEnrollingAWorkerForItsNodeTakesTheMarkOff(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget(), aNodeOfTheClusterOn("a-peer", opsTarget))

	if err := r.Workload.LabelWorker(context.Background(), opsNamespace, opsCluster, opsTarget); err != nil {
		t.Fatalf("LabelWorker: %v", err)
	}

	if markedAsPrepared(t, apiClient, opsTarget) || !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("a worker enrolled for its node is still marked as only prepared, or lost its label")
	}
}

// anotherRelocationPreparing is a second Migrate in Preparing, moving its own
// node of the cluster onto the same target and holding that node's lock.
func anotherRelocationPreparing(name string) (*simplyblockv1alpha2.StorageNodeOps, *simplyblockv1alpha2.StorageNode) {
	moved := aNodeOfTheClusterOn("the-node-of-"+name, "worker-9")
	moved.Status.ActiveOpsRef = name
	other := anAdvancingOperation(name, simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
	other.Spec.NodeRef = moved.Name
	other.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	return other, moved
}

// abortAsked sets spec.abort on a stored operation.
func abortAsked(t *testing.T, apiClient client.Client, name string) {
	t.Helper()
	ops := operationRead(t, apiClient, name)
	ops.Spec.Abort = true
	if err := apiClient.Update(context.Background(), ops); err != nil {
		t.Fatalf("asking for the abort of %s: %v", name, err)
	}
}

// Two relocations can be aimed at one worker with two slots. The one still
// running waits on the agent pod the label starts, and the label goes when the
// last of them has ended in Preparing.
func TestTheLastOfTwoRelocationsToEndInPreparingReleasesTheTarget(t *testing.T) {
	other, moved := anotherRelocationPreparing("another-relocation")
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(),
		aPreparedTarget(), moved, other)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if waiting := released(t, r); waiting != 1 || !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Fatal("the label was taken off a worker another running relocation is preparing")
	}

	abortAsked(t, apiClient, "another-relocation")
	pass(t, r, "another-relocation")

	if waiting := released(t, r); waiting != 0 {
		t.Errorf("waiting = %d after both ended", waiting)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the label after the last relocation aimed at it ended in Preparing")
	}
}

// Regression: review of simplyblock-operator#1323. Two Migrates aimed at one
// worker ended in Preparing together, on two of the reconciler's workers. Each
// decided at its own end what became of the label: the first found the second
// running and handed the label to it, while the second, already past the look
// at its own record, took nothing off. The worker kept the label and the
// failing agent pod. Here the second ends inside the first one's last pass,
// and the label goes whichever of them ends first.
func TestTwoRelocationsEndingInPreparingTogetherReleaseTheTarget(t *testing.T) {
	other, moved := anotherRelocationPreparing("another-relocation")
	other.Spec.Abort = true
	var r *StorageNodeOpsReconciler
	raced := false
	meanwhile := func(obj client.Object) {
		if ops, ok := obj.(*simplyblockv1alpha2.StorageNodeOps); ok && ops.Name == "a-relocation" && !raced {
			raced = true
			pass(t, r, "another-relocation")
			released(t, r)
		}
	}
	funcs := interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string,
			obj client.Object, opts ...client.SubResourceUpdateOption) error {
			meanwhile(obj)
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string,
			obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			meanwhile(obj)
			return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		},
	}
	var apiClient client.Client
	r, apiClient = anOpsWorldWith(t, aControlPlane(), funcs, aRelocationAbortedInPreparing(),
		aPreparedTarget(), moved, other)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if !raced {
		t.Fatal("the second relocation did not end inside the first one's pass")
	}
	for _, name := range []string{"a-relocation", "another-relocation"} {
		if got := operationRead(t, apiClient, name).Status.Phase; got != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
			t.Fatalf("%s: phase = %q, want Aborted", name, got)
		}
	}
	if waiting := released(t, r); waiting != 0 {
		t.Errorf("waiting = %d after both ended", waiting)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the label after both relocations ended in Preparing")
	}
}

// A relocation still queued is aimed at the worker as well, and would only
// label it again. The label stays until it has ended or is gone, either of
// which wakes the pass.
func TestAQueuedRelocationAimedAtTheTargetKeepsTheLabelUntilItIsGone(t *testing.T) {
	queued := anOperation("a-queued-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate)
	moved := aNodeOfTheClusterOn("another-node", "worker-9")
	queued.Spec.NodeRef = moved.Name
	queued.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	r, apiClient := anOpsWorld(t, aControlPlane(), aPreparedTarget(), moved, queued)

	if waiting := released(t, r); waiting != 1 || !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Fatal("the label was taken off a worker a queued relocation is aimed at")
	}

	if err := apiClient.Delete(context.Background(), queued); err != nil {
		t.Fatalf("deleting the queued relocation: %v", err)
	}
	released(t, r)

	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the label after the last relocation aimed at it is gone")
	}
}

// The decision is made on what the API server has, where the pass can ask it:
// the operation that ended is what woke the pass, and the cache may still hold
// it as running.
func TestTheReleaseAsksTheAPIServerAndNotTheCache(t *testing.T) {
	ended := aRelocationAbortedInPreparing()
	r, apiClient := anOpsWorld(t, aControlPlane(), ended, aPreparedTarget())
	lockedBy(t, apiClient, "a-relocation")
	pass(t, r, "a-relocation")

	// The cache: the operation as it was before it ended.
	behind := interceptor.NewClient(apiClient.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if operations, ok := list.(*simplyblockv1alpha2.StorageNodeOpsList); ok {
				for i := range operations.Items {
					operations.Items[i].Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseRunning
				}
			}
			return nil
		},
	})
	workload := &Workload{Client: behind, Uncached: apiClient}

	waiting, err := workload.ReleasePreparedWorkers(context.Background(), opsNamespace, opsCluster)
	if err != nil || waiting != 0 {
		t.Fatalf("waiting = %d, err = %v", waiting, err)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the release went by the cache, which still held the operation as running")
	}
}

// Regression: review of simplyblock-operator#1323. A Migrate whose node has
// been deleted led to no cluster, so nothing released the worker it prepared.
func TestAMigrationWhoseNodeIsGoneWakesTheClustersOfItsNamespace(t *testing.T) {
	r, _ := aMigrationWorld(t)
	orphan := aMigrateToTheTarget("move-it")
	orphan.Spec.NodeRef = "a-node-that-is-gone"

	woken := r.clusterOfOperation(context.Background(), orphan)

	if len(woken) != 1 || woken[0].Name != opsCluster || woken[0].Namespace != opsNamespace {
		t.Errorf("the migration woke %v, want the cluster of its namespace", woken)
	}
}
