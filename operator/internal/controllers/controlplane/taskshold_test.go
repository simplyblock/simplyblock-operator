// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The tests of the tasks hold: that the task runner's pod is neither rolled nor
// evicted while it is adding a storage node, and that the hold ends.

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/simplyblock/atlas/statemachine"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The literal is deliberate: it is what an administrator
// reading the budget sees.
const holdSinceAnnotation = "storage.simplyblock.io/node-add-hold-since"

// theNode is the one storage node these tests add.
const theNode = "node-a"

// theNodeUUID is the UUID the control plane gave a node once its add was posted.
const theNodeUUID = "41223fb2-47a1-4b72-9dba-6b85c3c6695a"

func storageNodeIn(step simplyblockv1alpha2.StorageNodeStep) *simplyblockv1alpha2.StorageNode {
	return &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: theNode, Namespace: testNamespace},
		Status: simplyblockv1alpha2.StorageNodeStatus{
			Phase: simplyblockv1alpha2.StorageNodePhaseProvisioning,
			Step:  statemachine.KubeSnapshot{State: string(step)},
		},
	}
}

func tasksBudget(t *testing.T, c client.Client) *policyv1.PodDisruptionBudget {
	t.Helper()
	var budget policyv1.PodDisruptionBudget
	key := client.ObjectKey{Namespace: testNamespace, Name: ComponentTasks}
	if err := c.Get(context.Background(), key, &budget); err != nil {
		t.Fatalf("read the task runner's budget: %v", err)
	}
	return &budget
}

func moveCoordinators(t *testing.T, c client.Client, data string) {
	t.Helper()
	cm := clusterFileConfigMap(data)
	if err := c.Update(context.Background(), cm); err != nil {
		t.Fatalf("change the cluster file: %v", err)
	}
}

func setStep(t *testing.T, c client.Client, step simplyblockv1alpha2.StorageNodeStep) {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: testNamespace, Name: theNode}
	if err := c.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("read %s: %v", theNode, err)
	}
	node.Status.Step.State = string(step)
	if err := c.Update(context.Background(), &node); err != nil {
		t.Fatalf("move %s to %s: %v", theNode, step, err)
	}
}

// Regression: 2026-11-25-node-add-restarted-by-roll — every drain of a
// MachineConfig rollout moved a coordinator, every move rolled the task runner,
// and the node add it was driving was started again five times.
func TestACoordinatorMoveDuringANodeAddDoesNotRollTheTaskRunner(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"),
		storageNodeIn(simplyblockv1alpha2.StorageNodeStepAwaitingSlot))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	before := podTemplates(t, c)[ComponentTasks]

	setStep(t, c, simplyblockv1alpha2.StorageNodeStepResolving)
	moveCoordinators(t, c, "sb:def@10.0.0.2:4500")
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply during the add: %v", err)
	}
	if after := podTemplates(t, c)[ComponentTasks]; !equality.Semantic.DeepEqual(before, after) {
		t.Errorf("the task runner's pod template changed while it was adding a node, which replaces "+
			"its pod and starts the add again: annotations %v -> %v", before.Annotations, after.Annotations)
	}

	// The add settles, and there is nothing for the runner to catch up with.
	setStep(t, c, "")
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply after the add: %v", err)
	}
	if after := podTemplates(t, c)[ComponentTasks]; !equality.Semantic.DeepEqual(before, after) {
		t.Errorf("the task runner's pod template changed once the add settled: annotations %v -> %v",
			before.Annotations, after.Annotations)
	}
}

// Regression: 2026-11-25-node-add-restarted-by-roll — the runner had no budget,
// so the drain that moved the coordinator could also evict it.
func TestTheTaskRunnerIsNotEvictedWhileItAddsANode(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"),
		storageNodeIn(simplyblockv1alpha2.StorageNodeStepAwaitingSlot))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	idle := tasksBudget(t, c)
	if got := idle.Spec.MaxUnavailable.IntValue(); got != 1 {
		t.Errorf("the budget allows %d disruptions with no add in flight; it has to allow one, "+
			"or every drain of the runner's host waits for nothing", got)
	}
	if _, held := idle.Annotations[holdSinceAnnotation]; held {
		t.Error("the budget records a hold with no add in flight")
	}

	for _, step := range []simplyblockv1alpha2.StorageNodeStep{
		simplyblockv1alpha2.StorageNodeStepPosting, simplyblockv1alpha2.StorageNodeStepResolving,
	} {
		setStep(t, c, step)
		if err := onePass(ctx, r, cp); err != nil {
			t.Fatalf("apply in %s: %v", step, err)
		}
		if got := tasksBudget(t, c).Spec.MaxUnavailable.IntValue(); got != 0 {
			t.Errorf("the budget allows %d disruptions while a node is %s", got, step)
		}
	}

	setStep(t, c, "")
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply after the add: %v", err)
	}
	settled := tasksBudget(t, c)
	if got := settled.Spec.MaxUnavailable.IntValue(); got != 1 {
		t.Errorf("the budget still allows %d disruptions after the add settled", got)
	}
	if _, held := settled.Annotations[holdSinceAnnotation]; held {
		t.Error("the budget still records a hold after the add settled, so the next add would " +
			"inherit this one's age and not be held at all")
	}
}

// A node whose worker is away has left Resolving for AwaitingWorker. The drain
// it is waiting on is the one a held budget would refuse.
func TestANodeThatIsNotBeingAddedHoldsNothing(t *testing.T) {
	for _, step := range []simplyblockv1alpha2.StorageNodeStep{
		simplyblockv1alpha2.StorageNodeStepCheckingHost,
		simplyblockv1alpha2.StorageNodeStepAwaitingSlot,
		simplyblockv1alpha2.StorageNodeStepAwaitingWorker,
		"",
	} {
		cp := localControlPlane()
		c := newClient(t, cp, storageNodeIn(step))
		r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
		hold, err := r.tasksHoldNow(context.Background(), testNamespace)
		if err != nil {
			t.Fatalf("%q: %v", step, err)
		}
		if hold.held || hold.since != nil {
			t.Errorf("a node in step %q holds the task runner", step)
		}
	}
}

// An add that never settles must not hold a drain for good: a MachineConfigPool
// whose drain is refused for an hour reports itself degraded.
func TestTheHoldOpensAfterItsLimit(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 25, 19, 50, 0, 0, time.UTC)
	cp := localControlPlane()
	c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"),
		storageNodeIn(simplyblockv1alpha2.StorageNodeStepResolving))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Now: func() time.Time { return now }}

	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	began := tasksBudget(t, c).Annotations[holdSinceAnnotation]
	if began != "2026-11-25T19:50:00Z" {
		t.Fatalf("the hold began at %q, want the time of the first held pass", began)
	}
	// Within the limit the hold keeps the time it began, whatever else changes:
	// the turns are counted from it.
	now = now.Add(tasksHoldLimit - time.Minute)
	moveCoordinators(t, c, "sb:def@10.0.0.2:4500")
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply within the limit: %v", err)
	}
	budget := tasksBudget(t, c)
	if budget.Spec.MaxUnavailable.IntValue() != 0 || budget.Annotations[holdSinceAnnotation] != began {
		t.Errorf("within the limit the budget allows %d and began %q; want 0 and %q",
			budget.Spec.MaxUnavailable.IntValue(), budget.Annotations[holdSinceAnnotation], began)
	}
	now = now.Add(2 * time.Minute)
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply past the limit: %v", err)
	}
	budget = tasksBudget(t, c)
	if got := budget.Spec.MaxUnavailable.IntValue(); got != 0+1 {
		t.Errorf("past the limit the budget allows %d disruptions; the drain has to win", got)
	}
	if budget.Annotations[holdSinceAnnotation] != began {
		t.Error("the budget forgot when the hold began while an add is still in flight, " +
			"so the next pass would hold again from now and the open window would never come")
	}
}

func TestOnlyANodeEnteringOrLeavingItsAddReconcilesTheControlPlane(t *testing.T) {
	p := nodeAddStepChanged()
	slot := storageNodeIn(simplyblockv1alpha2.StorageNodeStepAwaitingSlot)
	posting := storageNodeIn(simplyblockv1alpha2.StorageNodeStepPosting)
	resolving := storageNodeIn(simplyblockv1alpha2.StorageNodeStepResolving)

	for _, tc := range []struct {
		name     string
		old, new *simplyblockv1alpha2.StorageNode
		want     bool
	}{
		{"takes its slot", slot, posting, true},
		{"moves on inside the add", posting, resolving, false},
		{"a status write inside the add", resolving, resolving, false},
		{"settles", resolving, storageNodeIn(""), true},
		{"a status write outside the add", slot, slot, false},
	} {
		if got := p.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
			t.Errorf("%s: reconciles = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !p.Delete(event.DeleteEvent{Object: resolving}) {
		t.Error("a node deleted in the middle of its add leaves the hold on until the next steady-state pass")
	}
	if p.Create(event.CreateEvent{Object: slot}) {
		t.Error("a node created waiting for its slot reconciles the control plane")
	}
}

// The hold comes back after the open window, for as long as adds are in flight:
// a fleet's adds follow one another, and a hold that was spent after its first
// turn protected only the first twenty minutes of them.
func TestTheHoldRunsInTurns(t *testing.T) {
	for _, tc := range []struct {
		into time.Duration
		held bool
	}{
		{0, true},
		{tasksHoldLimit - time.Second, true},
		{tasksHoldLimit, false},
		{tasksHoldLimit + tasksHoldRelease - time.Second, false},
		{tasksHoldLimit + tasksHoldRelease, true},
		{2*tasksHoldLimit + tasksHoldRelease, false},
		{-time.Minute, true},
	} {
		if got := heldAt(tc.into); got != tc.held {
			t.Errorf("%v into a run of adds: held = %v, want %v", tc.into, got, tc.held)
		}
	}
	// A drain that has been failing retries every five minutes and gives an
	// attempt a minute and a half. The window has to fit both.
	if tasksHoldRelease < 5*time.Minute+90*time.Second {
		t.Errorf("the open window is %v, shorter than one retry of a failing drain", tasksHoldRelease)
	}
}

// Regression: 2026-11-25-node-add-restarted-by-roll — a node that fails keeps
// the step it failed in. Counted as an add in flight, one failed node kept the
// run of adds going for good, and every later add found the hold's turn spent.
func TestAFailedNodeIsNotAnAddInFlight(t *testing.T) {
	for _, step := range []simplyblockv1alpha2.StorageNodeStep{
		simplyblockv1alpha2.StorageNodeStepPosting, simplyblockv1alpha2.StorageNodeStepResolving,
	} {
		node := storageNodeIn(step)
		node.Status.Phase = simplyblockv1alpha2.StorageNodePhaseFailed
		cp := localControlPlane()
		r := &ControlPlaneReconciler{Client: newClient(t, cp, node), Scheme: testScheme(t)}
		hold, err := r.tasksHoldNow(context.Background(), testNamespace)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if hold.held || hold.since != nil {
			t.Errorf("a node that failed in %s holds the task runner", step)
		}
	}
}

// A node has its UUID when the control plane has written its record, which is
// the start of add_node and not the end of it. The runner is still adding it
// until the control plane stops reporting in_creation.
func TestANodeIsBeingAddedUntilTheControlPlaneHasFinishedCreatingIt(t *testing.T) {
	recorded := storageNodeIn("")
	recorded.Status.UUID = theNodeUUID

	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"in_creation", true},
		{"online", false},
		{"unreachable", false},
		{"", false},
	} {
		node := recorded.DeepCopy()
		node.Status.Status = tc.status
		cp := localControlPlane()
		r := &ControlPlaneReconciler{Client: newClient(t, cp, node), Scheme: testScheme(t)}
		hold, err := r.tasksHoldNow(context.Background(), testNamespace)
		if err != nil {
			t.Fatalf("%q: %v", tc.status, err)
		}
		if hold.held != tc.want {
			t.Errorf("a recorded node the control plane reports as %q: held = %v, want %v",
				tc.status, hold.held, tc.want)
		}
	}
}

// A StorageCluster in any namespace belongs to this installation, and its node
// adds are driven by the one task runner.
func TestANodeAddInAnotherNamespaceHoldsTheTaskRunner(t *testing.T) {
	ctx := context.Background()
	elsewhere := storageNodeIn(simplyblockv1alpha2.StorageNodeStepResolving)
	elsewhere.Namespace = "tenant-b"
	cp := localControlPlane()
	c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"), elsewhere)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tasksBudget(t, c).Spec.MaxUnavailable.IntValue(); got != 0 {
		t.Errorf("the budget allows %d disruptions while a node in another namespace is being added", got)
	}

	requests := r.storageNodeRequests(ctx, elsewhere)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(cp) {
		t.Errorf("a node in another namespace wakes %v; want the ControlPlane that holds the install", requests)
	}
}

// The release must not wait on the rest of a pass: a budget left at no
// disruption by a pass that failed further on is a drain nothing lets through.
func TestTheBudgetIsWrittenByItself(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 25, 19, 50, 0, 0, time.UTC)
	cp := localControlPlane()
	c := newClient(t, cp, storageNodeIn(simplyblockv1alpha2.StorageNodeStepResolving))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Now: func() time.Time { return now }}

	if err := r.applyTasksBudget(ctx, cp); err != nil {
		t.Fatalf("apply the budget: %v", err)
	}
	budget := tasksBudget(t, c)
	if got := budget.Spec.MaxUnavailable.IntValue(); got != 0 {
		t.Errorf("the budget allows %d disruptions while a node is being added", got)
	}
	if policy := budget.Spec.UnhealthyPodEvictionPolicy; policy == nil || *policy != policyv1.AlwaysAllow {
		t.Errorf("unhealthyPodEvictionPolicy = %v; a runner that is not ready is adding nothing "+
			"and must not be kept on a host being drained", policy)
	}

	now = now.Add(tasksHoldLimit + time.Minute)
	if err := r.applyTasksBudget(ctx, cp); err != nil {
		t.Fatalf("apply the budget in the open window: %v", err)
	}
	if got := tasksBudget(t, c).Spec.MaxUnavailable.IntValue(); got != 1 {
		t.Errorf("in the open window the budget allows %d disruptions, with nothing else applied", got)
	}

	now = now.Add(tasksHoldRelease)
	if err := r.applyTasksBudget(ctx, cp); err != nil {
		t.Fatalf("apply the budget in the next turn: %v", err)
	}
	if got := tasksBudget(t, c).Spec.MaxUnavailable.IntValue(); got != 0 {
		t.Errorf("in the next turn the budget allows %d disruptions; the hold comes back", got)
	}
}

// A pass that fails on anything else it applies must still open the hold. The
// steps ahead of steady state return early on an error, and one of them is the
// host maintenance that runs while a worker is being drained: a budget written
// after them stayed at no disruption for as long as they kept failing.
func TestAPassThatFailsElsewhereStillOpensTheHold(t *testing.T) {
	ctx := context.Background()
	began := time.Date(2026, 11, 25, 19, 50, 0, 0, time.UTC)
	now := began.Add(tasksHoldLimit + time.Minute)

	cp := localControlPlane()
	cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseAvailable
	held := tasksDisruptionBudget(testNamespace, tasksHold{since: &began, held: true})

	isBudget := func(obj runtime.ApplyConfiguration) bool {
		raw, err := json.Marshal(obj)
		return err == nil && strings.Contains(string(raw), `"kind":"PodDisruptionBudget"`)
	}
	c := windowClient(t, interceptor.Funcs{
		Apply: func(
			ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption,
		) error {
			if !isBudget(obj) {
				return errors.New("nothing but the budget is applied today")
			}
			return cl.Apply(ctx, obj, opts...)
		},
	}, cp, held, storageNodeIn(simplyblockv1alpha2.StorageNodeStepResolving))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Now: func() time.Time { return now }}

	if got := tasksBudget(t, c).Spec.MaxUnavailable.IntValue(); got != 0 {
		t.Fatalf("the budget starts at %d disruptions, want the hold on", got)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)}); err == nil {
		t.Fatal("the pass went through; the test needs one that fails after the budget")
	}
	if got := tasksBudget(t, c).Spec.MaxUnavailable.IntValue(); got != 1 {
		t.Errorf("in the open window the budget allows %d disruptions after a pass that failed "+
			"elsewhere; the drain is refused with nothing counting its turn", got)
	}
}

// onePass does what a reconcile pass of a local control plane applies: the
// runner's budget by itself, then everything else.
func onePass(ctx context.Context, r *ControlPlaneReconciler, cp *simplyblockv1alpha2.ControlPlane) error {
	if err := r.applyTasksBudget(ctx, cp); err != nil {
		return err
	}
	return r.applyEverything(ctx, cp)
}

// A run that began in the future is a clock that went back, or a leader change
// to a replica whose clock is behind. Left as it was, the hold stayed on until
// the clock caught up with the annotation and for a turn after that.
func TestARunThatBeganInTheFutureStartsAgainFromNow(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 25, 19, 50, 0, 0, time.UTC)
	ahead := now.Add(time.Hour)

	cp := localControlPlane()
	c := newClient(t, cp,
		tasksDisruptionBudget(testNamespace, tasksHold{since: &ahead, held: true}),
		storageNodeIn(simplyblockv1alpha2.StorageNodeStepResolving))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Now: func() time.Time { return now }}

	if err := r.applyTasksBudget(ctx, cp); err != nil {
		t.Fatalf("apply the budget: %v", err)
	}
	budget := tasksBudget(t, c)
	if got, want := budget.Annotations[holdSinceAnnotation], now.Format(time.RFC3339); got != want {
		t.Errorf("the run began at %q; want it moved to now, %q, or the hold lasts until the clock "+
			"catches up with it", got, want)
	}
	if got := budget.Spec.MaxUnavailable.IntValue(); got != 0 {
		t.Errorf("the budget allows %d disruptions at the start of the run, want the hold on", got)
	}

	// One turn later the window opens, counted from the moved start. Counted
	// from the annotation it would still be an hour off.
	now = now.Add(tasksHoldLimit + time.Minute)
	if err := r.applyTasksBudget(ctx, cp); err != nil {
		t.Fatalf("apply the budget a turn later: %v", err)
	}
	if got := tasksBudget(t, c).Spec.MaxUnavailable.IntValue(); got != 1 {
		t.Errorf("a turn after the run was moved the budget allows %d disruptions; the window has to open", got)
	}
}

// Every turn of the hold is bounded and the run of them is not. A node the
// control plane never finishes creating keeps the turns coming for good, and
// the control plane says so, naming the node.
func TestARunOfAddsThatGoesOnIsReported(t *testing.T) {
	ctx := context.Background()
	began := time.Date(2026, 11, 25, 19, 50, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		into     time.Duration
		reported bool
	}{
		{"within what adds take", tasksHoldRunReport - time.Minute, false},
		{"past it", tasksHoldRunReport + time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := localControlPlane()
			c := newClient(t, cp,
				tasksDisruptionBudget(testNamespace, tasksHold{since: &began, held: true}),
				storageNodeIn(simplyblockv1alpha2.StorageNodeStepResolving))
			recorder := &recordingRecorder{}
			r := &ControlPlaneReconciler{
				Client: c, Scheme: testScheme(t), Recorder: recorder,
				Now: func() time.Time { return began.Add(tc.into) },
			}
			if err := r.applyTasksBudget(ctx, cp); err != nil {
				t.Fatalf("apply the budget: %v", err)
			}
			message := recorder.last(NodeAddsRunningLong)
			if (message != "") != tc.reported {
				t.Fatalf("%v into a run of adds: reported %q, want reported = %v", tc.into, message, tc.reported)
			}
			if tc.reported && !strings.Contains(message, testNamespace+"/"+theNode) {
				t.Errorf("the report is %q, want it to name the node still being added", message)
			}
		})
	}
}

// The workers of these tests: the one the runner sits on, and another one.
const (
	runnersWorker = "worker-1"
	secondWorker  = "worker-2"
)

// kubeWorker is a Kubernetes Node, cordoned or not.
func kubeWorker(name string, cordoned bool) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Unschedulable: cordoned},
	}
}

// taskRunnerOn is the task runner's pod, scheduled on a worker, or not
// scheduled at all when the worker is empty.
func taskRunnerOn(node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: ComponentTasks + "-5d8f7c9b4-x2k7q", Namespace: testNamespace,
			Labels: map[string]string{appLabel: ComponentTasks},
		},
		Spec: corev1.PodSpec{NodeName: node},
	}
}

// storageNodeOn is a storage node on a worker, in a step.
func storageNodeOn(name, node string, step simplyblockv1alpha2.StorageNodeStep) *simplyblockv1alpha2.StorageNode {
	sn := storageNodeIn(step)
	sn.Name = name
	sn.Spec.WorkerNode = node
	return sn
}

// Regression: 2026-12-17-tasks-hold-own-drain — the runner sat on a worker that
// was itself being added. The add joins the worker to the storage
// MachineConfigPool, the pool drains it, and the hold refused to evict the
// runner because adds were in flight. The adds waited on the pool, the pool on
// the drain, and the drain on the hold: the worker stayed cordoned until the pod
// was deleted by hand, and every other add queued behind it.
func TestTheHoldDoesNotRefuseTheDrainOfAWorkerStillBeingAdded(t *testing.T) {
	recorded := storageNodeOn("node-own", runnersWorker, "")
	recorded.Status.UUID = theNodeUUID
	recorded.Status.Status = simplyblockv1alpha2.StorageNodeStatusInCreation
	// A node that outlived its deadline while its worker joined the pool: the
	// join, and with it the drain, goes on without it.
	failed := storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepResolving)
	failed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseFailed

	for _, own := range []*simplyblockv1alpha2.StorageNode{
		// Diverted out of its add by the cordon, which is what the node
		// controller does: the hold is then kept on by the other add.
		storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepAwaitingWorker),
		// The cordon seen before the node controller diverted it.
		storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepPosting),
		storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepResolving),
		recorded,
		// Queued behind the pool, with its worker already in it.
		storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepAwaitingSlot),
		storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepCheckingHost),
		failed,
	} {
		t.Run(own.Status.Step.State+own.Status.Status+string(own.Status.Phase), func(t *testing.T) {
			ctx := context.Background()
			cp := localControlPlane()
			c := newClient(t, cp,
				kubeWorker(runnersWorker, true), kubeWorker(secondWorker, false),
				taskRunnerOn(runnersWorker), own,
				storageNodeOn("node-other", secondWorker, simplyblockv1alpha2.StorageNodeStepResolving))
			recorder := &recordingRecorder{}
			r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Recorder: recorder}

			if err := r.applyTasksBudget(ctx, cp); err != nil {
				t.Fatalf("apply the budget: %v", err)
			}
			budget := tasksBudget(t, c)
			if got := budget.Spec.MaxUnavailable.IntValue(); got != 1 {
				t.Errorf("the budget allows %d disruptions while the runner's own worker, which a node "+
					"is still being added to, is drained; the add waits on that drain", got)
			}
			if _, kept := budget.Annotations[holdSinceAnnotation]; !kept {
				t.Error("the budget forgot when the run of adds began; a runner that lands elsewhere " +
					"would start a new run and get a fresh turn")
			}
			if message := recorder.last("NodeAddHoldLifted"); !strings.Contains(message, runnersWorker) {
				t.Errorf("the lifted hold is reported as %q, want an event naming worker %s", message, runnersWorker)
			}
		})
	}
}

// The hold is there for a runner on a worker the adds do not touch, and lifting
// it for any cordon would undo it: a drain of that worker is what it refuses.
func TestTheHoldStillProtectsARunnerOffTheWorkersBeingAdded(t *testing.T) {
	online := storageNodeOn("node-own", runnersWorker, "")
	online.Status.UUID = theNodeUUID
	online.Status.Status = "online"
	gone := storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepAwaitingWorker)
	gone.DeletionTimestamp = ptr.To(metav1.Now())
	gone.Finalizers = []string{"storage.simplyblock.io/test"}

	for _, tc := range []struct {
		name    string
		objects []client.Object
	}{
		{"a cordoned worker with no storage node on it", []client.Object{
			kubeWorker(runnersWorker, true), taskRunnerOn(runnersWorker)}},
		{"a cordoned worker whose storage node is online", []client.Object{
			kubeWorker(runnersWorker, true), taskRunnerOn(runnersWorker), online}},
		{"a cordoned worker whose storage node is being deleted", []client.Object{
			kubeWorker(runnersWorker, true), taskRunnerOn(runnersWorker), gone}},
		{"a worker being added that is not cordoned", []client.Object{
			kubeWorker(runnersWorker, false), taskRunnerOn(runnersWorker),
			storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepAwaitingSlot)}},
		{"a runner that is not scheduled yet", []client.Object{
			kubeWorker(runnersWorker, true), taskRunnerOn(""),
			storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepAwaitingWorker)}},
		{"no runner pod at all", []client.Object{
			kubeWorker(runnersWorker, true),
			storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepAwaitingWorker)}},
		{"a runner on a worker the API server does not have", []client.Object{
			taskRunnerOn(runnersWorker),
			storageNodeOn("node-own", runnersWorker, simplyblockv1alpha2.StorageNodeStepAwaitingWorker)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cp := localControlPlane()
			objects := append([]client.Object{cp, kubeWorker(secondWorker, false),
				storageNodeOn("node-other", secondWorker, simplyblockv1alpha2.StorageNodeStepResolving)},
				tc.objects...)
			c := newClient(t, objects...)
			r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

			if err := r.applyTasksBudget(ctx, cp); err != nil {
				t.Fatalf("apply the budget: %v", err)
			}
			if got := tasksBudget(t, c).Spec.MaxUnavailable.IntValue(); got != 0 {
				t.Errorf("the budget allows %d disruptions with an add in flight elsewhere and %s", got, tc.name)
			}
		})
	}
}

// The cordon is what lifts the hold, so the cordon has to wake the control
// plane. Waiting for the steady-state pass leaves the drain refused meanwhile.
func TestACordonOfTheRunnersWorkerWakesTheControlPlane(t *testing.T) {
	cp := localControlPlane()
	c := newClient(t, cp, kubeWorker(runnersWorker, true), kubeWorker(secondWorker, true), taskRunnerOn(runnersWorker))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

	requests := r.nodeRequests(context.Background(), kubeWorker(runnersWorker, true))
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(cp) {
		t.Errorf("a cordon of the runner's worker wakes %v; want the ControlPlane the runner belongs to", requests)
	}
	if requests := r.nodeRequests(context.Background(), kubeWorker(secondWorker, true)); len(requests) != 0 {
		t.Errorf("a cordon of a worker that carries nothing of the control plane wakes %v", requests)
	}
}

// Regression: 2026-12-17-tasks-hold-own-drain — the runner evicted from one
// worker being added was free to land on the next one in the queue, and be in
// the way of that worker's drain in turn. It prefers a worker outside the
// storage plane, and the preference is a fixed part of the template: a term that
// followed the adds would roll the runner, which is what the hold is there to
// prevent.
func TestTheTaskRunnerPrefersAWorkerOutsideTheStoragePlane(t *testing.T) {
	spec := tasksDeployment(localControlPlane()).Spec.Template.Spec
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil {
		t.Fatal("the task runner has no node affinity, so it can land on a worker that is about to be drained " +
			"for its own add")
	}
	affinity := spec.Affinity.NodeAffinity
	if affinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		t.Error("the task runner requires a worker outside the storage plane; on a cluster where every worker " +
			"is a storage worker it would never be scheduled")
	}
	found := false
	for _, term := range affinity.PreferredDuringSchedulingIgnoredDuringExecution {
		for _, expr := range term.Preference.MatchExpressions {
			if expr.Key == "io.simplyblock.storagenodeset" && expr.Operator == corev1.NodeSelectorOpDoesNotExist {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("the task runner's node affinity is %+v; want a preference for workers without "+
			"io.simplyblock.storagenodeset", affinity)
	}
}
