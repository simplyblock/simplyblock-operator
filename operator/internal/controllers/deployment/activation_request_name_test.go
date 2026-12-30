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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// theDocumentsRequest is the name the fixture document's request has.
var theDocumentsRequest = activationRequestName("deployment", theCluster)

// withClusterStatus sets the control plane's status the cluster's object
// reports.
func withClusterStatus(t *testing.T, r *ClusterDeploymentConfigReconciler, status string) {
	t.Helper()
	ctx := context.Background()
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: theNamespace, Name: theCluster}, &cluster); err != nil {
		t.Fatalf("reading the cluster: %v", err)
	}
	cluster.Status.Status = status
	if err := r.Status().Update(ctx, &cluster); err != nil {
		t.Fatalf("writing the cluster's status: %v", err)
	}
}

// withClusterPhase sets the phase the cluster's object reports.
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
	withClusterStatus(t, r, utils.ClusterStatusUnready)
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

// An activated cluster needs no activation, so the document asks for none and
// the tail of a node add has nothing to spoil. A node_add task names no
// document: held for it, a document that adds workers would wait on every other
// document's adds.
//
// The control plane's status decides, and the phase does not: a cluster under
// a node add is in_expansion, which the phase reports as Provisioning, and that
// is exactly when a document adding workers reaches this step.
func TestADocumentOfAnActivatedClusterAsksForNoActivation(t *testing.T) {
	for _, status := range []string{
		utils.ClusterStatusActive, utils.ClusterStatusDegraded, utils.ClusterStatusReadOnly,
		utils.ClusterStatusInExpansion, utils.ClusterStatusInShrink,
	} {
		t.Run(status, func(t *testing.T) {
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			withClusterStatus(t, r, status)
			withClusterPhase(t, r, simplyblockv1alpha2.StorageClusterPhaseProvisioning)
			withClusterTasks(t, r,
				simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: "running"})

			done, err := r.activateCluster(context.Background(), config)
			if err != nil {
				t.Fatalf("activate: %v", err)
			}
			if !done {
				t.Error("the step waits on a node add of a cluster that is activated")
			}
			if n := activationsAsked(t, r); n != 0 {
				t.Errorf("%d operations raised for a cluster that is activated", n)
			}
			if !emitted(r, ActivationNotNeeded) {
				t.Error("the document does not say why it asked for no activation")
			}
		})
	}
}

// A cluster that is not activated is held for a node add whatever its phase
// says, and the activation is asked for once the add is through.
func TestAClusterNotActivatedIsHeldForANodeAdd(t *testing.T) {
	for _, status := range []string{
		"", utils.ClusterStatusUnready, utils.ClusterStatusInActivation,
	} {
		t.Run("status "+status, func(t *testing.T) {
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			withClusterStatus(t, r, status)
			withClusterPhase(t, r, simplyblockv1alpha2.StorageClusterPhaseOnline)
			withClusterTasks(t, r,
				simplyblockv1alpha2.ClusterTask{ID: "task-1", Type: utils.TaskTypeNodeAdd, Status: "running"})

			done, err := r.activateCluster(context.Background(), config)
			if err != nil {
				t.Fatalf("activate: %v", err)
			}
			if done || activationsAsked(t, r) != 0 {
				t.Error("the activation was asked for inside the tail of a node add")
			}

			withClusterTasks(t, r)
			if done, err := r.activateCluster(context.Background(), config); err != nil || !done {
				t.Fatalf("activate after the add: done = %v, err = %v", done, err)
			}
			if requestNamed(t, r, theDocumentsRequest) == nil {
				t.Error("the document raised no request once the add was through")
			}
		})
	}
}

// A suspended cluster is recovered by the control plane, which activates it only
// once its nodes are back. A document's request would replace that activation
// and skip the check, so the document waits and asks for nothing.
//
// Regression: review of simplyblock-operator#1350.
func TestASuspendedClusterIsLeftToTheControlPlane(t *testing.T) {
	for _, tc := range []struct {
		name, recovered string
		asked           int
	}{
		{"the control plane brings it back", utils.ClusterStatusActive, 0},
		{"it is unready afterward", utils.ClusterStatusUnready, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, r := anExpandedDocument(t, simplyblockv1alpha2.StorageNodePhaseOnline)
			withClusterStatus(t, r, utils.ClusterStatusSuspended)

			done, err := r.activateCluster(context.Background(), config)
			if err != nil {
				t.Fatalf("activate: %v", err)
			}
			if n := activationsAsked(t, r); done || n != 0 {
				t.Errorf("done = %v with %d operations raised, want the document waiting with none", done, n)
			}
			if !emitted(r, AwaitingClusterRecovery) {
				t.Error("the document does not say what it waits for")
			}

			withClusterStatus(t, r, tc.recovered)
			if done, err := r.activateCluster(context.Background(), config); err != nil || !done {
				t.Fatalf("activate after the recovery: done = %v, err = %v", done, err)
			}
			if n := activationsAsked(t, r); n != tc.asked {
				t.Errorf("%d operations raised after the recovery, want %d", n, tc.asked)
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
}

// Names are joined with a hyphen and may hold one, so the joined name alone
// does not say where the document's name ends: document a-b with cluster c
// and document a with cluster b-c read the same. Nor does it differ from the
// old name of a cluster called <document>-<cluster>. The hash of the two is
// what tells them apart, so every name carries it.
func TestARequestNameIsNotSharedByAnotherDocumentOrAnOldName(t *testing.T) {
	if activationRequestName("a-b", "c") == activationRequestName("a", "b-c") {
		t.Error("document a-b of cluster c and document a of cluster b-c share a request name")
	}
	name := activationRequestName("growth", theCluster)
	if name == legacyActivationRequestName("growth-"+theCluster) {
		t.Errorf("the request name %q is the old name of cluster growth-%s", name, theCluster)
	}
	if !strings.HasPrefix(name, "growth-"+theCluster+"-") {
		t.Errorf("the name %q does not start with its document and cluster", name)
	}
}

// Regression: review of simplyblock-operator#1342. A create that finds the
// name taken was counted as the document's own request from an earlier pass.
// It can be an object the read did not show and the document does not control,
// so the step is done only once the object is read and is the document's.
func TestACreateThatFindsTheNameTakenIsNotTakenForTheDocumentsOwn(t *testing.T) {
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
	// The first read of the name does not show it, as a cache behind would.
	hidden := true
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(
			ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
		) error {
			if _, isOps := obj.(*simplyblockv1alpha2.StorageClusterOps); isOps && key.Name == theDocumentsRequest && hidden {
				hidden = false
				return apierrors.NewNotFound(schema.GroupResource{Resource: "storageclusterops"}, key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if done {
		t.Error("the step finished on an object the document does not control")
	}
	if !emitted(r, ActivationRequestTaken) {
		t.Error("the document does not say what holds its request's name")
	}
}
