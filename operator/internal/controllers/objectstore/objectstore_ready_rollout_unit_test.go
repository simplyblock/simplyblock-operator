// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A Ready ObjectStore keeps reading its Deployment (design-objectstore.md §6):
// pods no longer Available send it back to Provisioning, a rollout stuck past
// its progress deadline degrades it, and an ordinary rollout leaves it Ready.
// Deployment.status is fixture data, as in the phase-transition tests.

package objectstore

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// rolloutDeployment is the gateway Deployment with the given Available and
// Progressing conditions; progressReason is the Progressing condition's reason.
func rolloutDeployment(
	store *simplyblockv1alpha2.ObjectStore, available, progressing bool, progressReason string,
) *appsv1.Deployment {
	status := func(b bool) corev1.ConditionStatus {
		if b {
			return corev1.ConditionTrue
		}
		return corev1.ConditionFalse
	}
	d := availableDeployment(store, available, 1)
	d.Status.Conditions = append(d.Status.Conditions, appsv1.DeploymentCondition{
		Type: appsv1.DeploymentProgressing, Status: status(progressing), Reason: progressReason,
	})
	return d
}

// readyOpenShiftStore is a Ready store whose certificate is in place, so only
// the Deployment decides where a pass takes it.
func readyOpenShiftStore() (*simplyblockv1alpha2.ObjectStore, *corev1.Secret) {
	store := readyStore(utils.TLSProviderOpenShift)
	return store, servingSecret(store, utils.TLSProviderOpenShift)
}

// U-29: a Ready store whose Deployment is no longer Available returns to
// Provisioning, whose deadline degrades it if the pods never come back.
func TestAReadyStoreWhosePodsAreGoneProvisionsAgain(t *testing.T) {
	store, secret := readyOpenShiftStore()
	cli := newTestClient(t, store, secret, rolloutDeployment(store, false, true, "ReplicaSetUpdated"))

	got := reconcileStore(t, cli, store)

	if got.Status.Phase != osPhaseProvisioning {
		t.Errorf("phase = %q, want Provisioning", got.Status.Phase)
	}
	if got.Status.PhaseDeadline == nil {
		t.Error("Provisioning was entered without a deadline, so it never degrades")
	}
}

// U-30: a Ready store whose rollout is stuck past its progress deadline, old
// pods still serving, degrades and names the stuck rollout.
func TestAReadyStoreWithAStuckRolloutDegrades(t *testing.T) {
	store, secret := readyOpenShiftStore()
	cli := newTestClient(t, store, secret, rolloutDeployment(store, true, false, rolloutDeadlineExceeded))

	got := reconcileStore(t, cli, store)

	if got.Status.Phase != osPhaseDegraded {
		t.Errorf("phase = %q, want Degraded", got.Status.Phase)
	}
	cond := findCondition(got.Status.Conditions, conditionDeploymentProgressing)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != rolloutDeadlineExceeded {
		t.Errorf("%s condition = %+v, want False with reason %s", conditionDeploymentProgressing, cond, rolloutDeadlineExceeded)
	}
}

// U-31: a rollout in progress, pods Available, leaves a Ready store Ready.
func TestAReadyStoreStaysReadyThroughARollout(t *testing.T) {
	store, secret := readyOpenShiftStore()
	cli := newTestClient(t, store, secret, rolloutDeployment(store, true, true, "ReplicaSetUpdated"))

	if got := reconcileStore(t, cli, store); got.Status.Phase != osPhaseReady {
		t.Errorf("phase = %q, want Ready", got.Status.Phase)
	}
}

// U-32: a ProgressDeadlineExceeded the Deployment controller reported before
// it observed the current spec is stale, and leaves a Ready store Ready.
func TestAStaleStuckRolloutLeavesAReadyStoreReady(t *testing.T) {
	store, secret := readyOpenShiftStore()
	deployment := rolloutDeployment(store, true, false, rolloutDeadlineExceeded)
	deployment.Generation = 3
	deployment.Status.ObservedGeneration = 2
	cli := newTestClient(t, store, secret, deployment)

	if got := reconcileStore(t, cli, store); got.Status.Phase != osPhaseReady {
		t.Errorf("phase = %q, want Ready", got.Status.Phase)
	}
}

// U-33: a store Degraded because its pods were no longer Available returns to
// Provisioning once the Deployment is Available again, for example, after
// the node its only replica ran on came back. Nothing else changes in that case,
// so without reading the Deployment the store stays Degraded until someone
// edits it.
func TestAStoreDegradedOnItsDeploymentRecoversWhenThePodsReturn(t *testing.T) {
	degradedAt := time.Now().Add(-time.Minute)
	store := degradedStore(degradedAt, conditionDeploymentAvailable, "DeploymentNotAvailable",
		func(o *simplyblockv1alpha2.ObjectStore) { o.Spec.TLSProvider = utils.TLSProviderOpenShift })
	cli := newTestClient(t, store, servingSecret(store, utils.TLSProviderOpenShift),
		rolloutDeployment(store, true, true, "NewReplicaSetAvailable"))

	if got := reconcileStore(t, cli, store); got.Status.Phase != osPhaseProvisioning {
		t.Errorf("phase = %q, want Provisioning", got.Status.Phase)
	}
}

// U-34: a store Degraded on a stuck rollout returns to Provisioning once the
// rollout progresses again by itself, after a registry outage or a capacity
// shortage clears.
func TestAStoreDegradedOnAStuckRolloutRecoversWhenTheRolloutProgresses(t *testing.T) {
	degradedAt := time.Now().Add(-time.Minute)
	store := degradedStore(degradedAt, conditionDeploymentProgressing, rolloutDeadlineExceeded,
		func(o *simplyblockv1alpha2.ObjectStore) { o.Spec.TLSProvider = utils.TLSProviderOpenShift })
	cli := newTestClient(t, store, servingSecret(store, utils.TLSProviderOpenShift),
		rolloutDeployment(store, true, true, "NewReplicaSetAvailable"))

	if got := reconcileStore(t, cli, store); got.Status.Phase != osPhaseProvisioning {
		t.Errorf("phase = %q, want Provisioning", got.Status.Phase)
	}
}

// U-35: a store Degraded on a stuck rollout stays Degraded while the rollout
// is still stuck, although the old pods are Available.
func TestAStoreDegradedOnAStuckRolloutStaysWhileItIsStillStuck(t *testing.T) {
	degradedAt := time.Now().Add(-time.Minute)
	store := degradedStore(degradedAt, conditionDeploymentProgressing, rolloutDeadlineExceeded,
		func(o *simplyblockv1alpha2.ObjectStore) { o.Spec.TLSProvider = utils.TLSProviderOpenShift })
	cli := newTestClient(t, store, servingSecret(store, utils.TLSProviderOpenShift),
		rolloutDeployment(store, true, false, rolloutDeadlineExceeded), envSecret(degradedAt.Add(-time.Hour)))

	if got := reconcileStore(t, cli, store); got.Status.Phase != osPhaseDegraded {
		t.Errorf("phase = %q, want Degraded", got.Status.Phase)
	}
}

// U-36: entering Ready clears a DeploymentProgressing False left by an earlier
// stuck rollout. A False condition that survived would keep the first
// degrade's transition time through a second one, and a Secret written since
// then would read as a change that recovers the store, which then loops
// Degraded, Provisioning, Ready, and Degraded again.
func TestEnteringReadyClearsAnEarlierStuckRollout(t *testing.T) {
	store := testStore(func(o *simplyblockv1alpha2.ObjectStore) {
		o.Status.Phase = osPhaseProvisioning
		o.Spec.TLSProvider = utils.TLSProviderOpenShift
		o.Status.Conditions = []metav1.Condition{{
			Type: conditionDeploymentProgressing, Status: metav1.ConditionFalse, Reason: rolloutDeadlineExceeded,
			LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
		}}
	})
	cli := newTestClient(t, store, servingSecret(store, utils.TLSProviderOpenShift),
		rolloutDeployment(store, true, true, "NewReplicaSetAvailable"))

	got := reconcileStore(t, cli, store)
	if got.Status.Phase != osPhaseReady {
		t.Fatalf("phase = %q, want Ready", got.Status.Phase)
	}
	if cond := findCondition(got.Status.Conditions, conditionDeploymentProgressing); cond != nil && cond.Status == metav1.ConditionFalse {
		t.Errorf("%s is still False after entering Ready: %+v", conditionDeploymentProgressing, cond)
	}
}
