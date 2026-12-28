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

package node

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlaskube "github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aPreparedTarget is the target as Preparing leaves it: Ready and labeled into
// the cluster's storage plane.
func aPreparedTarget() *corev1.Node {
	target := aWorker(opsTarget, true)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	return target
}

// aRelocationAbortedInPreparing is a Migrate at Preparing whose abort was asked.
func aRelocationAbortedInPreparing() *simplyblockv1alpha2.StorageNodeOps {
	ops := anAdvancingOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
	ops.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	ops.Spec.Abort = true
	ops.Annotations = map[string]string{AnnotationLabeledTarget: opsTarget}
	return ops
}

func carriesTheStoragePlane(t *testing.T, apiClient client.Client, worker string) bool {
	t.Helper()
	var node corev1.Node
	if err := apiClient.Get(context.Background(), client.ObjectKey{Name: worker}, &node); err != nil {
		t.Fatalf("reading worker %s: %v", worker, err)
	}
	return node.Labels[atlaskube.LabelStorageNodeSet] == opsCluster
}

// Regression: 2026-12-25, simplyblock-operator#1321.
func TestAnAbortInPreparingTakesTheTargetOutOfTheStoragePlane(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(), aPreparedTarget())
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	got := operationRead(t, apiClient, "a-relocation")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
		t.Fatalf("phase = %q (%s), want Aborted", got.Status.Phase, got.Status.Message)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the storage-plane label of a migration that never moved a node onto it")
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
	ops.Annotations[AnnotationLabeledTarget] = target.Name
	r, apiClient := anOpsWorld(t, aControlPlane(), ops, target)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	got := operationRead(t, apiClient, "a-relocation")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed {
		t.Fatalf("phase = %q (%s), want Failed", got.Status.Phase, got.Status.Message)
	}
	if carriesTheStoragePlane(t, apiClient, target.Name) {
		t.Error("the target keeps the storage-plane label of a migration that failed before the move")
	}
}

// The label is the cluster's and not the operation's. A worker a node of the
// cluster names keeps it, whatever the operation that was aimed there did.
func TestATargetANodeOfTheClusterIsOnKeepsTheStoragePlane(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(),
		aPreparedTarget(), aNodeOfTheClusterOn("a-peer", opsTarget))
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the label was taken off a worker that hosts a node of the cluster")
	}
}

// Two relocations can be aimed at one worker with two slots. The one still
// running labeled it too, and its agent pod is the one it waits on.
func TestATargetAnotherRunningRelocationIsAimedAtKeepsTheStoragePlane(t *testing.T) {
	other := anAdvancingOperation("another-relocation",
		simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
	other.Finalizers = nil
	moved := aNodeOfTheClusterOn("another-node", "worker-9")
	other.Spec.NodeRef = moved.Name
	other.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(),
		aPreparedTarget(), moved, other)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the label was taken off a worker another running relocation is preparing")
	}
}

// A relocation still queued has labeled nothing, and one that never starts
// would take nothing off. The label goes with the operation that wrote it.
func TestAQueuedRelocationAimedAtTheTargetDoesNotKeepTheLabel(t *testing.T) {
	queued := anOperation("a-queued-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate)
	moved := aNodeOfTheClusterOn("another-node", "worker-9")
	queued.Spec.NodeRef = moved.Name
	queued.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(),
		aPreparedTarget(), moved, queued)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the label was left for a relocation that has not started and has labeled nothing")
	}
}

// A worker that was in the storage plane before the operation is there for a
// reason of its own: a node an earlier relocation left on it that its object
// does not name yet, or a worker prepared ahead of a node add. On OpenShift
// taking it out moves it to another machine-config pool and reboots it.
func TestALabelTheOperationDidNotWriteIsLeftAlone(t *testing.T) {
	ops := aRelocationAbortedInPreparing()
	ops.Annotations = nil
	r, apiClient := anOpsWorld(t, aControlPlane(), ops, aPreparedTarget())
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the operation took off a label it had not written")
	}
}

// The operation says the label is its own before it writes it, and says
// nothing about a label it found.
func TestPreparingMarksTheTargetItLabels(t *testing.T) {
	t.Run("an unlabeled target", func(t *testing.T) {
		ops := anAdvancingOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
		ops.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
		r, apiClient := anOpsWorld(t, aControlPlane(), ops, aWorker(opsTarget, true), aPerNodeConfig("MAX_SUBSYS_COUNT=10\n"))
		lockedBy(t, apiClient, "a-relocation")

		pass(t, r, "a-relocation")

		if got := operationRead(t, apiClient, "a-relocation").Annotations[AnnotationLabeledTarget]; got != opsTarget {
			t.Errorf("the operation names %q as the target it labeled, want %s", got, opsTarget)
		}
		if !carriesTheStoragePlane(t, apiClient, opsTarget) {
			t.Error("the target was not labeled")
		}
	})

	t.Run("a target already in the storage plane", func(t *testing.T) {
		ops := anAdvancingOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
		ops.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
		r, apiClient := anOpsWorld(t, aControlPlane(), ops, aPreparedTarget(), aPerNodeConfig("MAX_SUBSYS_COUNT=10\n"))
		lockedBy(t, apiClient, "a-relocation")

		pass(t, r, "a-relocation")

		if got, marked := operationRead(t, apiClient, "a-relocation").Annotations[AnnotationLabeledTarget]; marked {
			t.Errorf("the operation claims the label of %q, which it found there", got)
		}
	})
}

// Deleting the operation is the other way out of it, and leaves the target
// the same way an abort does.
func TestDeletingARelocationInPreparingTakesTheTargetOutOfTheStoragePlane(t *testing.T) {
	ops := aRelocationAbortedInPreparing()
	ops.Spec.Abort = false
	r, apiClient := anOpsWorld(t, aControlPlane(), ops, aPreparedTarget())
	lockedBy(t, apiClient, "a-relocation")
	if err := apiClient.Delete(context.Background(), ops); err != nil {
		t.Fatalf("deleting the operation: %v", err)
	}

	pass(t, r, "a-relocation")

	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the storage-plane label of a migration that was deleted before the move")
	}
}

// anotherRelocationPreparing is a second Migrate in Preparing, moving its own
// node of the cluster onto the same target and holding that node's lock. It
// found the target labeled, so it carries no mark of its own.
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

// Regression: review of simplyblock-operator#1323. Two Migrates aimed at one
// worker: the first labeled it and said so on itself, the second found the
// label and said nothing. The first ended in Preparing and kept the label for
// the second. The second ended in Preparing too, carried no mark, and took
// nothing off, so the worker kept the label and its agent pod for good.
func TestTheLastOfTwoRelocationsToEndInPreparingReleasesTheTarget(t *testing.T) {
	other, moved := anotherRelocationPreparing("another-relocation")
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(),
		aPreparedTarget(), moved, other)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Fatal("the label was taken off a worker another running relocation is preparing")
	}

	abortAsked(t, apiClient, "another-relocation")
	pass(t, r, "another-relocation")

	got := operationRead(t, apiClient, "another-relocation")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseAborted {
		t.Fatalf("phase = %q (%s), want Aborted", got.Status.Phase, got.Status.Message)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the label after the last relocation aimed at it ended in Preparing")
	}
}

// A label neither operation wrote is handed to nobody. The worker was in the
// storage plane before both, and stays there after both.
func TestALabelNoRelocationWroteIsNotHandedOn(t *testing.T) {
	ops := aRelocationAbortedInPreparing()
	ops.Annotations = nil
	other, moved := anotherRelocationPreparing("another-relocation")
	r, apiClient := anOpsWorld(t, aControlPlane(), ops, aPreparedTarget(), moved, other)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if mark := operationRead(t, apiClient, "another-relocation").Annotations[AnnotationLabeledTarget]; mark != "" {
		t.Errorf("the surviving relocation was told it labeled %s, which was labeled before either began", mark)
	}

	abortAsked(t, apiClient, "another-relocation")
	pass(t, r, "another-relocation")

	if !carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("a label no relocation had written was taken off when the last one ended")
	}
}

// With several relocations left, one of them is told, and always the same
// one: the one that started first, and by name among those that started
// together.
func TestTheLabelIsHandedToTheRelocationThatStartedFirst(t *testing.T) {
	began := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	later := metav1.NewTime(began.Add(time.Minute))
	first, firstNode := anotherRelocationPreparing("the-first")
	first.Status.StartedAt = &began
	second, secondNode := anotherRelocationPreparing("a-second")
	second.Status.StartedAt = &later
	twin, twinNode := anotherRelocationPreparing("the-first-twin")
	twin.Status.StartedAt = &began
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(), aPreparedTarget(),
		firstNode, first, secondNode, second, twinNode, twin)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	for name, want := range map[string]string{"the-first": opsTarget, "a-second": "", "the-first-twin": ""} {
		if mark := operationRead(t, apiClient, name).Annotations[AnnotationLabeledTarget]; mark != want {
			t.Errorf("relocation %s: mark = %q, want %q", name, mark, want)
		}
	}
}

// A relocation that is being deleted is ending as well. It may have looked for
// its mark already, and one handed to it now would release nothing: the label
// is taken off by the operation that still holds the mark.
func TestTheLabelIsNotHandedToARelocationThatIsBeingDeleted(t *testing.T) {
	other, moved := anotherRelocationPreparing("another-relocation")
	now := metav1.Now()
	other.DeletionTimestamp = &now
	other.Finalizers = []string{"test.simplyblock.io/held"}
	r, apiClient := anOpsWorld(t, aControlPlane(), aRelocationAbortedInPreparing(),
		aPreparedTarget(), moved, other)
	lockedBy(t, apiClient, "a-relocation")

	pass(t, r, "a-relocation")

	if mark := operationRead(t, apiClient, "another-relocation").Annotations[AnnotationLabeledTarget]; mark != "" {
		t.Errorf("a relocation that is being deleted was handed the label of %s", mark)
	}
	if carriesTheStoragePlane(t, apiClient, opsTarget) {
		t.Error("the target keeps the label, and no operation is left that would take it off")
	}
}
