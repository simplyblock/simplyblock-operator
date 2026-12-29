// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether a finished deployment activates the cluster it built.
//
// The document knows what it created: status.nodeRefs names every StorageNode
// the expansion made, so it knows exactly how many have to come online before
// the cluster is whole. A deployment that stops at "the objects exist" leaves a
// cluster that serves nothing and an administrator holding a document that says
// Expanded, with no indication that one more thing is required of them.
//
// So the expansion waits for the nodes it created and then asks for the
// activation itself. The request is a StorageClusterOps like any other, raised
// by name so that re-entering the step finds the one it raised rather than
// asking twice.

package deployment

import (
	"context"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// anExpandedDocument is a document whose nodes have been created, with the node
// objects in the phase given.
func anExpandedDocument(
	t *testing.T, phase simplyblockv1alpha2.StorageNodePhase,
) (*simplyblockv1alpha2.ClusterDeploymentConfig, *ClusterDeploymentConfigReconciler) {
	t.Helper()

	config := aDocument(nil)
	config.Status.ClusterRef = theCluster
	names := []string{theCluster + "-worker-1-0", theCluster + "-worker-2-0"}
	config.Status.NodeRefs = names

	objects := append(workers("worker-1", "worker-2"), config, aCluster(nil))
	for _, name := range names {
		node := &simplyblockv1alpha2.StorageNode{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: theNamespace},
			Spec:       simplyblockv1alpha2.StorageNodeSpec{ClusterRef: theCluster},
		}
		node.Status.Phase = phase
		objects = append(objects, node)
	}
	return config, reconcilerFor(t, objects...)
}

// Every node online is the deployment finished, so the activation is asked for.
func TestTheDeploymentActivatesOnceItsNodesAreOnline(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if !done {
		t.Error("the step did not finish with every node online")
	}

	var ops simplyblockv1alpha2.StorageClusterOpsList
	if err := r.List(context.Background(), &ops); err != nil {
		t.Fatalf("listing the operations: %v", err)
	}
	if len(ops.Items) != 1 {
		t.Fatalf("raised %d operations, want the one activation", len(ops.Items))
	}
	if got := ops.Items[0].Spec.Action; got != simplyblockv1alpha2.StorageClusterOpsActionActivate {
		t.Errorf("raised a %q operation", got)
	}
	if got := ops.Items[0].Spec.ClusterRef; got != theCluster {
		t.Errorf("the operation names cluster %q", got)
	}
}

// A node still provisioning is a deployment that is not finished, so nothing is
// asked for yet.
func TestTheDeploymentWaitsWhileANodeIsStillComingUp(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if done {
		t.Error("the step finished while a node was still provisioning")
	}

	var ops simplyblockv1alpha2.StorageClusterOpsList
	if err := r.List(context.Background(), &ops); err != nil {
		t.Fatalf("listing the operations: %v", err)
	}
	if len(ops.Items) != 0 {
		t.Errorf("raised %d operations before the nodes were up", len(ops.Items))
	}
}

// Regression: 2026-12-16 — a node is Online before the control plane has
// finished adding it, and an activation asked for in that tail lost the roles
// it assigned. Every node online with a node add still running is a deployment
// that is not finished.
func TestTheDeploymentWaitsWhileANodeAddIsStillRunning(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{"new", "running", "suspended"} {
		t.Run(status, func(t *testing.T) {
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			withClusterTasks(t, r,
				simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: status})

			done, err := r.activateCluster(ctx, config)
			if err != nil {
				t.Fatalf("activate: %v", err)
			}
			if done {
				t.Error("the step finished while a node add was still in flight")
			}
			var ops simplyblockv1alpha2.StorageClusterOpsList
			if err := r.List(ctx, &ops, client.InNamespace(theNamespace)); err != nil {
				t.Fatalf("listing the operations: %v", err)
			}
			if len(ops.Items) != 0 {
				t.Errorf("raised %d operations beside a node add", len(ops.Items))
			}
			if !emitted(r, AwaitingNodeAdds) {
				t.Error("a document waiting on a node add emitted no AwaitingNodeAdds")
			}

			// The add finishes and leaves the window.
			withClusterTasks(t, r)
			done, err = r.activateCluster(ctx, config)
			if err != nil {
				t.Fatalf("activate once the add is over: %v", err)
			}
			if !done {
				t.Error("the step did not finish once the node add was over")
			}
			if err := r.List(ctx, &ops, client.InNamespace(theNamespace)); err != nil {
				t.Fatalf("listing the operations: %v", err)
			}
			if len(ops.Items) != 1 {
				t.Errorf("raised %d operations once the add was over, want the one activation", len(ops.Items))
			}
		})
	}
}

// The window also holds the cluster's other work, and a task of another type
// running beside the deployment does not hold the activation. A node add that
// is over leaves the window, which TestTheDeploymentWaitsWhileANodeAddIsStillRunning
// covers.
func TestATaskOfAnotherTypeDoesNotHoldTheActivation(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	withClusterTasks(t, r,
		simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: "device_migration", Status: "running"})

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if !done {
		t.Error("the step was held by a task that is not a node add")
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d activations asked for beside a task of another type, want one", n)
	}
}

// A node add the control plane never finishes is not a wait anybody bounds, so
// it runs out the step's deadline like a node that stopped short of Online. The
// failed document still owes the activation, and asks for it once the add is
// over (activateLate).
func TestANodeAddThatNeverFinishesRunsOutTheActivationDeadline(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	withClusterTasks(t, r,
		simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: "suspended"})
	config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))

	if _, err := r.expand(ctx, config); err != nil {
		t.Fatalf("expand: %v", err)
	}
	if got := reread(t, r, config); got.Status.Phase != simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed {
		t.Fatalf("phase = %q; want Failed, or the document waits for good on an add nothing is finishing",
			got.Status.Phase)
	}

	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile with the add still in flight: %v", err)
	}
	if n := activationsAsked(t, r); n != 0 {
		t.Errorf("%d activations asked for late beside a node add", n)
	}

	withClusterTasks(t, r)
	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile once the add is over: %v", err)
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d activations asked for once the add was over, want one", n)
	}
	if got := reread(t, r, config).Status.Phase; got != simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded {
		t.Errorf("phase = %q, want Expanded", got)
	}
}

// withClusterTasks publishes a task window on the document's cluster.
func withClusterTasks(
	t *testing.T, r *ClusterDeploymentConfigReconciler, tasks ...simplyblockv1alpha2.ClusterTask,
) {
	t.Helper()
	ctx := context.Background()
	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: theNamespace, Name: theCluster}
	if err := r.Get(ctx, key, &cluster); err != nil {
		t.Fatalf("reading the cluster: %v", err)
	}
	cluster.Status.Tasks = tasks
	if err := r.Status().Update(ctx, &cluster); err != nil {
		t.Fatalf("publishing the task window: %v", err)
	}
}

// Re-entering the step finds the operation it raised rather than raising a
// second one, which is what makes the step safe to repeat.
func TestTheActivationIsAskedForOnce(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)

	for range 3 {
		if _, err := r.activateCluster(context.Background(), config); err != nil {
			t.Fatalf("activate: %v", err)
		}
	}

	var ops simplyblockv1alpha2.StorageClusterOpsList
	if err := r.List(context.Background(), &ops, client.InNamespace(theNamespace)); err != nil {
		t.Fatalf("listing the operations: %v", err)
	}
	if len(ops.Items) != 1 {
		t.Errorf("three passes raised %d operations", len(ops.Items))
	}
}

// An activation already asked for is the step done, whatever the nodes do
// afterward. A node that leaves Online after the request, or a node add that
// starts after it, does not take the step back and raises nothing new.
//
// The request is the document's own because the first pass raises it with the
// document as its controller (SetControllerReference in activateTarget). A
// request without that owner would be another document's, and the second pass
// would then test the other path.
func TestAnActivationAlreadyAskedForIsDoneWhateverTheNodesDoSince(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	if done, err := r.activateCluster(ctx, config); err != nil || !done {
		t.Fatalf("activate with every node online: done = %v, err = %v", done, err)
	}

	setPhaseOf(t, r, config.Status.NodeRefs[1], simplyblockv1alpha2.StorageNodePhaseOffline)
	withClusterTasks(t, r,
		simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: "running"})
	for emitted(r, "") { // drain what the first pass emitted
	}

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		t.Fatalf("activate after a node left Online: %v", err)
	}
	if !done {
		t.Error("the step was taken back by a node that left Online after the activation was asked for")
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d operations after a node left Online, want the one activation", n)
	}
	if emitted(r, AwaitingNodes) {
		t.Error("a document whose activation was asked for reports AwaitingNodes")
	}
}

// anActivationOfAnEarlierDocument is the request the document that created the
// cluster raised: the same name this document would raise its own under, and
// another document's.
func anActivationOfAnEarlierDocument(t *testing.T, r *ClusterDeploymentConfigReconciler) {
	t.Helper()
	ops := &simplyblockv1alpha2.StorageClusterOps{
		ObjectMeta: metav1.ObjectMeta{
			Name: theCluster + "-activate", Namespace: theNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: simplyblockv1alpha2.GroupVersion.String(), Kind: "ClusterDeploymentConfig",
				Name: "the-document-that-created-the-cluster", UID: "an-earlier-document",
				Controller: new(true),
			}},
		},
		Spec: simplyblockv1alpha2.StorageClusterOpsSpec{
			ClusterRef: theCluster,
			Action:     simplyblockv1alpha2.StorageClusterOpsActionActivate,
		},
	}
	if err := r.Create(context.Background(), ops); err != nil {
		t.Fatalf("raise the earlier document's activation: %v", err)
	}
}

// Regression: 2026-12-24, simplyblock-operator#1313. A document that adds
// workers to a cluster found the activation the cluster's first document had
// raised, took it for its own, and reported Expanded eleven seconds after it
// was approved, while its node was not up and, in one run, never came up. The
// request under that name answers for the nodes of the document that raised it
// and for no others.
func TestADocumentWaitsForItsNodesBesideAnEarlierDocumentsActivation(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	anActivationOfAnEarlierDocument(t, r)

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if done {
		t.Error("the step finished on another document's activation while this one's nodes were provisioning")
	}
	if !emitted(r, AwaitingNodes) {
		t.Error("a document waiting for its nodes emitted no AwaitingNodes")
	}
}

// The cluster those nodes join was activated by the earlier request, so once
// they are online the step is done and nothing further is asked for.
func TestADocumentBesideAnEarlierActivationFinishesOnceItsNodesAreOnline(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	anActivationOfAnEarlierDocument(t, r)

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if !done {
		t.Error("the step did not finish with every node online")
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d operations, want only the earlier document's activation", n)
	}
	if emitted(r, ActivationRequested) {
		t.Error("the document reports an activation it did not ask for")
	}
}

// No activation is asked for beside another document's request, so the tail of
// a node add, which is held for because an activation inside it fails, has
// nothing to hold. A node_add task names no document either, so waiting on the
// cluster's tasks would keep this document in the step past its deadline over
// another document's adds.
func TestADocumentBesideAnEarlierActivationDoesNotWaitOnAnotherDocumentsNodeAdd(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	anActivationOfAnEarlierDocument(t, r)
	withClusterTasks(t, r,
		simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: "running"})

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if !done {
		t.Error("the step waits on a node add although every node of the document is Online")
	}
}

// Regression: review of simplyblock-operator#1318. A node removed through a
// StorageNodeOps keeps its object, in phase Removed. The step skipped only a
// node whose object was gone, so a document with a removed node on its record
// reported "is Removed rather than Online" on every pass until its deadline.
// A removed node is no part of the deployment any more, with or without an
// activation another document raised.
func TestARemovedNodeOnTheDocumentsRecordIsNotWaitedFor(t *testing.T) {
	for name, besideAnEarlierActivation := range map[string]bool{
		"the document that activates the cluster": false,
		"beside an earlier document's activation": true,
	} {
		t.Run(name, func(t *testing.T) {
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			setPhaseOf(t, r, config.Status.NodeRefs[0], simplyblockv1alpha2.StorageNodePhaseRemoved)
			if besideAnEarlierActivation {
				anActivationOfAnEarlierDocument(t, r)
			}

			done, err := r.activateCluster(context.Background(), config)
			if err != nil {
				t.Fatalf("activate: %v", err)
			}
			if !done {
				t.Error("the step waits on a node that was removed")
			}
			if emitted(r, AwaitingNodes) {
				t.Error("the document reports it is waiting for a node that was removed")
			}
			if n := activationsAsked(t, r); n != 1 {
				t.Errorf("%d activations, want one", n)
			}
		})
	}
}

// The step's deadline is held while a node is on its way. A removed node
// beside it is not a node that stopped short of Online, and does not start the
// deadline running against the one being provisioned.
func TestARemovedNodeDoesNotRunOutTheDeadlineOfANodeOnItsWay(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	underADeadline(t, r, time.Now().Add(30*time.Minute))
	setPhaseOf(t, r, config.Status.NodeRefs[0], simplyblockv1alpha2.StorageNodePhaseRemoved)
	config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))

	if _, err := r.expand(ctx, config); err != nil {
		t.Fatalf("expand: %v", err)
	}
	held := reread(t, r, config)
	if held.Status.Phase == simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed {
		t.Fatalf("the document failed while a node was being provisioned: %s", held.Status.Message)
	}
	if !strings.Contains(held.Status.Message, config.Status.NodeRefs[1]) {
		t.Errorf("message = %q, want the node the document is waiting on", held.Status.Message)
	}
}

// A document that failed waiting for its nodes is finished late once they are
// online. A node removed in the meantime is not one of them, and a document
// with only removed nodes has no cluster to activate.
func TestARemovedNodeDoesNotHoldBackALateActivation(t *testing.T) {
	for name, tc := range map[string]struct {
		removed int
		asked   int
	}{
		"one node removed and one online": {removed: 1, asked: 1},
		"every node removed":              {removed: 2, asked: 0},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			for _, node := range config.Status.NodeRefs[:tc.removed] {
				setPhaseOf(t, r, node, simplyblockv1alpha2.StorageNodePhaseRemoved)
			}

			if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if n := activationsAsked(t, r); n != tc.asked {
				t.Errorf("%d activations asked for, want %d", n, tc.asked)
			}
		})
	}
}

// A supercluster's next member is started once the nodes of the one before it
// are online. A removed node of that member never comes online, and is not
// what the next member waits for. A node not there yet still is.
func TestARemovedNodeDoesNotHoldBackTheNextMember(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	names := config.Status.NodeRefs
	setPhaseOf(t, r, names[0], simplyblockv1alpha2.StorageNodePhaseRemoved)

	waiting, err := r.firstNodeNotOnline(context.Background(), theNamespace, names)
	if err != nil {
		t.Fatalf("reading the nodes: %v", err)
	}
	if waiting != "" {
		t.Errorf("the next member waits on %s, which was removed", waiting)
	}

	waiting, err = r.firstNodeNotOnline(context.Background(), theNamespace, append(names, "a-node-not-there-yet"))
	if err != nil {
		t.Fatalf("reading the nodes: %v", err)
	}
	if waiting != "a-node-not-there-yet" {
		t.Errorf("waiting = %q, want the node that was created and cannot be read yet", waiting)
	}
}

// A document that reaches Expanded reports the terminal step Completed, so
// `kubectl get` shows no step it is still on.
func TestAnExpandedDocumentReportsCompleted(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	config.Spec.Approved = true
	config.Status.Phase = simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding
	config.Status.Step = statemachine.KubeSnapshot{State: string(stepActivating)}
	if err := r.Status().Update(context.Background(), config); err != nil {
		t.Fatalf("record the step: %v", err)
	}

	if _, err := r.expand(context.Background(), config); err != nil {
		t.Fatalf("expand: %v", err)
	}

	stored := readDocument(t, r)
	if stored.Status.Phase != simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded {
		t.Fatalf("phase = %q, want Expanded", stored.Status.Phase)
	}
	if stored.Status.Step.State != string(simplyblockv1alpha2.ClusterDeploymentConfigStepCompleted) ||
		stored.Status.Step.Deadline != nil {
		t.Errorf("step = %+v, want Completed with no deadline", stored.Status.Step)
	}
}

func setPhaseOf(
	t *testing.T, r *ClusterDeploymentConfigReconciler, name string, phase simplyblockv1alpha2.StorageNodePhase,
) {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: theNamespace, Name: name}
	if err := r.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	node.Status.Phase = phase
	if err := r.Update(context.Background(), &node); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
}

// underADeadline puts every node that is not Online on a step of its
// provisioning with the given deadline, which is what a node the node
// controller is working on looks like.
func underADeadline(t *testing.T, r *ClusterDeploymentConfigReconciler, deadline time.Time) {
	t.Helper()
	onAStep(t, r, simplyblockv1alpha2.StorageNodeStepResolving, "", deadline)
}

// onAStep puts every node that is not Online on the given step of its
// provisioning, with the given deadline and the message the node reports.
func onAStep(
	t *testing.T, r *ClusterDeploymentConfigReconciler,
	step simplyblockv1alpha2.StorageNodeStep, message string, deadline time.Time,
) {
	t.Helper()
	ctx := context.Background()
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes); err != nil {
		t.Fatalf("list the nodes: %v", err)
	}
	when := metav1.NewTime(deadline)
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseOnline {
			continue
		}
		node.Status.Step = statemachine.KubeSnapshot{State: string(step), Deadline: &when}
		node.Status.Message = message
		if err := r.Update(ctx, node); err != nil {
			t.Fatalf("put %s on a step: %v", node.Name, err)
		}
	}
}

// Regression: 2026-11-25-activation-deadline-counts-node-adds — the first node
// add of a six-node deployment was stuck for ninety minutes. The Activating
// step counted that wait against its own hour, the document failed, and a
// failed document is terminal: when all six nodes came online forty minutes
// later nothing asked for the activation, and the cluster stayed unready.
func TestNodesStillBeingProvisionedDoNotRunOutTheActivationDeadline(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	underADeadline(t, r, time.Now().Add(30*time.Minute))
	config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))

	if _, err := r.expand(ctx, config); err != nil {
		t.Fatalf("expand: %v", err)
	}
	held := reread(t, r, config)
	if held.Status.Phase == simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed {
		t.Fatalf("the document failed while its nodes were being provisioned: %s", held.Status.Message)
	}
	if deadline, has := held.Status.Step.KubeDeadline(); !has || !deadline.After(time.Now()) {
		t.Errorf("the wait for the nodes left the step's deadline at %v; it must not run while a node is on its way", deadline)
	}
	if !strings.Contains(held.Status.Message, config.Status.NodeRefs[0]) {
		t.Errorf("message = %q, want the node the document is waiting on", held.Status.Message)
	}
	if !emitted(r, AwaitingNodes) {
		t.Error("a document waiting for its nodes emitted no AwaitingNodes")
	}

	// The nodes arrive, long after the deadline the step entered with.
	for _, name := range config.Status.NodeRefs {
		setPhaseOf(t, r, name, simplyblockv1alpha2.StorageNodePhaseOnline)
	}
	if _, err := r.expand(ctx, held); err != nil {
		t.Fatalf("expand once the nodes are online: %v", err)
	}
	var ops simplyblockv1alpha2.StorageClusterOpsList
	if err := r.List(ctx, &ops, client.InNamespace(theNamespace)); err != nil {
		t.Fatalf("listing the operations: %v", err)
	}
	if len(ops.Items) != 1 || ops.Items[0].Spec.Action != simplyblockv1alpha2.StorageClusterOpsActionActivate {
		t.Errorf("the nodes came online and %d operations were raised; want the one activation", len(ops.Items))
	}
	if got := reread(t, r, config).Status.Phase; got != simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded {
		t.Errorf("phase = %q, want Expanded", got)
	}
}

// The deadline still bounds a deployment that is not going to finish: a node
// that failed is not on its way, whatever the others are doing.
func TestANodeThatFailedStillRunsOutTheActivationDeadline(t *testing.T) {
	for _, stopped := range []simplyblockv1alpha2.StorageNodePhase{
		simplyblockv1alpha2.StorageNodePhaseFailed,
		simplyblockv1alpha2.StorageNodePhaseOffline,
		simplyblockv1alpha2.StorageNodePhaseDegraded,
	} {
		for _, others := range []simplyblockv1alpha2.StorageNodePhase{
			simplyblockv1alpha2.StorageNodePhaseOnline,
			simplyblockv1alpha2.StorageNodePhaseProvisioning,
		} {
			t.Run(string(stopped)+" beside "+string(others), func(t *testing.T) {
				ctx := context.Background()
				config, r := anExpandedDocument(t, others)
				underADeadline(t, r, time.Now().Add(30*time.Minute))
				setPhaseOf(t, r, config.Status.NodeRefs[1], stopped)
				config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))

				if _, err := r.expand(ctx, config); err != nil {
					t.Fatalf("expand: %v", err)
				}
				if got := reread(t, r, config); got.Status.Phase != simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed {
					t.Errorf("phase = %q; want Failed past the deadline", got.Status.Phase)
				}
			})
		}
	}
}

// The step's deadline is held only for a wait somebody else bounds. A node that
// is Provisioning with no step is one the control plane recorded and never
// finished creating, or one held behind a network that is not there; nothing
// ends that wait, so the document must not wait on it for good.
func TestANodeNobodyIsBoundingStillRunsOutTheActivationDeadline(t *testing.T) {
	for name, bound := range map[string]func(t *testing.T, r *ClusterDeploymentConfigReconciler){
		"no step": func(*testing.T, *ClusterDeploymentConfigReconciler) {},
		"a step whose deadline has passed": func(t *testing.T, r *ClusterDeploymentConfigReconciler) {
			underADeadline(t, r, time.Now().Add(-time.Minute))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)
			bound(t, r)
			config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))

			if _, err := r.expand(ctx, config); err != nil {
				t.Fatalf("expand: %v", err)
			}
			if got := reread(t, r, config); got.Status.Phase != simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed {
				t.Errorf("phase = %q; want Failed, or the document waits for good on a node nothing is finishing",
					got.Status.Phase)
			}
		})
	}
}

// outlivedActivating is the message a document records when its Activating step
// runs out its deadline.
const outlivedActivating = "step Activating outlived its deadline"

// failedInActivating is a document whose Activating step ran out its deadline.
func failedInActivating(
	t *testing.T, phase simplyblockv1alpha2.StorageNodePhase,
) (*simplyblockv1alpha2.ClusterDeploymentConfig, *ClusterDeploymentConfigReconciler) {
	t.Helper()
	config, r := anExpandedDocument(t, phase)
	config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))
	config.Status.Phase = simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed
	config.Status.Message = outlivedActivating
	if err := r.Status().Update(context.Background(), config); err != nil {
		t.Fatalf("fail the document: %v", err)
	}
	return config, r
}

func activationsAsked(t *testing.T, r *ClusterDeploymentConfigReconciler) int {
	t.Helper()
	var ops simplyblockv1alpha2.StorageClusterOpsList
	if err := r.List(context.Background(), &ops, client.InNamespace(theNamespace)); err != nil {
		t.Fatalf("listing the operations: %v", err)
	}
	return len(ops.Items)
}

// Regression: 2026-11-25-activation-deadline-counts-node-adds — the document
// failed at 20:42 and its six nodes were online by 21:29. A failed document was
// never looked at again, so the cluster stayed unready until somebody wrote the
// StorageClusterOps by hand.
func TestADocumentThatFailedWaitingForItsNodesActivatesWhenTheyArrive(t *testing.T) {
	ctx := context.Background()
	config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)

	result, err := r.Reconcile(ctx, requestFor(config))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Error("a document that failed waiting for its nodes is never looked at again")
	}
	if n := activationsAsked(t, r); n != 0 {
		t.Errorf("%d activations asked for before the nodes were online", n)
	}
	waiting := reread(t, r, config)
	if waiting.Status.Phase != simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed ||
		waiting.Status.Message != outlivedActivating {
		t.Errorf("the document is %s (%s) while its nodes are not online; it keeps the failure it recorded",
			waiting.Status.Phase, waiting.Status.Message)
	}

	for _, name := range config.Status.NodeRefs {
		setPhaseOf(t, r, name, simplyblockv1alpha2.StorageNodePhaseOnline)
	}
	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile once the nodes are online: %v", err)
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d activations asked for once every node was online, want one", n)
	}
	if got := reread(t, r, config).Status.Phase; got != simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded {
		t.Errorf("phase = %q, want Expanded", got)
	}
	if !emitted(r, ActivatedLate) {
		t.Error("a late activation emitted no ActivatedLate")
	}
}

// Only the last step is finished late. A document that failed before its nodes
// existed has a deployment to re-run, and that is another document.
func TestADocumentThatFailedElsewhereStaysFailed(t *testing.T) {
	for name, spoil := range map[string]func(*simplyblockv1alpha2.ClusterDeploymentConfig){
		"in an earlier step": func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
			c.Status.Step.State = string(stepCreatingNodes)
		},
		"with no cluster": func(c *simplyblockv1alpha2.ClusterDeploymentConfig) { c.Status.ClusterRef = "" },
		"with no nodes":   func(c *simplyblockv1alpha2.ClusterDeploymentConfig) { c.Status.NodeRefs = nil },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			spoil(config)
			if err := r.Status().Update(ctx, config); err != nil {
				t.Fatalf("write the document: %v", err)
			}

			result, err := r.Reconcile(ctx, requestFor(config))
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if result.RequeueAfter != 0 {
				t.Error("a document with nothing left to finish is looked at again")
			}
			if n := activationsAsked(t, r); n != 0 {
				t.Errorf("%d activations asked for", n)
			}
			if got := reread(t, r, config).Status.Phase; got != simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed {
				t.Errorf("phase = %q, want Failed", got)
			}
		})
	}
}

// Every node the document named having been removed leaves no cluster to
// activate, however online the nodes that are not there.
func TestADocumentWhoseNodesAreAllGoneIsNotActivatedLate(t *testing.T) {
	ctx := context.Background()
	config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	for _, name := range config.Status.NodeRefs {
		node := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: theNamespace}}
		if err := r.Delete(ctx, node); err != nil {
			t.Fatalf("remove %s: %v", name, err)
		}
	}

	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := activationsAsked(t, r); n != 0 {
		t.Errorf("%d activations asked for a cluster with no nodes left", n)
	}
}

// Within the deadline nothing is rewritten on every pass: the deadline is moved
// only once half of it is spent.
func TestTheActivationDeadlineIsNotRewrittenOnEveryPass(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	underADeadline(t, r, time.Now().Add(30*time.Minute))
	entered := time.Now().Add(activatingDeadline - time.Minute).Truncate(time.Second)
	config = withActivatingStep(t, r, config, entered)

	if _, err := r.expand(ctx, config); err != nil {
		t.Fatalf("expand: %v", err)
	}
	if deadline, _ := reread(t, r, config).Status.Step.KubeDeadline(); !deadline.Equal(entered) {
		t.Errorf("the deadline moved from %v to %v with most of it left", entered, deadline)
	}
}

// Only the steps of a node add hold the deadline. A node held in a
// configuration or network check waits on something an administrator has yet to
// supply, under a deadline of a day, and a document that waited with it would
// stay Expanding for a day where it used to say after an hour that the
// deployment was not finishing.
func TestOnlyTheStepsOfANodeAddHoldTheActivationDeadline(t *testing.T) {
	for _, tc := range []struct {
		step  simplyblockv1alpha2.StorageNodeStep
		holds bool
	}{
		{simplyblockv1alpha2.StorageNodeStepAwaitingSlot, true},
		{simplyblockv1alpha2.StorageNodeStepPosting, true},
		{simplyblockv1alpha2.StorageNodeStepResolving, true},
		{simplyblockv1alpha2.StorageNodeStepAwaitingWorker, true},
		{simplyblockv1alpha2.StorageNodeStepCheckingHost, false},
		{simplyblockv1alpha2.StorageNodeStepCheckingConfig, false},
		{simplyblockv1alpha2.StorageNodeStepCheckingNetwork, false},
		{simplyblockv1alpha2.StorageNodeStepAdopting, false},
	} {
		t.Run(string(tc.step), func(t *testing.T) {
			ctx := context.Background()
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)
			// The node's own deadline is a day ahead, as the checks' is.
			onAStep(t, r, tc.step, "", time.Now().Add(24*time.Hour))
			config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))

			if _, err := r.expand(ctx, config); err != nil {
				t.Fatalf("expand: %v", err)
			}
			failed := reread(t, r, config).Status.Phase == simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed
			if failed == tc.holds {
				t.Errorf("with a node in %s past the Activating deadline, failed = %v; want %v",
					tc.step, failed, !tc.holds)
			}
		})
	}
}

// The document is where an administrator looks first during a wait that can run
// for hours, so it says why the node is waiting and not only that it is.
func TestTheDocumentSaysWhyTheNodeItWaitsOnIsWaiting(t *testing.T) {
	ctx := context.Background()
	const why = "the cluster is at its limit of 1 node add at a time"
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	onAStep(t, r, simplyblockv1alpha2.StorageNodeStepAwaitingSlot, why, time.Now().Add(time.Hour))
	config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))

	if _, err := r.expand(ctx, config); err != nil {
		t.Fatalf("expand: %v", err)
	}
	message := reread(t, r, config).Status.Message
	for _, want := range []string{
		config.Status.NodeRefs[0], string(simplyblockv1alpha2.StorageNodeStepAwaitingSlot), why,
	} {
		if !strings.Contains(message, want) {
			t.Errorf("message = %q, want it to carry %q", message, want)
		}
	}
}

// failedAt moves the deadline a failed document's Activating step ran out, which
// is when it failed.
func failedAt(
	t *testing.T, r *ClusterDeploymentConfigReconciler,
	config *simplyblockv1alpha2.ClusterDeploymentConfig, when time.Time,
) {
	t.Helper()
	fresh := reread(t, r, config)
	deadline := metav1.NewTime(when)
	fresh.Status.Step.Deadline = &deadline
	if err := r.Status().Update(context.Background(), fresh); err != nil {
		t.Fatalf("date the failure: %v", err)
	}
}

// The look at a failed document's nodes ends. Without a bound a document whose
// nodes never all come online is polled for the rest of its life, and a
// document that failed long ago, on a cluster somebody has since left inactive
// on purpose, is activated by whichever operator version first looks at it.
func TestADocumentThatFailedLongAgoIsNotActivatedLate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failedAgo time.Duration
		activates bool
	}{
		{"inside the window", lateActivationWindow - time.Hour, true},
		{"outside the window", lateActivationWindow + time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			failedAt(t, r, config, time.Now().Add(-tc.failedAgo))

			result, err := r.Reconcile(ctx, requestFor(config))
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			want := 0
			if tc.activates {
				want = 1
			}
			if n := activationsAsked(t, r); n != want {
				t.Errorf("%d activations asked for a document that failed %v ago, want %d", n, tc.failedAgo, want)
			}
			if !tc.activates {
				if result.RequeueAfter != 0 {
					t.Errorf("a document outside the window is looked at again in %v; the polling has to end",
						result.RequeueAfter)
				}
				if got := reread(t, r, config).Status.Phase; got != simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed {
					t.Errorf("phase = %q, want the document left Failed", got)
				}
			}
		})
	}
}

// A document that records no deadline for the step it failed in cannot be
// placed in time, and is left alone.
func TestAFailedDocumentWithNoDeadlineIsNotActivatedLate(t *testing.T) {
	ctx := context.Background()
	config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	fresh := reread(t, r, config)
	fresh.Status.Step.Deadline = nil
	if err := r.Status().Update(ctx, fresh); err != nil {
		t.Fatalf("drop the deadline: %v", err)
	}

	result, err := r.Reconcile(ctx, requestFor(config))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := activationsAsked(t, r); n != 0 || result.RequeueAfter != 0 {
		t.Errorf("%d activations asked for and a requeue in %v, for a failure with no date", n, result.RequeueAfter)
	}
}

// The expansion-duration histogram measures an expansion that ran through. A
// late activation's elapsed time is mostly the hours the document spent Failed.
func TestALateActivationIsNotObservedAsAnExpansion(t *testing.T) {
	ctx := context.Background()
	config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	fresh := reread(t, r, config)
	started := metav1.NewTime(time.Now().Add(-3 * time.Hour))
	fresh.Status.ExpansionStartedAt = &started
	if err := r.Status().Update(ctx, fresh); err != nil {
		t.Fatalf("record when the expansion started: %v", err)
	}
	expansionDurationSeconds.Reset()

	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := reread(t, r, config).Status.Phase; got != simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded {
		t.Fatalf("phase = %q, want the late activation to have ended Expanded", got)
	}
	if count := testutil.CollectAndCount(expansionDurationSeconds); count != 0 {
		t.Errorf("a late activation recorded %d expansion durations; it would count the time spent Failed", count)
	}
}

func emitted(r *ClusterDeploymentConfigReconciler, reason string) bool {
	recorder, ok := r.Recorder.(*events.FakeRecorder)
	if !ok {
		return false
	}
	for {
		select {
		case e := <-recorder.Events:
			if strings.Contains(e, reason) {
				return true
			}
		default:
			return false
		}
	}
}

// withActivatingStep puts the document on the Activating step with the given
// deadline, as a pass that entered the step earlier left it.
func withActivatingStep(t *testing.T, r *ClusterDeploymentConfigReconciler, config *simplyblockv1alpha2.ClusterDeploymentConfig, deadline time.Time) *simplyblockv1alpha2.ClusterDeploymentConfig {
	t.Helper()
	ctx := context.Background()
	var fresh simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(ctx, client.ObjectKeyFromObject(config), &fresh); err != nil {
		t.Fatalf("reading the document: %v", err)
	}
	when := metav1.NewTime(deadline)
	fresh.Status.Phase = simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding
	fresh.Status.Step = statemachine.KubeSnapshot{State: string(stepActivating), Deadline: &when}
	if err := r.Status().Update(ctx, &fresh); err != nil {
		t.Fatalf("writing the step: %v", err)
	}
	return &fresh
}

func reread(t *testing.T, r *ClusterDeploymentConfigReconciler, config *simplyblockv1alpha2.ClusterDeploymentConfig) *simplyblockv1alpha2.ClusterDeploymentConfig {
	t.Helper()
	var fresh simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(config), &fresh); err != nil {
		t.Fatalf("reading the document: %v", err)
	}
	return &fresh
}

// A document whose every node was removed has nothing left to activate. It is
// done, and it does not ask for the activation of a cluster without nodes.
func TestADocumentWhoseNodesWereAllRemovedAsksForNoActivation(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	for _, name := range config.Status.NodeRefs {
		setPhaseOf(t, r, name, simplyblockv1alpha2.StorageNodePhaseRemoved)
	}

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if !done {
		t.Error("the step waits although no node of the document is left")
	}
	if n := activationsAsked(t, r); n != 0 {
		t.Errorf("%d activations asked for a cluster whose nodes were all removed, want none", n)
	}
}

// Regression: review of simplyblock-operator#1318. A node whose object cannot
// be read is not known to be removed: the read may be of a cache that has not
// seen the node yet. Counted as removed, a document whose nodes all read that
// way finished the step, asked for nothing, and ended Expanded beside a
// cluster nobody had activated. It waits, as a member does for a node it
// cannot read yet (firstNodeNotOnline), and its deadline says why if the nodes
// never appear.
func TestADocumentWhoseNodesCannotBeReadKeepsWaiting(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	for _, name := range config.Status.NodeRefs {
		node := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: theNamespace}}
		if err := r.Delete(ctx, node); err != nil {
			t.Fatalf("remove %s: %v", name, err)
		}
	}

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if done {
		t.Error("the step finished although none of the document's nodes could be read")
	}
	if n := activationsAsked(t, r); n != 0 {
		t.Errorf("%d activations asked for while no node of the document could be read", n)
	}
	if !emitted(r, AwaitingNodes) {
		t.Error("a document that cannot read its nodes emitted no AwaitingNodes")
	}
}

// Regression: review of simplyblock-operator#1318. A document that failed on
// the Activating deadline beside another document's request, and whose nodes
// then came online, ends Expanded without asking for anything. Its event said
// that the activation was asked for, which nobody had done on its behalf.
func TestALateFinishBesideAnEarlierActivationDoesNotClaimTheRequest(t *testing.T) {
	ctx := context.Background()
	config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	anActivationOfAnEarlierDocument(t, r)

	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := reread(t, r, config).Status.Phase; got != simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanded {
		t.Fatalf("phase = %q, want Expanded", got)
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d operations, want only the earlier document's activation", n)
	}
	recorder := r.Recorder.(*events.FakeRecorder)
	var late string
	for late == "" {
		select {
		case e := <-recorder.Events:
			if strings.Contains(e, ActivatedLate) {
				late = e
			}
		default:
			t.Fatal("a late finish emitted no ActivatedLate")
		}
	}
	if strings.Contains(late, "the activation was asked for") {
		t.Errorf("the event claims an activation this document did not ask for: %s", late)
	}
	if !strings.Contains(late, "another document") {
		t.Errorf("the event does not say whose request the cluster was activated by: %s", late)
	}
}

// A request under the cluster's activation name that no document controls
// (one written by hand) is not this document's either, so it does not finish
// the step for nodes that are not up.
func TestAnActivationNobodyOwnsIsNotTheDocumentsOwn(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseProvisioning)
	ops := &simplyblockv1alpha2.StorageClusterOps{
		ObjectMeta: metav1.ObjectMeta{Name: theCluster + "-activate", Namespace: theNamespace},
		Spec: simplyblockv1alpha2.StorageClusterOpsSpec{
			ClusterRef: theCluster,
			Action:     simplyblockv1alpha2.StorageClusterOpsActionActivate,
		},
	}
	if err := r.Create(context.Background(), ops); err != nil {
		t.Fatalf("write the activation by hand: %v", err)
	}

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if done {
		t.Error("the step finished on a request no document controls while the nodes were provisioning")
	}
}

// lateEvent drains the recorder up to the ActivatedLate event and returns it.
func lateEvent(t *testing.T, r *ClusterDeploymentConfigReconciler) string {
	t.Helper()
	recorder := r.Recorder.(*events.FakeRecorder)
	for {
		select {
		case e := <-recorder.Events:
			if strings.Contains(e, ActivatedLate) {
				return e
			}
		default:
			t.Fatal("a late finish emitted no ActivatedLate")
		}
	}
}

// Regression: second review of simplyblock-operator#1318. The late finish asked
// whose the request was by reading it back, through a cache that does not yet
// hold what the same pass created. Not found was answered another document's,
// so the document that had just asked said it had not. The step now says
// itself whether it asked.
func TestALateActivationSaysItAskedBeforeTheCacheHoldsItsRequest(t *testing.T) {
	ctx := context.Background()
	config, r := failedInActivating(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	// The cache of a running operator: an operation created this pass is not
	// read back yet. The fake client reads its own writes, so the read is
	// hidden here.
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, hidden := obj.(*simplyblockv1alpha2.StorageClusterOps); hidden {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "storageclusterops"}, key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Fatalf("%d activations asked for, want one", n)
	}
	if late := lateEvent(t, r); !strings.Contains(late, "the activation was asked for") {
		t.Errorf("the document asked for the activation and its event says otherwise: %s", late)
	}
}

// A document that records no node at all has nothing it can call online. The
// CRD asks for a worker in every group, so the record is missing rather than
// empty by design, and the step waits where it asked for the activation of a
// cluster it is not known to have put a node into.
func TestADocumentWithNoNodeOnRecordAsksForNoActivation(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	config.Status.NodeRefs = nil

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if done {
		t.Error("the step finished for a document with no node on record")
	}
	if n := activationsAsked(t, r); n != 0 {
		t.Errorf("%d activations asked for by a document with no node on record, want none", n)
	}
}
