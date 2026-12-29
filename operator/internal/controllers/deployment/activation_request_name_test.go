// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the name a document raises its activation request under, and of
// what that name decides: whose a request is. Named for the cluster alone, the
// documents of one cluster shared one request (simplyblock-operator#1342).
package deployment

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// theDocumentsRequest is the name the fixture document's request has.
const theDocumentsRequest = "deployment-" + theCluster + "-activate"

// withClusterPhase sets what the cluster's object reports.
func withClusterPhase(
	t *testing.T, r *ClusterDeploymentConfigReconciler, phase simplyblockv1alpha2.StorageClusterPhase,
) {
	t.Helper()
	ctx := context.Background()
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: theNamespace, Name: theCluster}, &cluster); err != nil {
		t.Fatalf("reading the cluster: %v", err)
	}
	cluster.Status.Phase = phase
	if err := r.Status().Update(ctx, &cluster); err != nil {
		t.Fatalf("writing the cluster's phase: %v", err)
	}
}

// requestNamed is the activation request under name, or nil.
func requestNamed(t *testing.T, r *ClusterDeploymentConfigReconciler, name string) *simplyblockv1alpha2.StorageClusterOps {
	t.Helper()
	var ops simplyblockv1alpha2.StorageClusterOps
	err := r.Get(context.Background(), client.ObjectKey{Namespace: theNamespace, Name: name}, &ops)
	if err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil
		}
		t.Fatalf("reading StorageClusterOps %s: %v", name, err)
	}
	return &ops
}

// The request carries the document's name and is the document's.
func TestTheActivationRequestIsNamedForItsDocumentAndCluster(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)

	if done, err := r.activateCluster(context.Background(), config); err != nil || !done {
		t.Fatalf("activate: done = %v, err = %v", done, err)
	}
	raised := requestNamed(t, r, theDocumentsRequest)
	if raised == nil {
		t.Fatalf("no request under %s", theDocumentsRequest)
	}
	if !metav1.IsControlledBy(raised, config) {
		t.Error("the request is not controlled by the document that raised it")
	}
	if got := raised.Spec.ClusterRef; got != theCluster {
		t.Errorf("the request names cluster %q", got)
	}
}

// Regression: simplyblock-operator#1342. Beside another document's request
// for the same cluster a document raised none, and took the step for done
// without looking into the other request: one that failed left the cluster
// not activated and the document Expanded. It asks for its own.
func TestADocumentAsksForItsOwnActivationBesideAnotherDocumentsRequest(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	anActivationOfAnEarlierDocument(t, r)

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if !done {
		t.Error("the step did not finish with every node online")
	}
	if raised := requestNamed(t, r, theDocumentsRequest); raised == nil || !metav1.IsControlledBy(raised, config) {
		t.Errorf("the document raised no request of its own beside the earlier document's: %+v", raised)
	}
	if n := activationsAsked(t, r); n != 2 {
		t.Errorf("%d operations, want the earlier document's and this one's", n)
	}
	if !emitted(r, ActivationRequested) {
		t.Error("the document does not report the activation it asked for")
	}
}

// Regression: simplyblock-operator#1342. A document beside another document's
// request did not wait for the cluster's node adds, on the ground that it
// asked for nothing. It asks now, and an activation asked for in the tail of
// an add is what the hold is for, so on a cluster that is not serving yet it
// waits like the document that created the cluster.
func TestADocumentBesideAnotherRequestWaitsForTheNodeAddsOfAClusterNotServingYet(t *testing.T) {
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	anActivationOfAnEarlierDocument(t, r)
	withClusterPhase(t, r, simplyblockv1alpha2.StorageClusterPhaseProvisioning)
	withClusterTasks(t, r,
		simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: "running"})

	done, err := r.activateCluster(context.Background(), config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if done {
		t.Error("the step finished while a node add was running on a cluster nobody had activated")
	}
	if requestNamed(t, r, theDocumentsRequest) != nil {
		t.Error("the activation was asked for inside the tail of a node add")
	}
	if !emitted(r, AwaitingNodeAdds) {
		t.Error("a document held for a node add emitted no AwaitingNodeAdds")
	}
}

// A serving cluster is not activated by the request, so there is nothing for
// the tail of an add to spoil, and a node_add task names no document: held for
// it, a document that adds workers would wait on every other document's adds.
func TestADocumentOfAServingClusterIsNotHeldForANodeAdd(t *testing.T) {
	for _, phase := range []simplyblockv1alpha2.StorageClusterPhase{
		simplyblockv1alpha2.StorageClusterPhaseOnline,
		simplyblockv1alpha2.StorageClusterPhaseDegraded,
		simplyblockv1alpha2.StorageClusterPhaseRebalancing,
		simplyblockv1alpha2.StorageClusterPhaseShrinking,
	} {
		t.Run(string(phase), func(t *testing.T) {
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			withClusterPhase(t, r, phase)
			withClusterTasks(t, r,
				simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: "running"})

			done, err := r.activateCluster(context.Background(), config)
			if err != nil {
				t.Fatalf("activate: %v", err)
			}
			if !done {
				t.Error("the step waits on a node add of a cluster that is serving")
			}
			if requestNamed(t, r, theDocumentsRequest) == nil {
				t.Error("the document raised no request")
			}
		})
	}
}

// A cluster that is not serving is held for whatever its phase is.
func TestAClusterNotServingIsHeldForANodeAdd(t *testing.T) {
	for _, phase := range []simplyblockv1alpha2.StorageClusterPhase{
		"",
		simplyblockv1alpha2.StorageClusterPhaseProvisioning,
		simplyblockv1alpha2.StorageClusterPhaseActivating,
		simplyblockv1alpha2.StorageClusterPhaseSuspended,
		simplyblockv1alpha2.StorageClusterPhaseUnavailable,
	} {
		t.Run("phase "+string(phase), func(t *testing.T) {
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			withClusterPhase(t, r, phase)
			withClusterTasks(t, r,
				simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: "running"})

			done, err := r.activateCluster(context.Background(), config)
			if err != nil {
				t.Fatalf("activate: %v", err)
			}
			if done || activationsAsked(t, r) != 0 {
				t.Error("the activation was asked for inside the tail of a node add")
			}
		})
	}
}

// A request the document raised before requests were named for their document
// stands under the cluster's name. It is the document's own, so the step is
// done and no second request is raised under the new name.
func TestARequestTheDocumentRaisedUnderTheOldNameIsNotRaisedAgain(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	old := &simplyblockv1alpha2.StorageClusterOps{
		ObjectMeta: metav1.ObjectMeta{Name: theCluster + "-activate", Namespace: theNamespace},
		Spec: simplyblockv1alpha2.StorageClusterOpsSpec{
			ClusterRef: theCluster,
			Action:     simplyblockv1alpha2.StorageClusterOpsActionActivate,
		},
	}
	if err := controllerutil.SetControllerReference(config, old, r.Scheme); err != nil {
		t.Fatalf("own the old request: %v", err)
	}
	if err := r.Create(ctx, old); err != nil {
		t.Fatalf("raise the request under the old name: %v", err)
	}
	// Whatever the nodes do since, as for a request under the new name.
	setPhaseOf(t, r, config.Status.NodeRefs[0], simplyblockv1alpha2.StorageNodePhaseOffline)

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if !done {
		t.Error("the step was taken back although the document had asked under the old name")
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d operations, want only the one the document raised under the old name", n)
	}
}

// An object under the document's request name that the document does not
// control is not its request: written by hand, or left by a deleted document
// of the same name. Its outcome answers for nothing of this document, and the
// name cannot be taken twice, so the step waits and says which object it is.
func TestAnObjectUnderTheDocumentsRequestNameThatIsNotItsOwnHoldsTheStep(t *testing.T) {
	ctx := context.Background()
	config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
	foreign := &simplyblockv1alpha2.StorageClusterOps{
		ObjectMeta: metav1.ObjectMeta{Name: theDocumentsRequest, Namespace: theNamespace},
		Spec: simplyblockv1alpha2.StorageClusterOpsSpec{
			ClusterRef: theCluster,
			Action:     simplyblockv1alpha2.StorageClusterOpsActionActivate,
		},
	}
	if err := r.Create(ctx, foreign); err != nil {
		t.Fatalf("write the object by hand: %v", err)
	}

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if done {
		t.Error("the step finished on an object the document does not control")
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d operations, want only the one written by hand", n)
	}
	if !emitted(r, ActivationRequestTaken) {
		t.Error("the document does not say what holds its request's name")
	}
}

// A document's name may be as long as an object's name may be, so the request's
// name is cut to fit. Two long names that differ still give two names, and the
// same names always give the same one.
func TestALongDocumentNameStillGivesARequestNameOfItsOwn(t *testing.T) {
	long := strings.Repeat("a", 250)
	other := long[:249] + "b"

	name := activationRequestName(long, theCluster)
	if len(name) > 253 {
		t.Errorf("the name is %d characters, and an object's name may be 253", len(name))
	}
	if !strings.HasSuffix(name, "-activate") {
		t.Errorf("the name %q does not end as an activation request's does", name)
	}
	if again := activationRequestName(long, theCluster); again != name {
		t.Errorf("the same document and cluster gave %q and then %q", name, again)
	}
	if activationRequestName(other, theCluster) == name {
		t.Error("two documents whose names differ past the cut share a request name")
	}
	if activationRequestName(long, theCluster+"-2") == name {
		t.Error("two clusters of one long-named document share a request name")
	}
	if short := activationRequestName("growth", theCluster); short != "growth-"+theCluster+"-activate" {
		t.Errorf("a name that fits was changed: %q", short)
	}
}
