// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A change to the coordinator count on a running control plane: when it is
// handed to the FoundationDB operator, when it is held and why, and what the
// status says about a control plane that survives no loss.

package controlplane

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The redundancy modes the tests move between.
const (
	modeSingle = "single"
	modeDouble = "double"
)

// aSettledFDBCluster is the FoundationDBCluster as the FoundationDB operator
// leaves it once it has finished with a spec: the count and the mode in the
// spec, the database available and fully replicated, and the generation the
// operator reports reconciled equal to the one it was given.
func aSettledFDBCluster(processes int64, mode string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(fdbClusterGVK)
	obj.SetName(ComponentFDBCluster)
	obj.SetNamespace(testNamespace)
	obj.SetGeneration(2)
	_ = unstructured.SetNestedField(obj.Object, processes, "spec", "processCounts", "storage")
	_ = unstructured.SetNestedField(obj.Object, processes, "spec", "processCounts", "log")
	_ = unstructured.SetNestedField(obj.Object, processes, "spec", "processCounts", "stateless")
	_ = unstructured.SetNestedField(obj.Object, mode, "spec", "databaseConfiguration", "redundancy_mode")
	reportRunning(obj, processes, mode)
	_ = unstructured.SetNestedField(obj.Object, true, "status", "health", "available")
	_ = unstructured.SetNestedField(obj.Object, true, "status", "health", "fullReplication")
	_ = unstructured.SetNestedField(obj.Object, int64(2), "status", "generations", "reconciled")
	_ = unstructured.SetNestedField(obj.Object, processes*3+1, "status", "desiredProcessGroups")
	_ = unstructured.SetNestedField(obj.Object, processes*3+1, "status", "reconciledProcessGroups")
	return obj
}

// reportRunning writes what the FoundationDB operator reports the database
// runs: the redundancy mode it reads back from the database, and the
// coordinators in the connection string.
func reportRunning(obj *unstructured.Unstructured, coordinators int64, mode string) {
	addresses := make([]string, 0, coordinators)
	for i := range coordinators {
		addresses = append(addresses, fmt.Sprintf("10.0.0.%d:4500:tls", i+1))
	}
	_ = unstructured.SetNestedField(obj.Object, "fdb_cluster:abcdef@"+strings.Join(addresses, ","),
		"status", "connectionString")
	_ = unstructured.SetNestedField(obj.Object, mode, "status", "databaseConfiguration", "redundancy_mode")
}

// aScalingWorld is a settled control plane with the database at processes
// coordinators and as many workers as the test wants, with the spec asking for
// replicas.
func aScalingWorld(
	t *testing.T, processes int64, mode string, replicas int32, workers int, extra ...client.Object,
) (*simplyblockv1alpha2.ControlPlane, client.Client, *ControlPlaneReconciler, *recordingRecorder) {
	t.Helper()
	mountedCA(t)
	cp := localControlPlane()
	cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseAvailable
	cp.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{Replicas: ptr.To(replicas)}
	objects := append([]client.Object{cp, aSettledFDBCluster(processes, mode)}, extra...)
	for i := 0; i < workers; i++ {
		name := "worker-" + string(rune('a'+i))
		objects = append(objects, aNode(name, name))
	}
	c := scalingClient(t, objects...)
	recorder := &recordingRecorder{}
	r := &ControlPlaneReconciler{
		Client: c, Scheme: testScheme(t), Prober: &stubProber{ready: true}, Recorder: recorder,
	}
	return cp, c, r, recorder
}

// scalingClient is newClient with the FoundationDBCluster's status behind its
// subresource, as the real API server keeps it: an apply of the spec leaves
// the status the FoundationDB operator wrote, which is what the decision reads
// after the apply.
func scalingClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(fdbClusterGVK)
	return fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objects...).
		WithStatusSubresource(
			&simplyblockv1alpha2.ControlPlane{},
			&simplyblockv1alpha2.ControlPlaneOps{},
			cluster,
		).
		Build()
}

// reportFDB rewrites the FoundationDBCluster's status as the FoundationDB
// operator would.
func reportFDB(t *testing.T, c client.Client, mutate func(obj *unstructured.Unstructured)) {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(fdbClusterGVK)
	key := client.ObjectKey{Namespace: testNamespace, Name: ComponentFDBCluster}
	if err := c.Get(context.Background(), key, obj); err != nil {
		t.Fatalf("read the database: %v", err)
	}
	mutate(obj)
	if err := c.Status().Update(context.Background(), obj); err != nil {
		t.Fatalf("report on the database: %v", err)
	}
}

// appliedFDBCluster reads the FoundationDBCluster as it was last applied.
func appliedFDBCluster(t *testing.T, c client.Client) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(fdbClusterGVK)
	key := client.ObjectKey{Namespace: testNamespace, Name: ComponentFDBCluster}
	if err := c.Get(context.Background(), key, obj); err != nil {
		t.Fatalf("read the FoundationDBCluster: %v", err)
	}
	return obj
}

// appliedFDBSize reads what the FoundationDBCluster was last told.
func appliedFDBSize(t *testing.T, c client.Client) (int64, string) {
	t.Helper()
	obj := appliedFDBCluster(t, c)
	processes, _, _ := unstructured.NestedInt64(obj.Object, "spec", "processCounts", "storage")
	mode, _, _ := unstructured.NestedString(obj.Object, "spec", "databaseConfiguration", "redundancy_mode")
	return processes, mode
}

// condition reads one condition off the control plane as stored.
func condition(t *testing.T, c client.Client, cp *simplyblockv1alpha2.ControlPlane, kind string) *metav1.Condition {
	t.Helper()
	var got simplyblockv1alpha2.ControlPlane
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(cp), &got); err != nil {
		t.Fatalf("read the control plane back: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, kind)
	if cond == nil {
		t.Fatalf("status carries no %s condition; conditions = %v", kind, got.Status.Conditions)
	}
	return cond
}

// A grow on a settled database is handed to the FoundationDB operator at once:
// the cluster is told the new count and the redundancy mode that goes with it,
// and the status says a scale is under way rather than done.
func TestAGrowOnASettledDatabaseIsHandedToTheFoundationDBOperator(t *testing.T) {
	cp, c, r, recorder := aScalingWorld(t, 1, modeSingle, 3, 3)

	if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	processes, mode := appliedFDBSize(t, c)
	if processes != 3 || mode != modeDouble {
		t.Errorf("the database was told %d processes and %q, want 3 and double", processes, mode)
	}
	cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	if cond.Status != metav1.ConditionFalse || cond.Reason != simplyblockv1alpha2.ControlPlaneReasonScaling {
		t.Errorf("FoundationDBScaled = %s/%s, want False/%s while the operator carries the change out",
			cond.Status, cond.Reason, simplyblockv1alpha2.ControlPlaneReasonScaling)
	}
	if !strings.Contains(cond.Message, "1 to 3") {
		t.Errorf("message %q does not name the move from 1 to 3 coordinators", cond.Message)
	}
	if recorder.count(ScalingStarted) != 1 {
		t.Errorf("ScalingStarted was emitted %d times, want once", recorder.count(ScalingStarted))
	}
}

// A shrink while the data has fewer copies than its redundancy mode asks for
// would remove copies the data still needs. The database keeps its count, the
// condition says why, and the shrink goes through once the database is whole.
func TestAShrinkIsHeldWhileTheDatabaseIsNotFullyReplicated(t *testing.T) {
	cp, c, r, recorder := aScalingWorld(t, 3, modeDouble, 1, 3)
	ctx := context.Background()
	reportFDB(t, c, func(obj *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(obj.Object, false, "status", "health", "fullReplication")
	})

	if _, err := r.steadyState(ctx, cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	if processes, mode := appliedFDBSize(t, c); processes != 3 || mode != modeDouble {
		t.Errorf("the database was told %d processes and %q while not fully replicated, want 3 and double kept",
			processes, mode)
	}
	cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	if cond.Status != metav1.ConditionFalse || cond.Reason != simplyblockv1alpha2.ControlPlaneReasonDatabaseNotSettled {
		t.Errorf("FoundationDBScaled = %s/%s, want False/%s",
			cond.Status, cond.Reason, simplyblockv1alpha2.ControlPlaneReasonDatabaseNotSettled)
	}
	if !strings.Contains(cond.Message, "3 to 1") {
		t.Errorf("message %q does not name the shrink from 3 to 1", cond.Message)
	}
	if recorder.count(ScalingHeld) != 1 {
		t.Errorf("ScalingHeld was emitted %d times, want once", recorder.count(ScalingHeld))
	}

	reportFDB(t, c, func(obj *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(obj.Object, true, "status", "health", "fullReplication")
	})
	if _, err := r.steadyState(ctx, cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}
	if processes, mode := appliedFDBSize(t, c); processes != 1 || mode != modeSingle {
		t.Errorf("the database was told %d processes and %q once whole, want 1 and single", processes, mode)
	}
}

// A HostMaintenance window has moved the coordinators off a worker and put its
// zone in maintenance mode. A count change under it would have the FoundationDB
// operator re-elect coordinators onto the worker being drained, so the change
// waits for the window.
func TestAReplicaChangeIsHeldWhileAHostMaintenanceWindowIsOpen(t *testing.T) {
	window := aWindowFor("worker-a")
	window.Status.Phase = simplyblockv1alpha2.ControlPlaneOpsPhaseRunning
	cp, c, r, _ := aScalingWorld(t, 3, modeDouble, 5, 5, window)

	if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	if processes, _ := appliedFDBSize(t, c); processes != 3 {
		t.Errorf("the database was told %d processes under a maintenance window, want 3 kept", processes)
	}
	cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	if cond.Reason != simplyblockv1alpha2.ControlPlaneReasonHostMaintenanceActive {
		t.Errorf("reason = %s, want %s", cond.Reason, simplyblockv1alpha2.ControlPlaneReasonHostMaintenanceActive)
	}
	if !strings.Contains(cond.Message, window.Name) {
		t.Errorf("message %q does not name the window %s", cond.Message, window.Name)
	}
}

// A held change reaches the pod templates no more than the process counts.
// Three workers carry a double-redundancy database with the log class
// preferred, since a log class needs a spare worker beyond its three
// processes. An edit to one coordinator under a maintenance window is held at
// three, and sizing the spread by the spec's one would still turn the log
// class required: a template change, so the FoundationDB operator replaces
// every log pod during the window the change was held for, and the required
// rule is sticky, so reverting the edit would not undo it.
func TestAHeldChangeLeavesThePodTemplatesAsTheyAre(t *testing.T) {
	window := aWindowFor("worker-a")
	window.Status.Phase = simplyblockv1alpha2.ControlPlaneOpsPhaseRunning
	cp, c, r, _ := aScalingWorld(t, 3, modeDouble, 1, 3, window)

	if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	cluster := appliedFDBCluster(t, c)
	if processes, _, _ := unstructured.NestedInt64(cluster.Object, "spec", "processCounts", "storage"); processes != 3 {
		t.Fatalf("the database was told %d processes under a maintenance window, want 3 kept", processes)
	}
	if isRequired(t, cluster, "log") {
		t.Errorf("the log class was turned required for a held change: three workers leave no spare " +
			"beyond three log processes, so it stays preferred until the change is handed over")
	}
	if !isRequired(t, cluster, "storage") {
		t.Errorf("the storage class is preferred, want required: three workers carry three storage processes")
	}
}

// Any other operation holding the lock holds the change too: a restart or an
// upgrade in flight is not the moment to recruit or exclude processes.
func TestAReplicaChangeIsHeldWhileAnOperationHoldsTheLock(t *testing.T) {
	cp, c, r, _ := aScalingWorld(t, 3, modeDouble, 5, 5)
	cp.Status.ActiveOpsRef = "nightly-backup"
	if err := c.Status().Update(context.Background(), cp); err != nil {
		t.Fatalf("take the lock: %v", err)
	}

	if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	if processes, _ := appliedFDBSize(t, c); processes != 3 {
		t.Errorf("the database was told %d processes under an operation, want 3 kept", processes)
	}
	cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	if cond.Reason != simplyblockv1alpha2.ControlPlaneReasonOperationActive ||
		!strings.Contains(cond.Message, "nightly-backup") {
		t.Errorf("condition = %s %q, want %s naming the operation",
			cond.Reason, cond.Message, simplyblockv1alpha2.ControlPlaneReasonOperationActive)
	}
}

// The FoundationDB operator places one coordinator per worker and nothing
// relaxes that, so a grow to more coordinators than there are workers the
// database may run on would leave it electing coordinators forever. The grow
// waits for the workers and says how many it is waiting for.
func TestAGrowIsHeldUntilThereAreWorkersForEveryCoordinator(t *testing.T) {
	cp, c, r, _ := aScalingWorld(t, 1, modeSingle, 3, 1)

	if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	if processes, mode := appliedFDBSize(t, c); processes != 1 || mode != modeSingle {
		t.Errorf("the database was told %d processes and %q on one worker, want 1 and single kept",
			processes, mode)
	}
	cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	if cond.Reason != simplyblockv1alpha2.ControlPlaneReasonNotEnoughWorkers {
		t.Errorf("reason = %s, want %s", cond.Reason, simplyblockv1alpha2.ControlPlaneReasonNotEnoughWorkers)
	}
	if !strings.Contains(cond.Message, "3 workers") || !strings.Contains(cond.Message, "1 ") {
		t.Errorf("message %q does not say three workers are needed and one is there", cond.Message)
	}
}

// A shrink is never held on the worker count: it is what a cluster losing
// workers asks for.
func TestAShrinkIsNotHeldOnTheWorkerCount(t *testing.T) {
	cp, c, r, _ := aScalingWorld(t, 3, modeDouble, 1, 1)

	if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	if processes, mode := appliedFDBSize(t, c); processes != 1 || mode != modeSingle {
		t.Errorf("the database was told %d processes and %q, want the shrink to 1 and single", processes, mode)
	}
}

// A second change while the FoundationDB operator is still carrying out the
// first waits for it: the operator reports the generation it has finished with,
// and until that is the one it was given the database is mid-change.
func TestASecondChangeWaitsForTheFirstToFinish(t *testing.T) {
	cp, c, r, _ := aScalingWorld(t, 3, modeDouble, 5, 5)
	ctx := context.Background()
	reportFDB(t, c, func(obj *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(obj.Object, int64(1), "status", "generations", "reconciled")
	})

	if _, err := r.steadyState(ctx, cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	if processes, _ := appliedFDBSize(t, c); processes != 3 {
		t.Errorf("the database was told %d processes mid-change, want 3 kept", processes)
	}
	cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	if cond.Reason != simplyblockv1alpha2.ControlPlaneReasonDatabaseNotSettled {
		t.Errorf("reason = %s, want %s", cond.Reason, simplyblockv1alpha2.ControlPlaneReasonDatabaseNotSettled)
	}
}

// A database running what the spec asks for reports so, with the count and the
// mode in words, and emits nothing: steady state is not an event.
func TestASettledDatabaseReportsScaled(t *testing.T) {
	cp, c, r, recorder := aScalingWorld(t, 3, modeDouble, 3, 3)

	if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	if cond.Status != metav1.ConditionTrue || cond.Reason != simplyblockv1alpha2.ControlPlaneReasonReconciled {
		t.Errorf("FoundationDBScaled = %s/%s, want True/%s", cond.Status, cond.Reason,
			simplyblockv1alpha2.ControlPlaneReasonReconciled)
	}
	if !strings.Contains(cond.Message, "3 coordinators") || !strings.Contains(cond.Message, modeDouble) {
		t.Errorf("message %q does not state the count and the mode", cond.Message)
	}
	for _, reason := range []string{ScalingStarted, ScalingHeld, ScalingComplete} {
		if recorder.count(reason) != 0 {
			t.Errorf("%s was emitted on a settled database", reason)
		}
	}
}

// Finishing a change is announced once, when the FoundationDB operator reports
// the new generation reconciled and the database whole.
func TestFinishingAChangeIsAnnouncedOnce(t *testing.T) {
	cp, c, r, recorder := aScalingWorld(t, 3, modeDouble, 3, 3)
	meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
		Type: simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled, Status: metav1.ConditionFalse,
		Reason: simplyblockv1alpha2.ControlPlaneReasonScaling, Message: "growing from 1 to 3 coordinators",
	})
	if err := c.Status().Update(context.Background(), cp); err != nil {
		t.Fatalf("record the change in flight: %v", err)
	}

	for range 2 {
		if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
			t.Fatalf("steadyState: %v", err)
		}
	}

	if recorder.count(ScalingComplete) != 1 {
		t.Errorf("ScalingComplete was emitted %d times, want once", recorder.count(ScalingComplete))
	}
}

// FaultTolerant follows the database through a grow, not the count this
// operator handed over. On the pass after a grow from one coordinator to three
// is handed over, the cluster's spec already says three while the database
// still runs one copy and one coordinator; it is fault tolerant only once the
// FoundationDB operator reports double redundancy, three coordinators, and the
// data re-replicated to two copies.
func TestAGrowIsNotFaultTolerantUntilTheDatabaseRunsIt(t *testing.T) {
	cp, c, r, _ := aScalingWorld(t, 1, modeSingle, 3, 3)
	ctx := context.Background()
	pass := func() {
		t.Helper()
		if _, err := r.steadyState(ctx, cp, tasksHold{}); err != nil {
			t.Fatalf("steadyState: %v", err)
		}
	}
	tolerant := func(stage string, status metav1.ConditionStatus, reason string) {
		t.Helper()
		cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFaultTolerant)
		if cond.Status != status || cond.Reason != reason {
			t.Errorf("%s: FaultTolerant = %s/%s %q, want %s/%s", stage, cond.Status, cond.Reason,
				cond.Message, status, reason)
		}
	}

	pass()
	if processes, _ := appliedFDBSize(t, c); processes != 3 {
		t.Fatalf("the grow was not handed over: the database was told %d processes, want 3", processes)
	}
	tolerant("handed over", metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonSingleCoordinator)

	// The FoundationDB operator is recruiting: the database still runs one
	// copy and one coordinator.
	reportFDB(t, c, func(obj *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(obj.Object, false, "status", "health", "fullReplication")
	})
	pass()
	tolerant("recruiting", metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonSingleCoordinator)

	// Double redundancy is configured and the coordinators elected, and the
	// data is still being copied: much of it has one copy yet.
	reportFDB(t, c, func(obj *unstructured.Unstructured) {
		reportRunning(obj, 3, modeDouble)
	})
	pass()
	tolerant("re-replicating", metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonNotFullyReplicated)

	reportFDB(t, c, func(obj *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(obj.Object, true, "status", "health", "fullReplication")
	})
	pass()
	tolerant("settled", metav1.ConditionTrue, simplyblockv1alpha2.ControlPlaneReasonRedundant)
}

// A control plane of one coordinator and one API replica is a valid installed
// state, and the status says what it cannot survive rather than hiding it
// behind Available.
func TestAOneCoordinatorControlPlaneIsHonestAboutWhatItCannotSurvive(t *testing.T) {
	cp, c, r, _ := aScalingWorld(t, 1, modeSingle, 1, 1)
	cp.Spec.Source.Local.Replicas = ptr.To(int32(1))
	if err := c.Update(context.Background(), cp); err != nil {
		t.Fatalf("set one API replica: %v", err)
	}

	if _, err := r.steadyState(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("steadyState: %v", err)
	}

	// The fake client runs no pods, so the phase is read off the counts the
	// workloads would report: one of one everywhere is Available.
	phase, _ := derivePhase(true, "", []simplyblockv1alpha2.ControlPlaneComponentStatus{
		componentStatus(ComponentFDBCluster, 1, 1, true),
		componentStatus(ComponentWebAPI, 1, 1, true),
	})
	if phase != simplyblockv1alpha2.ControlPlanePhaseAvailable {
		t.Errorf("phase = %s, want Available: one of everything is a valid installed state", phase)
	}
	cond := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFaultTolerant)
	if cond.Status != metav1.ConditionFalse || cond.Reason != simplyblockv1alpha2.ControlPlaneReasonNoRedundancy {
		t.Errorf("FaultTolerant = %s/%s, want False/%s", cond.Status, cond.Reason,
			simplyblockv1alpha2.ControlPlaneReasonNoRedundancy)
	}
	for _, want := range []string{"one coordinator", "one management API replica"} {
		if !strings.Contains(cond.Message, want) {
			t.Errorf("message %q does not say %q", cond.Message, want)
		}
	}
	scaled := condition(t, c, cp, simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	if scaled.Status != metav1.ConditionTrue {
		t.Errorf("FoundationDBScaled = %s on a database running the one coordinator asked for, want True",
			scaled.Status)
	}
}

// FaultTolerant is read from what runs, not from what the spec asks for: a
// control plane held at one coordinator is still one worker from an outage,
// and so is one whose data has not reached the copies its mode keeps.
func TestFaultToleranceIsDecidedByWhatRuns(t *testing.T) {
	for _, tc := range []struct {
		coordinators int64
		replicated   bool
		apiReplicas  int32
		status       metav1.ConditionStatus
		reason       string
	}{
		{1, true, 1, metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonNoRedundancy},
		{1, true, 2, metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonSingleCoordinator},
		{3, true, 1, metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonSingleAPIReplica},
		{3, true, 2, metav1.ConditionTrue, simplyblockv1alpha2.ControlPlaneReasonRedundant},
		{5, true, 2, metav1.ConditionTrue, simplyblockv1alpha2.ControlPlaneReasonRedundant},
		{3, false, 2, metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonNotFullyReplicated},
		{3, false, 1, metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonNotFullyReplicated},
		{1, false, 2, metav1.ConditionFalse, simplyblockv1alpha2.ControlPlaneReasonSingleCoordinator},
	} {
		cond := faultToleranceCondition(tc.coordinators, tc.replicated, tc.apiReplicas)
		if cond.Status != tc.status || cond.Reason != tc.reason {
			t.Errorf("%d coordinators, replicated %v, %d API replicas: FaultTolerant = %s/%s, want %s/%s",
				tc.coordinators, tc.replicated, tc.apiReplicas, cond.Status, cond.Reason, tc.status, tc.reason)
		}
	}
}

// What the database runs is read from what the FoundationDB operator reports:
// the lower of the count its redundancy mode stands for and the coordinators
// in its connection string, with the count last written standing in only
// while it has reported neither.
func TestTheRunningCoordinatorCountIsWhatTheDatabaseReports(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         string
		coordinators int64
		written      int64
		want         int64
	}{
		{"single, one coordinator", modeSingle, 1, 3, 1},
		{"double configured, coordinators not yet elected", modeDouble, 1, 3, 1},
		{"double, three coordinators", modeDouble, 3, 3, 3},
		{"shrink configured, coordinators not yet moved", modeSingle, 3, 1, 1},
		{"nothing reported", "", 0, 3, 3},
		{"only the mode reported", "triple", 0, 3, 5},
	} {
		got := runningCoordinators(fdbHealth{runningMode: tc.mode, coordinators: tc.coordinators}, tc.written)
		if got != tc.want {
			t.Errorf("%s: running coordinators = %d, want %d", tc.name, got, tc.want)
		}
	}
	for cs, want := range map[string]int64{
		"fdb_cluster:abc@10.0.0.1:4500:tls,10.0.0.2:4500:tls,10.0.0.3:4500:tls": 3,
		"fdb_cluster:abc@10.0.0.1:4500":                                         1,
		"":                                                                      0,
		"no-separator":                                                          0,
	} {
		if got := coordinatorsIn(cs); got != want {
			t.Errorf("coordinatorsIn(%q) = %d, want %d", cs, got, want)
		}
	}
}
