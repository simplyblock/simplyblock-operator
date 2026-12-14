// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for deleting a v1alpha1 BackupPolicy: when the finalizer may be
// released. They sit beside the legacy controller's other unit tests and use
// the same spec-checked mock control plane.

package backup

import (
	"context"
	"net/http"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	webapimock "github.com/simplyblock/simplyblock-operator/internal/webapi/mock"
)

const (
	deletionClusterUUID = "cluster-uuid-policy-delete"
	deletionPolicyName  = "policy-delete"
	deletionPolicyID    = "policy-id-delete"
	deletionLvolID      = "lvol-delete"
)

func deletionPoliciesPath() string {
	return "/api/v2/clusters/" + deletionClusterUUID + "/backups/backup-policies/"
}

func deletionPolicyPath() string {
	return deletionPoliciesPath() + deletionPolicyID
}

// deletionMock is a spec-checked control plane pointed at by the webapi client.
func deletionMock(t *testing.T) *webapimock.SpecServer {
	t.Helper()
	mock := webapimock.NewSpecServerFromFile(t, "../../../../shared/openapi.json", false)
	t.Cleanup(mock.Close)
	t.Setenv("SIMPLYBLOCK_WEBAPI_BASE_URL", mock.URL())
	return mock
}

// deletingBackupPolicy is the policy with a deletion requested and the given
// status.
func deletingBackupPolicy(status simplyblockv1alpha1.BackupPolicyStatus) *simplyblockv1alpha1.BackupPolicy {
	now := metav1.Now()
	policy := testBackupPolicyCR(deletionPolicyName)
	policy.DeletionTimestamp = &now
	policy.Status = status
	return policy
}

func reconcileBackupPolicy(t *testing.T, r *BackupPolicyReconciler) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{
		Namespace: testBackupPolicyNamespace, Name: deletionPolicyName,
	}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

// backupPolicyReleased reports whether the finalizer is gone, which with a
// deletion requested means the object is gone too.
func backupPolicyReleased(t *testing.T, r *BackupPolicyReconciler) bool {
	t.Helper()
	var policy simplyblockv1alpha1.BackupPolicy
	err := r.Get(context.Background(), client.ObjectKey{
		Namespace: testBackupPolicyNamespace, Name: deletionPolicyName,
	}, &policy)
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return !controllerutil.ContainsFinalizer(&policy, backupPolicyFinalizer)
}

func requested(mock *webapimock.SpecServer, method, path string) bool {
	for _, req := range mock.Requests() {
		if req.Method == method && req.Path == path {
			return true
		}
	}
	return false
}

// Regression: #134. A policy whose id never reached its status was deleted
// with its finalizer released and no call to the control plane, leaving the
// backend policy and its attachments orphaned. The id is recovered by name.
func TestBackupPolicyDeletionFindsAnUnrecordedPolicyByName(t *testing.T) {
	mock := deletionMock(t)
	mock.Register(http.MethodGet, deletionPoliciesPath(), webapimock.RouteResponse{
		Status: http.StatusOK,
		Body:   backupPolicyListJSON(backupPolicyAPIResponse{ID: deletionPolicyID, Name: deletionPolicyName}),
	})
	mock.Register(http.MethodDelete, deletionPolicyPath(), webapimock.RouteResponse{Status: http.StatusOK, Body: `true`})

	r := newBackupPolicyTestReconciler(t,
		deletingBackupPolicy(simplyblockv1alpha1.BackupPolicyStatus{ClusterUUID: deletionClusterUUID}),
		testCluster(testBackupPolicyClusterName, deletionClusterUUID),
	)
	reconcileBackupPolicy(t, r)

	if !requested(mock, http.MethodDelete, deletionPolicyPath()) {
		t.Errorf("requests %+v, want the policy found by name deleted", mock.Requests())
	}
	if !backupPolicyReleased(t, r) {
		t.Error("the finalizer was kept after the policy was deleted")
	}
}

// Regression: #134. A control plane that could not be asked whether the
// policy exists let the deletion through, so a policy that did exist was
// orphaned. The deletion has to wait, and say why.
func TestBackupPolicyDeletionHoldsWhileTheControlPlaneCannotBeAsked(t *testing.T) {
	mock := deletionMock(t)
	mock.Register(http.MethodGet, deletionPoliciesPath(), webapimock.RouteResponse{
		Status: http.StatusServiceUnavailable, Body: `{"detail":"unavailable"}`,
	})

	r := newBackupPolicyTestReconciler(t,
		deletingBackupPolicy(simplyblockv1alpha1.BackupPolicyStatus{}),
		testCluster(testBackupPolicyClusterName, deletionClusterUUID),
	)
	res := reconcileBackupPolicy(t, r)

	if backupPolicyReleased(t, r) {
		t.Fatal("the finalizer was released while the control-plane policy could not be ruled out")
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("result %+v, want a requeue so the deletion is retried", res)
	}
	if seen := drainEvents(r.Recorder); !containsEvent(seen, eventReasonPolicyCleanupBlocked) {
		t.Errorf("events %v, want one carrying %s", seen, eventReasonPolicyCleanupBlocked)
	}
	if got := getBackupPolicyByName(t, r).Status.Message; got == "" {
		t.Error("status.message is empty, want it to say what the deletion is waiting for")
	}
}

// A recorded policy and its lvols are detached and deleted, and then the
// object is let go.
func TestBackupPolicyDeletionReleasesOnceTheCleanupSucceeded(t *testing.T) {
	mock := deletionMock(t)
	mock.Register(http.MethodPost, deletionPolicyPath()+"/detach", webapimock.RouteResponse{Status: http.StatusOK, Body: `true`})
	mock.Register(http.MethodDelete, deletionPolicyPath(), webapimock.RouteResponse{Status: http.StatusOK, Body: `true`})

	r := newBackupPolicyTestReconciler(t,
		deletingBackupPolicy(simplyblockv1alpha1.BackupPolicyStatus{
			ClusterUUID:   deletionClusterUUID,
			PolicyID:      deletionPolicyID,
			AttachedLvols: []simplyblockv1alpha1.AttachedLvol{attachedLvol(testBackupPolicyNamespace, "pvc", deletionLvolID)},
		}),
		testCluster(testBackupPolicyClusterName, deletionClusterUUID),
	)
	reconcileBackupPolicy(t, r)

	if !requested(mock, http.MethodPost, deletionPolicyPath()+"/detach") {
		t.Errorf("requests %+v, want the attached lvol detached", mock.Requests())
	}
	if !requested(mock, http.MethodDelete, deletionPolicyPath()) {
		t.Errorf("requests %+v, want the policy deleted", mock.Requests())
	}
	if !backupPolicyReleased(t, r) {
		t.Error("the finalizer was kept after the cleanup succeeded")
	}
}

// A policy the control plane has never heard of has nothing to clean up.
func TestBackupPolicyDeletionReleasesAPolicyThatWasNeverCreated(t *testing.T) {
	mock := deletionMock(t)
	mock.Register(http.MethodGet, deletionPoliciesPath(), webapimock.RouteResponse{Status: http.StatusOK, Body: `[]`})

	r := newBackupPolicyTestReconciler(t,
		deletingBackupPolicy(simplyblockv1alpha1.BackupPolicyStatus{}),
		testCluster(testBackupPolicyClusterName, deletionClusterUUID),
	)
	reconcileBackupPolicy(t, r)

	if requested(mock, http.MethodDelete, deletionPolicyPath()) {
		t.Errorf("requests %+v, want no delete: the control plane holds no such policy", mock.Requests())
	}
	if !backupPolicyReleased(t, r) {
		t.Error("the finalizer was kept for a policy that never existed in the control plane")
	}
}

// Regression: #134. The fix must not wedge the deletion of a policy whose
// cluster is gone. A deleted StorageCluster took its backend cluster along,
// and a control plane asked about it refuses forever. The finalizer goes
// without the call.
func TestBackupPolicyDeletionReleasesWhenTheClusterIsGone(t *testing.T) {
	mock := deletionMock(t)
	mock.Register(http.MethodDelete, deletionPolicyPath(), webapimock.RouteResponse{
		Status: http.StatusUnauthorized, Body: `{"detail":"unauthorized"}`,
	})
	mock.Register(http.MethodPost, deletionPolicyPath()+"/detach", webapimock.RouteResponse{
		Status: http.StatusUnauthorized, Body: `{"detail":"unauthorized"}`,
	})

	// No StorageCluster: it was deleted, and its backend cluster with it.
	r := newBackupPolicyTestReconciler(t,
		deletingBackupPolicy(simplyblockv1alpha1.BackupPolicyStatus{
			ClusterUUID:   deletionClusterUUID,
			PolicyID:      deletionPolicyID,
			AttachedLvols: []simplyblockv1alpha1.AttachedLvol{attachedLvol(testBackupPolicyNamespace, "pvc", deletionLvolID)},
		}),
	)
	res := reconcileBackupPolicy(t, r)

	if !backupPolicyReleased(t, r) {
		t.Fatalf("the finalizer was kept (result %+v) for a policy whose cluster no longer exists", res)
	}
}

func getBackupPolicyByName(t *testing.T, r *BackupPolicyReconciler) *simplyblockv1alpha1.BackupPolicy {
	t.Helper()
	return getBackupPolicy(t, r.Client, &simplyblockv1alpha1.BackupPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: testBackupPolicyNamespace, Name: deletionPolicyName},
	})
}
