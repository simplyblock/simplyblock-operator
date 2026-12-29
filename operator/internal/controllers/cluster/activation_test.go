// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for an Activate whose attempt the control plane gave up on.
//
// The control plane accepts an activation with a 202 and runs it in a thread.
// When that thread fails, it puts the cluster back at the status it had before
// the attempt, and nothing else reports it: no error reaches the caller, and the
// cluster simply stops being in_activation. The cases below are that reading on
// either side of the line the reconciler draws between "the attempt is over" and
// "the attempt may not have started yet," plus the readings that must never be
// taken for a failed attempt.
//
// Regression: e2e run 36883427064, where the attempt failed after 300s on missing
// cross-node device connections and the operation waited out its 30-minute
// Awaiting deadline on a cluster nothing was activating any more.

package cluster

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlascp "github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/ptr"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// awaitingActivation is an Activate that requested its call `inStep` ago and
// took the cluster's lock `running` ago.
//
// The step's entry is not stored. It is the deadline minus the Awaiting budget,
// which is how the reconciler reads it back as well.
func awaitingActivation(inStep, running time.Duration) func(*simplyblockv1alpha2.StorageClusterOps) {
	return func(o *simplyblockv1alpha2.StorageClusterOps) {
		deadline := metav1.NewTime(time.Now().Add(awaitingDeadline - inStep))
		started := metav1.NewTime(time.Now().Add(-running))
		o.Status.Phase = simplyblockv1alpha2.StorageClusterOpsPhaseRunning
		o.Status.Step = statemachine.KubeSnapshot{State: string(stepAwaiting), Deadline: &deadline}
		o.Status.StartedAt = &started
	}
}

// lockedBy is a cluster whose lock the operation under test already holds.
func lockedBy(name string) func(*simplyblockv1alpha2.StorageCluster) {
	return func(c *simplyblockv1alpha2.StorageCluster) { c.Status.ActiveOpsRef = name }
}

// clusterReadingAt is the control plane answering with one status throughout.
func clusterReadingAt(status string) *fakeControlPlane {
	return &fakeControlPlane{cluster: func(string) (atlascp.Cluster, error) {
		reading := activeCluster()
		reading.Status = status
		return reading, nil
	}}
}

// activationRig is a 1+1 cluster with the three nodes its stripe needs, so the
// activation gates pass and only the control plane's reading decides.
func activationRig(
	t *testing.T, api *fakeControlPlane, rec *recorder,
	ops *simplyblockv1alpha2.StorageClusterOps,
) *StorageClusterOpsReconciler {
	t.Helper()
	return newOpsReconciler(t, api, rec,
		newTestCluster(withStripe(1, 1), lockedBy(testOpsName)),
		ops,
		nodeOfTestCluster("node-1", "worker-1"),
		nodeOfTestCluster("node-2", "worker-2"),
		nodeOfTestCluster("node-3", "worker-3"))
}

// The incident: six minutes after the call, the cluster is back at unready. The
// attempt is over and failed, so the call is made again, once, and the
// operation is waiting on the new attempt.
func TestAnActivationTheControlPlaneGaveUpOnIsRequestedAgain(t *testing.T) {
	api := clusterReadingAt(utils.ClusterStatusUnready)
	rec := &recorder{}
	r := activationRig(t, api, rec, newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate,
		awaitingActivation(6*time.Minute, 7*time.Minute)))

	// One pass to see the attempt has ended, one to request again, and one to
	// enter Awaiting for the new attempt.
	ops, _ := reconcileOps(t, r, 3)
	if api.activateCalls != 1 {
		t.Errorf("the control plane was asked to activate %d times, want 1 retry", api.activateCalls)
	}
	if !rec.has(ActivationRetried) {
		t.Errorf("the retry emitted no %s; events: %+v", ActivationRetried, rec.events)
	}
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseRunning {
		t.Errorf("phase = %q, want Running on the second attempt (message: %s)",
			ops.Status.Phase, ops.Status.Message)
	}
	if got := ops.Status.Step.State; got != string(stepAwaiting) {
		t.Errorf("step = %q, want Awaiting on the second attempt", got)
	}
}

// A suspended cluster that was being re-activated reverts to suspended, which
// is the same outcome under the other pre-activation status.
func TestAReactivationThatRevertedToSuspendedIsRequestedAgain(t *testing.T) {
	api := clusterReadingAt(utils.ClusterStatusSuspended)
	r := activationRig(t, api, &recorder{}, newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate,
		awaitingActivation(6*time.Minute, 7*time.Minute)))

	reconcileOps(t, r, 3)
	if api.activateCalls != 1 {
		t.Errorf("the control plane was asked to activate %d times, want 1 retry", api.activateCalls)
	}
}

// Seconds after the 202 the cluster may still read unready: the control plane
// answers before its thread writes in_activation, and a cache is behind both.
// That reading says nothing about the attempt, so no second call is made.
func TestAnActivationJustRequestedIsNotRequestedAgain(t *testing.T) {
	api := clusterReadingAt(utils.ClusterStatusUnready)
	rec := &recorder{}
	r := activationRig(t, api, rec, newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate,
		awaitingActivation(5*time.Second, 10*time.Second)))

	ops, _ := reconcileOps(t, r, 3)
	if api.activateCalls != 0 {
		t.Errorf("the control plane was asked to activate %d times, want 0 inside the grace",
			api.activateCalls)
	}
	if got := ops.Status.Step.State; got != string(stepAwaiting) {
		t.Errorf("step = %q, want Awaiting", got)
	}
	if rec.has(ActivationRetried) {
		t.Error("a retry was reported inside the grace")
	}
}

// An attempt still running is waited on however long it has taken. The control
// plane does not refuse a second activate on a cluster in_activation: it runs
// both side by side.
func TestAnActivationStillRunningIsNotRequestedAgain(t *testing.T) {
	api := clusterReadingAt("in_activation")
	r := activationRig(t, api, &recorder{}, newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate,
		awaitingActivation(20*time.Minute, 21*time.Minute)))

	reconcileOps(t, r, 3)
	if api.activateCalls != 0 {
		t.Errorf("the control plane was asked to activate %d times, want 0 while in_activation",
			api.activateCalls)
	}
}

// A degraded cluster is one an activation has already brought up. It is not a
// failed attempt, and activating it again would re-run the activation on a
// cluster that is serving.
func TestADegradedClusterIsNotActivatedAgain(t *testing.T) {
	api := clusterReadingAt("degraded")
	r := activationRig(t, api, &recorder{}, newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate,
		awaitingActivation(6*time.Minute, 7*time.Minute)))

	reconcileOps(t, r, 3)
	if api.activateCalls != 0 {
		t.Errorf("the control plane was asked to activate %d times, want 0 on a degraded cluster",
			api.activateCalls)
	}
}

// Retrying is bounded by how long the operation has been running. Past the
// budget, a failed attempt fails the operation, says why, and frees the lock.
func TestAnActivationPastItsRetryBudgetFails(t *testing.T) {
	api := clusterReadingAt(utils.ClusterStatusUnready)
	rec := &recorder{}
	r := activationRig(t, api, rec, newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate,
		awaitingActivation(6*time.Minute, activationRetryBudget+time.Minute)))

	ops, cluster := reconcileOps(t, r, 1)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseFailed {
		t.Fatalf("phase = %q, want Failed past the retry budget (message: %s)",
			ops.Status.Phase, ops.Status.Message)
	}
	if api.activateCalls != 0 {
		t.Errorf("the control plane was asked to activate %d times, want 0 past the budget",
			api.activateCalls)
	}
	if cluster.Status.ActiveOpsRef != "" {
		t.Errorf("activeOpsRef = %q, want the lock released", cluster.Status.ActiveOpsRef)
	}
	if !rec.has(OperationFailed) {
		t.Error("the failure emitted no OperationFailed")
	}
}

// withFailureDomains is a 1+1 cluster with failure-domain mode on. It states the
// stripe itself because withStripe is called with the same arguments everywhere
// else, and one more such call is what makes the unparam linter flag it.
func withFailureDomains(c *simplyblockv1alpha2.StorageCluster) {
	c.Spec.Stripe = &simplyblockv1alpha2.StripeSpec{
		DataChunks: ptr.To(int32(1)), ParityChunks: ptr.To(int32(1)),
	}
	c.Spec.EnableFailureDomains = ptr.To(true)
	c.Status.Status = statusSuspended
	c.Status.Phase = simplyblockv1alpha2.StorageClusterPhasePending
}

// reportingDomain is a node the control plane reports in the given domain.
func reportingDomain(name, worker, domain string) *simplyblockv1alpha2.StorageNode {
	node := nodeOfTestCluster(name, worker)
	node.Status.FailureDomain = domain
	return node
}

// Regression: 2026-10-02-activation-reads-retired-nodeset — the activation gate
// read the domains from StorageNodeSet.status.nodes, which nothing writes any
// more, so it saw no domain on a cluster whose nodes all reported one. The
// operation held on FailureDomainNotReady until its step deadline and failed.
func TestAnActivationIsRequestedOnceTheNodesReportTheirDomains(t *testing.T) {
	api := clusterReadingAt(utils.ClusterStatusUnready)
	r := newOpsReconciler(t, api, &recorder{},
		newTestCluster(withFailureDomains, lockedBy(testOpsName)),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate),
		reportingDomain("node-1", "worker-1", "0"),
		reportingDomain("node-2", "worker-2", "1"),
		reportingDomain("node-3", "worker-3", "2"))

	reconcileOps(t, r, 6)
	if api.activateCalls != 1 {
		t.Errorf("the control plane was asked to activate %d times, want 1", api.activateCalls)
	}
}

// An activation the control plane is already running is not requested again.
// A pass that made the call and crashed before recording Awaiting leaves the
// step in Requesting, and once its claim has expired the next pass reaches the
// call again. The control plane does not refuse a second activate on a cluster
// in_activation: it runs both, and their secondary-node assignments overwrite
// each other. The step is done, and Awaiting is where an attempt in flight is
// waited on and a failed one is retried.
//
// Regression: lblk_outage_matrix_k8s-20261002-111746.
func TestAnActivationAlreadyRunningIsNotRequestedFromRequesting(t *testing.T) {
	api := clusterReadingAt("in_activation")
	r := activationRig(t, api, &recorder{}, newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate,
		atStep(stepRequesting)))

	ops, _ := reconcileOps(t, r, 2)
	if api.activateCalls != 0 {
		t.Errorf("the control plane was asked to activate %d times, want 0 while in_activation",
			api.activateCalls)
	}
	if got := ops.Status.Step.State; got != string(stepAwaiting) {
		t.Errorf("step = %q, want Awaiting", got)
	}
}

// A 4+1 cluster whose eight nodes sit in four domains is held at the gate: the
// control plane activates it only over five (data plus parity), so the call
// would be refused with every node already added.
//
// Regression: 2026-11-26-fd-floor-ignores-data-chunks — the gate checked
// parity plus two alone and requested the activation, which the control plane
// refused.
func TestAWideStripeIsNotActivatedOverTooFewDomains(t *testing.T) {
	api := clusterReadingAt(utils.ClusterStatusUnready)
	rec := &recorder{}
	objects := []client.Object{
		newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
			withFailureDomains(c)
			c.Spec.Stripe.DataChunks = ptr.To(int32(4))
		}, lockedBy(testOpsName)),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate),
	}
	for i := 0; i < 8; i++ {
		objects = append(objects, reportingDomain(
			fmt.Sprintf("node-%d", i+1), fmt.Sprintf("worker-%d", i+1), strconv.Itoa(i%4)))
	}
	r := newOpsReconciler(t, api, rec, objects...)

	reconcileOps(t, r, 6)
	if api.activateCalls != 0 {
		t.Errorf("the control plane was asked to activate %d times, want 0 over four domains",
			api.activateCalls)
	}
	if !rec.has(FailureDomainNotReady) {
		t.Errorf("the hold emitted no %s; events: %+v", FailureDomainNotReady, rec.events)
	}
}

// A cluster an activation left degraded is a cluster the activation brought
// up: a single-node seed is reported degraded, with the reason, until its
// third node has joined, and any cluster is while a node of it is down. The
// operation is complete rather than waiting out its deadline on a cluster that
// is serving.
func TestAnActivationThatLeftTheClusterDegradedIsComplete(t *testing.T) {
	api := clusterReadingAt(utils.ClusterStatusDegraded)
	r := activationRig(t, api, &recorder{}, newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate,
		awaitingActivation(time.Minute, 2*time.Minute)))

	ops, _ := reconcileOps(t, r, 3)
	if api.activateCalls != 0 {
		t.Errorf("the control plane was asked to activate %d times, want 0 on a degraded cluster",
			api.activateCalls)
	}
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Errorf("phase = %q, want Succeeded on a cluster the activation brought up degraded (message: %s)",
			ops.Status.Phase, ops.Status.Message)
	}
}

// An activation asked of a cluster that is activated makes no call, so it has
// no layout to bring up wrong, and the failure-domain gate has nothing to hold
// it for. The gate ran first: a serving cluster whose domains held unequal
// hosts, which a cluster is while workers are being added to it, kept the
// operation in Requesting with the cluster's lock until its deadline, and the
// operation failed on a healthy cluster (review of simplyblock-operator#1342).
func TestAnActivatedClusterIsNotHeldForItsDomains(t *testing.T) {
	for _, status := range []string{
		utils.ClusterStatusActive, utils.ClusterStatusDegraded, utils.ClusterStatusInExpansion,
		utils.ClusterStatusInActivation,
	} {
		t.Run(status, func(t *testing.T) {
			api := clusterReadingAt(status)
			rec := &recorder{}
			r := newOpsReconciler(t, api, rec,
				newTestCluster(withFailureDomains, func(c *simplyblockv1alpha2.StorageCluster) {
					c.Status.ActiveOpsRef = testOpsName
				}),
				newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate),
				reportingDomain("node-1", "worker-1", "0"),
				reportingDomain("node-2", "worker-2", "0"),
				reportingDomain("node-3", "worker-3", "1"))

			reconcileOps(t, r, 6)
			if rec.has(FailureDomainNotReady) {
				t.Errorf("an activation that makes no call was held for the failure domains; events: %+v", rec.events)
			}
			if api.activateCalls != 0 {
				t.Errorf("the control plane was asked to activate %d times, want 0", api.activateCalls)
			}
		})
	}
}
