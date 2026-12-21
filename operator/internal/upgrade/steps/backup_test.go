// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for §16.2's two backup conversions.
//
// The one that matters is the policy copy's membership. A registered
// BackupPolicy covers the claims that carry an annotation naming it, and a
// StorageBackupPolicy covers the ones a label selector matches, so a copy that
// carried the schedule and lost the membership would leave an installation with
// a policy that looks right and backs up nothing. That failure is silent, which
// is exactly why it is asserted here rather than left to a review.

package steps

import (
	"context"
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/simplyblock/simplyblock-operator/internal/webhook"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/retired"
)

// runMigrate drives §16's steps the way the migrate phase does.
func runMigrate(t *testing.T, scope *upgrade.Scope) error {
	t.Helper()

	catalog := upgrade.NewCatalog()
	catalog.Steps.MustRegister(copyBackupPolicies{}, absorbBackupRestores{})
	return upgrade.NewRunner(catalog, scope).ApplyAll(t.Context(), upgrade.StageMigrate)
}

func nightlyPolicy() *retired.BackupPolicy {
	return &retired.BackupPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: testPolicyName, Namespace: "simplyblock"},
		Spec: retired.BackupPolicySpec{
			ClusterName: "production",
			Schedule:    "24h,7",
			MaxAge:      "30d",
			MaxVersions: 7,
		},
	}
}

// The copy carries the schedule and the membership, and the membership moves
// from an annotation to the label a selector can match.
func TestCopyBackupPoliciesTurnsTheAnnotationIntoASelectorAndALabel(t *testing.T) {
	covered := claim("simplyblock", "data", map[string]string{
		"storage.simplyblock.io/backup-policy": testPolicyName,
	})
	other := claim("simplyblock", "unrelated", nil)

	scope := migration(t, nightlyPolicy(), covered, other)
	if err := runMigrate(t, scope); err != nil {
		t.Fatalf("ApplyAll: %v", err)
	}

	var copied simplyblockv1alpha2.StorageBackupPolicy
	if err := scope.Client.Get(t.Context(),
		client.ObjectKey{Name: testPolicyName, Namespace: "simplyblock"}, &copied); err != nil {
		t.Fatalf("the policy was not copied: %v", err)
	}
	if copied.Spec.ClusterRef != "production" || copied.Spec.Schedule != "24h,7" {
		t.Errorf("spec = %+v, want the original's cluster and schedule", copied.Spec)
	}
	// the v1alpha1 caps are not copied: the v1alpha2 policy states its
	// retention in the schedule alone, and the operator derives the caps
	if copied.Spec.Schedule != "24h,7" {
		t.Errorf("schedule = %q, want the policy's schedule", copied.Spec.Schedule)
	}
	if copied.Spec.ClaimSelector == nil ||
		copied.Spec.ClaimSelector.MatchLabels["storage.simplyblock.io/backup-policy"] != testPolicyName {
		t.Fatalf("claimSelector = %+v, want it to match the policy's own label", copied.Spec.ClaimSelector)
	}

	var labeled corev1.PersistentVolumeClaim
	if err := scope.Client.Get(t.Context(),
		client.ObjectKey{Name: "data", Namespace: "simplyblock"}, &labeled); err != nil {
		t.Fatal(err)
	}
	if got := labeled.Labels["storage.simplyblock.io/backup-policy"]; got != testPolicyName {
		t.Errorf("the covered claim's label = %q, want nightly", got)
	}

	var untouched corev1.PersistentVolumeClaim
	if err := scope.Client.Get(t.Context(),
		client.ObjectKey{Name: "unrelated", Namespace: "simplyblock"}, &untouched); err != nil {
		t.Fatal(err)
	}
	if _, labeledToo := untouched.Labels["storage.simplyblock.io/backup-policy"]; labeledToo {
		t.Error("a claim the policy never covered was labeled into it")
	}
}

// A claim annotated before the key rewrite ran still carries the old spelling,
// and it is covered today. Reading only the new key would drop it from the
// policy and stop its backups.
func TestCopyBackupPoliciesReadsEverySpellingOfTheMembershipKey(t *testing.T) {
	for _, spelling := range []string{
		"storage.simplyblock.io/backup-policy",
		"simplyblock.io/backup-policy",
		"simplybk/backup-policy",
	} {
		t.Run(spelling, func(t *testing.T) {
			covered := claim("simplyblock", "data", map[string]string{spelling: testPolicyName})
			scope := migration(t, nightlyPolicy(), covered)
			if err := runMigrate(t, scope); err != nil {
				t.Fatalf("ApplyAll: %v", err)
			}

			var labeled corev1.PersistentVolumeClaim
			if err := scope.Client.Get(t.Context(),
				client.ObjectKey{Name: "data", Namespace: "simplyblock"}, &labeled); err != nil {
				t.Fatal(err)
			}
			if got := labeled.Labels["storage.simplyblock.io/backup-policy"]; got != testPolicyName {
				t.Errorf("a claim annotated %s was not labeled: %q", spelling, got)
			}
		})
	}
}

// A rerun describes nothing for a policy it already copied, which is what makes
// a plan the outstanding work rather than what was originally intended.
func TestCopyBackupPoliciesIsIdempotent(t *testing.T) {
	scope := migration(t, nightlyPolicy(),
		claim("simplyblock", "data", map[string]string{"storage.simplyblock.io/backup-policy": testPolicyName}))

	if err := runMigrate(t, scope); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	if err := runMigrate(t, scope); err != nil {
		t.Fatalf("the second run: %v", err)
	}

	subject := upgrade.Subject{Ref: scope.Ref(nightlyPolicy()), Object: nightlyPolicy()}
	action, err := (copyBackupPolicies{}).Describe(t.Context(), scope, subject)
	if err != nil {
		t.Fatal(err)
	}
	if action != nil {
		t.Errorf("a policy that was already copied still describes work: %v", action)
	}
}

func finishedRestore(phase string) *retired.BackupRestore {
	return &retired.BackupRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "restore-1", Namespace: "simplyblock"},
		Spec: retired.BackupRestoreSpec{
			ClusterName: "production",
			BackupRef:   retired.BackupRef{Name: "backup-1"},
			TargetPool:  "pool-a",
		},
		Status: retired.BackupRestoreStatus{
			Phase:          phase,
			ClusterUUID:    "cluster-uuid",
			BackupID:       "backup-uuid",
			RestoredLvolID: "lvol-uuid",
			PoolName:       "pool-a",
			PVCName:        "restored-claim",
		},
	}
}

// The absorbed operation is a record of work that has already happened, so it
// is written terminal. Creating it in Pending would hand a finished restore to
// a controller that would run it again, which is a second volume and a claim
// that already exists.
func TestAbsorbBackupRestoresWritesTheOperationTerminal(t *testing.T) {
	scope := migration(t, finishedRestore(retired.RestorePhaseDone))
	if err := runMigrate(t, scope); err != nil {
		t.Fatalf("ApplyAll: %v", err)
	}

	var absorbed simplyblockv1alpha2.StorageBackupOps
	if err := scope.Client.Get(t.Context(),
		client.ObjectKey{Name: "restore-1", Namespace: "simplyblock"}, &absorbed); err != nil {
		t.Fatalf("the restore was not absorbed: %v", err)
	}

	if absorbed.Spec.Action != simplyblockv1alpha2.StorageBackupOpsActionRestore {
		t.Errorf("action = %q, want Restore", absorbed.Spec.Action)
	}
	if absorbed.Spec.BackupRef.Name != "backup-1" || absorbed.Spec.Restore.TargetPool != "pool-a" {
		t.Errorf("spec = %+v, want the backup and pool the restore named", absorbed.Spec)
	}
	if absorbed.Spec.Restore.ClaimName != "restored-claim" {
		t.Errorf("claim = %q, want the claim the restore produced", absorbed.Spec.Restore.ClaimName)
	}
	if absorbed.Status.Phase != simplyblockv1alpha2.StorageBackupOpsPhaseSucceeded {
		t.Errorf("phase = %q, want Succeeded", absorbed.Status.Phase)
	}
	if absorbed.Status.RestoredLvolID != "lvol-uuid" {
		t.Errorf("restoredLvolID = %q, want what the restore produced", absorbed.Status.RestoredLvolID)
	}
}

func TestAbsorbBackupRestoresCarriesAFailureAsAFailure(t *testing.T) {
	scope := migration(t, finishedRestore(retired.RestorePhaseFailed))
	if err := runMigrate(t, scope); err != nil {
		t.Fatalf("ApplyAll: %v", err)
	}

	var absorbed simplyblockv1alpha2.StorageBackupOps
	if err := scope.Client.Get(t.Context(),
		client.ObjectKey{Name: "restore-1", Namespace: "simplyblock"}, &absorbed); err != nil {
		t.Fatal(err)
	}
	if absorbed.Status.Phase != simplyblockv1alpha2.StorageBackupOpsPhaseFailed {
		t.Errorf("phase = %q, want Failed", absorbed.Status.Phase)
	}
}

// A running restore has no step to be put on in the new kind, because the step
// machine did not exist when it started. Refusing here is what stops a skipped
// preflight check turning into a half-converted operation.
func TestAbsorbBackupRestoresRefusesOneStillRunning(t *testing.T) {
	running := finishedRestore(retired.RestorePhaseInProgress)
	scope := migration(t, running)

	subject := upgrade.Subject{Ref: scope.Ref(running), Object: running}
	if err := (absorbBackupRestores{}).Validate(t.Context(), scope, subject); err == nil {
		t.Error("a running restore was admitted for absorption")
	}
}

// The absorbed record has to survive the admission its own kind imposes, and the
// fake client in these tests does not run it. That gap is exactly how this was
// missed: a successful legacy restore has already produced the claim the
// operation names, which StorageBackupOpsValidator reads as the adoption it
// refuses, so the migration could not have absorbed a single terminal record on
// a live cluster.
//
// The validator is driven directly here rather than through a client, which is
// the only way to assert admission from a package that does not deploy it.
func TestAnAbsorbedRestorePassesTheAdmissionItsOwnKindImposes(t *testing.T) {
	scope := migration(t, finishedRestore(retired.RestorePhaseDone))
	if err := runMigrate(t, scope); err != nil {
		t.Fatalf("ApplyAll: %v", err)
	}

	var absorbed simplyblockv1alpha2.StorageBackupOps
	if err := scope.Client.Get(t.Context(),
		client.ObjectKey{Name: "restore-1", Namespace: "simplyblock"}, &absorbed); err != nil {
		t.Fatal(err)
	}

	if !simplyblockv1alpha2.IsHistoricalRecord(&absorbed) {
		t.Fatal("the absorbed record carries no historical-record marker, so admission would refuse " +
			"it and the controller would run the restore a second time")
	}

	raw, err := json.Marshal(&absorbed)
	if err != nil {
		t.Fatal(err)
	}
	validator := &webhook.StorageBackupOpsValidator{
		// Deliberately empty: the record names a backup, a pool, and a cluster
		// that a migrated installation may no longer have, and it still has to
		// be admitted.
		Client: fake.NewClientBuilder().WithScheme(absorbedScheme(t)).Build(),
	}
	resp := validator.Handle(t.Context(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Namespace: "simplyblock",
			Object:    runtime.RawExtension{Raw: raw},
		},
	})
	if !resp.Allowed {
		t.Errorf("admission refused the absorbed record: %s", resp.Result.Message)
	}
}

// absorbedScheme is the scheme the validator's client needs, which is only the
// kinds it reads.
func absorbedScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		simplyblockv1alpha1.AddToScheme,
		retired.AddToScheme,
		simplyblockv1alpha2.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("build the scheme: %v", err)
		}
	}
	return s
}

var _ client.Object = (*simplyblockv1alpha2.StorageBackupOps)(nil)

// runRetire drives the copy and then the retirement, in their phases.
func runRetire(t *testing.T, scope *upgrade.Scope) error {
	t.Helper()

	catalog := upgrade.NewCatalog()
	catalog.Steps.MustRegister(copyBackupPolicies{}, retireBackupPolicies{})
	return upgrade.NewRunner(catalog, scope).ApplyAll(t.Context(), upgrade.StageMigrate)
}

// Regression: GitHub #269. The copy left the original in place with the
// retired controller's finalizer on it, and with that controller gone nothing
// ever released it, so the original could not be deleted.
func TestRetireBackupPoliciesReleasesTheFinalizerAndDeletesTheOriginal(t *testing.T) {
	policy := nightlyPolicy()
	policy.Finalizers = []string{"storage.simplyblock.io/backuppolicy-finalizer"}
	scope := migration(t, policy,
		claim("simplyblock", "data", map[string]string{"storage.simplyblock.io/backup-policy": testPolicyName}))

	if err := runRetire(t, scope); err != nil {
		t.Fatalf("ApplyAll: %v", err)
	}

	var original retired.BackupPolicy
	err := scope.Client.Get(t.Context(), client.ObjectKey{Name: testPolicyName, Namespace: "simplyblock"}, &original)
	if !apierrors.IsNotFound(err) {
		t.Errorf("the original is still there (finalizers %v, err %v)", original.Finalizers, err)
	}
	var copied simplyblockv1alpha2.StorageBackupPolicy
	if err := scope.Client.Get(t.Context(),
		client.ObjectKey{Name: testPolicyName, Namespace: "simplyblock"}, &copied); err != nil {
		t.Errorf("the copy is gone with the original: %v", err)
	}
}

// The original is the only record of what the policy covered until its copy
// exists, so it is not retired before then.
func TestRetireBackupPoliciesRefusesAPolicyThatWasNotCopied(t *testing.T) {
	policy := nightlyPolicy()
	scope := migration(t, policy)

	err := (retireBackupPolicies{}).Validate(t.Context(), scope,
		upgrade.Subject{Ref: scope.Ref(policy), Object: policy})
	if err == nil {
		t.Fatal("Validate accepted retiring a policy that has no StorageBackupPolicy copy")
	}
}

// TestRetireBackupPoliciesNeverDeletesWhileTheLegacyControllerHoldsTheFinalizer.
// migrate runs on the source release, whose BackupPolicy controller adds its
// finalizer back to a policy that lacks it. A delete that lands after that
// hands the controller a policy marked for deletion, and its deletion handler
// detaches the backend policy the copy adopted and deletes it.
//
// Regression: GitHub #269.
func TestRetireBackupPoliciesNeverDeletesWhileTheLegacyControllerHoldsTheFinalizer(t *testing.T) {
	policy := nightlyPolicy()
	policy.Finalizers = []string{legacyPolicyFinalizer}
	scope := migration(t, policy,
		claim("simplyblock", "data", map[string]string{"storage.simplyblock.io/backup-policy": testPolicyName}))

	finalizerBack, deletedWhileHeld := false, false
	key := client.ObjectKey{Name: testPolicyName, Namespace: "simplyblock"}
	scope.Client = interceptor.NewClient(scope.Client.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := c.Update(ctx, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*retired.BackupPolicy); !ok || finalizerBack {
				return nil
			}
			// The legacy controller reconciles the update and adds its
			// finalizer back.
			finalizerBack = true
			var held retired.BackupPolicy
			if err := c.Get(ctx, key, &held); err != nil {
				return err
			}
			controllerutil.AddFinalizer(&held, legacyPolicyFinalizer)
			return c.Update(ctx, &held)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*retired.BackupPolicy); ok {
				var current retired.BackupPolicy
				if err := c.Get(ctx, key, &current); err == nil &&
					controllerutil.ContainsFinalizer(&current, legacyPolicyFinalizer) {
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					guarded := options.Preconditions != nil && options.Preconditions.ResourceVersion != nil &&
						*options.Preconditions.ResourceVersion != current.ResourceVersion
					if !guarded {
						deletedWhileHeld = true
					}
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	if err := runRetire(t, scope); err != nil {
		t.Fatalf("ApplyAll: %v", err)
	}
	if !finalizerBack {
		t.Fatal("the legacy controller was never simulated, so the test proves nothing")
	}
	if deletedWhileHeld {
		t.Error("the policy was deleted while the legacy controller held its finalizer, " +
			"which runs the controller's deletion handler against the adopted backend policy")
	}
	var original retired.BackupPolicy
	if err := scope.Client.Get(t.Context(), key, &original); !apierrors.IsNotFound(err) {
		t.Errorf("the original is still there (finalizers %v, deleting %v, err %v)",
			original.Finalizers, original.DeletionTimestamp != nil, err)
	}
}
