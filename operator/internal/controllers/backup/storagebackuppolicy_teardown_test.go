// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for deleting a StorageBackupPolicy: when the finalizer may be released.
//
// They live apart from the selector tests because the question is a different
// one. The finalizer is the only thing that keeps the object open while the
// control-plane policy and its attachments still exist, so releasing it early
// leaves a policy taking copies nothing in Kubernetes accounts for, and holding
// it forever leaves an object nobody can delete.

package backup

import (
	"context"
	"errors"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/simplyblock/atlas/controlplane"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// unreachableBackups is a control plane that answers nothing for the clusters
// named in down, the way a control plane that cannot be reached, or one whose
// cluster went away along with the secret that authenticated to it, answers.
type unreachableBackups struct {
	*memberBackups
	down map[string]bool
}

var errControlPlaneDown = errors.New("the control plane could not be reached")

func (u *unreachableBackups) ListBackupPolicies(ctx context.Context, cluster string) ([]controlplane.BackupPolicy, error) {
	if u.down[cluster] {
		return nil, errControlPlaneDown
	}
	return u.memberBackups.ListBackupPolicies(ctx, cluster)
}

func (u *unreachableBackups) BackupPolicyByName(ctx context.Context, cluster, name string) (controlplane.BackupPolicy, error) {
	if u.down[cluster] {
		return controlplane.BackupPolicy{}, errControlPlaneDown
	}
	return u.memberBackups.BackupPolicyByName(ctx, cluster, name)
}

func (u *unreachableBackups) DeleteBackupPolicy(ctx context.Context, cluster, policy string) error {
	if u.down[cluster] {
		return errControlPlaneDown
	}
	return u.memberBackups.DeleteBackupPolicy(ctx, cluster, policy)
}

func (u *unreachableBackups) DetachBackupPolicy(ctx context.Context, cluster, policy, volume string) error {
	if u.down[cluster] {
		return errControlPlaneDown
	}
	return u.memberBackups.DetachBackupPolicy(ctx, cluster, policy, volume)
}

// deletingPolicy is the policy with a deletion requested and the given status.
func deletingPolicy(status simplyblockv1alpha2.StorageBackupPolicyStatus) *simplyblockv1alpha2.StorageBackupPolicy {
	now := metav1.Now()
	policy := policyObject(&metav1.LabelSelector{MatchLabels: map[string]string{"backup": "nightly"}})
	policy.DeletionTimestamp = &now
	policy.Status = status
	return policy
}

// policyReleased reports whether the finalizer is gone, which with a deletion
// requested means the object is gone too.
func policyReleased(t *testing.T, r *StorageBackupPolicyReconciler) bool {
	t.Helper()
	var policy simplyblockv1alpha2.StorageBackupPolicy
	err := r.Get(context.Background(), policyRequest().NamespacedName, &policy)
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return !controllerutil.ContainsFinalizer(&policy, policyFinalizer)
}

// Regression: #134. A policy whose id never reached its status (the status
// write lost a race with the create) was deleted with its finalizer released
// and no call to the control plane, leaving the backend policy and its
// attachments taking copies nothing in Kubernetes accounted for.
func TestDeletingAPolicyWhoseIDWasNeverRecordedFindsItByName(t *testing.T) {
	api := newMemberBackups()
	api.policies[testClusterID] = []controlplane.BackupPolicy{{ID: testPolicyID, Name: "nightly"}}
	r := policyReconciler(t, api, testClusterObject(), deletingPolicy(simplyblockv1alpha2.StorageBackupPolicyStatus{}))

	if _, err := r.Reconcile(context.Background(), policyRequest()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if !slices.Equal(api.deleted, []string{testClusterID + "/" + testPolicyID}) {
		t.Errorf("deleted %v, want the policy found by its name", api.deleted)
	}
	if !policyReleased(t, r) {
		t.Error("the finalizer was kept after the policy was deleted")
	}
}

// Regression: #134. A claim recorded as attached with no policy id beside it
// was skipped, so the attachment outlived the object.
func TestDeletingAPolicyDetachesAClaimWhoseIDWasNeverRecorded(t *testing.T) {
	api := newMemberBackups()
	api.policies[testClusterID] = []controlplane.BackupPolicy{{ID: testPolicyID, Name: "nightly"}}
	policy := deletingPolicy(simplyblockv1alpha2.StorageBackupPolicyStatus{
		AttachedClaims: []simplyblockv1alpha2.AttachedClaim{
			{Name: "covered", LvolID: testLvolID, ClusterID: testClusterID},
		},
	})
	r := policyReconciler(t, api, testClusterObject(), policy)

	if _, err := r.Reconcile(context.Background(), policyRequest()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if !slices.Equal(api.detached, []string{testClusterID + "/" + testPolicyID + "/" + testLvolID}) {
		t.Errorf("detached %v, want the covered claim detached from the policy found by name", api.detached)
	}
	if !policyReleased(t, r) {
		t.Error("the finalizer was kept after the policy was torn down")
	}
}

// Regression: #134. A control plane that could not be asked whether the
// policy exists let the deletion through, so a policy that did exist was
// orphaned. The deletion has to wait, and say why.
func TestDeletingAPolicyHoldsWhileTheControlPlaneCannotBeAsked(t *testing.T) {
	api := &unreachableBackups{memberBackups: newMemberBackups(), down: map[string]bool{testClusterID: true}}
	rec := testRecorder()
	r := policyReconciler(t, api, testClusterObject(), deletingPolicy(simplyblockv1alpha2.StorageBackupPolicyStatus{}))
	r.Recorder = rec

	res, err := r.Reconcile(context.Background(), policyRequest())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if policyReleased(t, r) {
		t.Fatal("the finalizer was released while the control-plane policy could not be ruled out")
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("result %+v, want a requeue so the deletion is retried", res)
	}
	if seen := drainEvents(rec); !containsEvent(seen, ReasonPolicyCleanupBlocked) {
		t.Errorf("events %v, want one carrying %s", seen, ReasonPolicyCleanupBlocked)
	}
	if message := readPolicy(t, r).Status.Message; message == "" {
		t.Error("status.message is empty, want it to say what the deletion is waiting for")
	}
}

// A recorded policy and its claims are detached and deleted, and then the
// object is let go.
func TestDeletingAPolicyReleasesItOnceTheCleanupSucceeded(t *testing.T) {
	api := newMemberBackups()
	r := policyReconciler(t, api, testClusterObject(), deletingPolicy(simplyblockv1alpha2.StorageBackupPolicyStatus{
		ClusterID: testClusterID,
		PolicyID:  testPolicyID,
		AttachedClaims: []simplyblockv1alpha2.AttachedClaim{
			{Name: "covered", LvolID: testLvolID},
		},
	}))

	if _, err := r.Reconcile(context.Background(), policyRequest()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if !slices.Equal(api.detached, []string{testClusterID + "/" + testPolicyID + "/" + testLvolID}) {
		t.Errorf("detached %v, want the covered claim", api.detached)
	}
	if !slices.Equal(api.deleted, []string{testClusterID + "/" + testPolicyID}) {
		t.Errorf("deleted %v, want the recorded policy", api.deleted)
	}
	if !policyReleased(t, r) {
		t.Error("the finalizer was kept after the cleanup succeeded")
	}
}

// A policy the control plane has never heard of has nothing to clean up, and
// its deletion goes through without one.
func TestDeletingAPolicyThatWasNeverCreatedReleasesIt(t *testing.T) {
	api := newMemberBackups()
	r := policyReconciler(t, api, testClusterObject(), deletingPolicy(simplyblockv1alpha2.StorageBackupPolicyStatus{}))

	if _, err := r.Reconcile(context.Background(), policyRequest()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if len(api.deleted) != 0 {
		t.Errorf("deleted %v, want nothing: the control plane holds no such policy", api.deleted)
	}
	if !policyReleased(t, r) {
		t.Error("the finalizer was kept for a policy that never existed in the control plane")
	}
}

// Regression: #134. The fix must not wedge the deletion of a policy whose
// cluster is gone. A deleted StorageCluster took its backend cluster, and the
// policies and attachments in it, along, and a control plane asked about it
// answers with an error forever. The finalizer goes without the call.
func TestDeletingAPolicyWhoseClusterIsGoneReleasesIt(t *testing.T) {
	api := &unreachableBackups{memberBackups: newMemberBackups(), down: map[string]bool{testClusterID: true}}
	r := policyReconciler(t, api, deletingPolicy(simplyblockv1alpha2.StorageBackupPolicyStatus{
		ClusterID: testClusterID,
		PolicyID:  testPolicyID,
		AttachedClaims: []simplyblockv1alpha2.AttachedClaim{
			{Name: "covered", LvolID: testLvolID, ClusterID: testClusterID},
		},
	}))

	res, err := r.Reconcile(context.Background(), policyRequest())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if !policyReleased(t, r) {
		t.Fatalf("the finalizer was kept (result %+v) for a policy whose cluster no longer exists", res)
	}
}

// A supercluster's member that is gone is skipped, and a member that is still
// there is cleaned up. Losing one member does not orphan the other's policy.
func TestDeletingASuperclusterPolicySkipsOnlyTheMemberThatIsGone(t *testing.T) {
	api := &unreachableBackups{memberBackups: newMemberBackups(), down: map[string]bool{memberBID: true}}
	objects := backupSuperclusterObjects()
	// Drop member b, which went away with its backend cluster, and the policy,
	// which is added back below in its deleting state.
	kept := objects[:2]
	policy := deletingPolicy(simplyblockv1alpha2.StorageBackupPolicyStatus{
		Members: []simplyblockv1alpha2.BackupPolicyMemberStatus{
			{Cluster: memberAName, ClusterID: memberAID, PolicyID: "policy-aaaa"},
			{Cluster: memberBName, ClusterID: memberBID, PolicyID: "policy-bbbb"},
		},
	})
	policy.Spec.ClusterRef = backupSupercluster
	r := policyReconciler(t, api, append(kept, policy)...)

	if _, err := r.Reconcile(context.Background(), policyRequest()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if !slices.Equal(api.deleted, []string{memberAID + "/policy-aaaa"}) {
		t.Errorf("deleted %v, want the policy in the member that is still there", api.deleted)
	}
	if !policyReleased(t, r) {
		t.Error("the finalizer was kept although every member that still exists was cleaned up")
	}
}
