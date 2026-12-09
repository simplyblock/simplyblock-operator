// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the Kubernetes observer, against a fake client whose reads fail on
// demand: O-38 to O-40 as the observer sees them, and the pod and node facts
// the decisions rest on.

package mdsfailover

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type sessionSet map[string]bool

func (s sessionSet) HasSession(pod string) bool { return s[pod] }

func (s sessionSet) SessionSince(pod string) time.Time {
	if s[pod] {
		return linkedAt
	}
	return time.Time{}
}

var linkedAt = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

func observerFixture() []client.Object {
	selector := map[string]string{"app": stsName}
	two := int32(2)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: stsName, Namespace: "ns", UID: "sts-uid",
			Labels: map[string]string{ClusterLabel: simCluster},
			Annotations: map[string]string{
				AnnotationActive: pod0, AnnotationActiveInstance: boot0, AnnotationEpoch: "4",
				AnnotationStateVolume: "state-handle",
			},
		},
		Spec:   appsv1.StatefulSetSpec{Replicas: &two, Selector: &metav1.LabelSelector{MatchLabels: selector}},
		Status: appsv1.StatefulSetStatus{UpdateRevision: rev2},
	}
	pod := func(name, node, uid, cid string, ready bool) *corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "ns", UID: types.UID(uid),
				Labels: map[string]string{"app": stsName, revisionLabel: rev1},
			},
			Spec: corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{
				PodIP:      "10.0.0.1",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: ContainerName, ContainerID: cid},
				},
			},
		}
	}
	node := func(name string, ready bool) *corev1.Node {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
			},
		}
	}
	return []client.Object{
		sts,
		pod(pod1, "n2", "u1", "c1", true), pod(pod0, "n1", "u0", "c0", false),
		node("n1", false), node("n2", true),
	}
}

func TestObserverReadsTheRecordGuestsAndNodes(t *testing.T) {
	cl := fake.NewClientBuilder().WithObjects(observerFixture()...).Build()
	obs := &KubeObserver{
		Client: cl, Namespace: "ns", StatefulSet: stsName, Clock: newFakeClock(),
		Sessions: sessionSet{pod1: true},
	}
	got, err := obs.Observe(context.Background())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if got.Cluster != simCluster || got.StatefulSetUID != "sts-uid" || got.StateVolume != "state-handle" ||
		got.Replicas != 2 || got.UpdateRevision != rev2 {
		t.Errorf("observation = %+v", got)
	}
	if got.Record != (Record{Active: pod0, Instance: boot0, Epoch: 4}) {
		t.Errorf("record = %+v", got.Record)
	}
	if len(got.Guests) != 2 || got.Guests[0].Pod != pod0 || got.Guests[1].Pod != pod1 {
		t.Fatalf("guests = %+v, want mds-0 then mds-1", got.Guests)
	}
	g0, g1 := got.Guests[0], got.Guests[1]
	if g0.Ready || g0.NodeReady || g0.HasSession || g0.Instance != boot0 {
		t.Errorf("mds-0 = %+v", g0)
	}
	if !g1.Ready || !g1.NodeReady || !g1.HasSession || g1.Ordinal != 1 {
		t.Errorf("mds-1 = %+v", g1)
	}
}

func TestObserverTreatsAMissingNodeAsNotReady(t *testing.T) {
	objs := observerFixture()
	cl := fake.NewClientBuilder().WithObjects(objs...).Build()
	if err := cl.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}); err != nil {
		t.Fatal(err)
	}
	obs := &KubeObserver{Client: cl, Namespace: "ns", StatefulSet: stsName, Clock: newFakeClock()}
	got, err := obs.Observe(context.Background())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if got.Guests[0].NodeReady {
		t.Error("a deleted node reads Ready")
	}
}

// leaseFixture is observerFixture with mds-1 on n2 as the recorded active, so
// n2's Lease is the one the observer reads.
func leaseFixture() []client.Object {
	objs := observerFixture()
	for _, o := range objs {
		if sts, ok := o.(*appsv1.StatefulSet); ok {
			sts.Annotations[AnnotationActive] = pod1
			sts.Annotations[AnnotationActiveInstance] = "u1/c1"
		}
	}
	return objs
}

// setNodeReady sets the Ready condition of node in objs.
func setNodeReady(objs []client.Object, node string, status corev1.ConditionStatus) {
	for _, o := range objs {
		if n, ok := o.(*corev1.Node); ok && n.Name == node {
			n.Status.Conditions[0].Status = status
		}
	}
}

// activeNodeLease is the Lease of n2, the node of leaseFixture's active guest.
func activeNodeLease(renewed time.Time, durationSeconds int32) *coordinationv1.Lease {
	at := metav1.NewMicroTime(renewed)
	l := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "n2", Namespace: corev1.NamespaceNodeLease},
		Spec:       coordinationv1.LeaseSpec{RenewTime: &at},
	}
	if durationSeconds > 0 {
		l.Spec.LeaseDurationSeconds = &durationSeconds
	}
	return l
}

func renewLease(t *testing.T, cl client.Client, node string, at time.Time) {
	t.Helper()
	var l coordinationv1.Lease
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: corev1.NamespaceNodeLease, Name: node}, &l); err != nil {
		t.Fatal(err)
	}
	mt := metav1.NewMicroTime(at)
	l.Spec.RenewTime = &mt
	if err := cl.Update(context.Background(), &l); err != nil {
		t.Fatal(err)
	}
}

// observeActive is the fixture's active guest, ordinal 1, as one pass sees it.
func observeActive(t *testing.T, obs *KubeObserver) Guest {
	t.Helper()
	got, err := obs.Observe(context.Background())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	return got.Guests[1]
}

// Regression: SFAM-2868. A dead node's Ready stays True for the node
// controller's grace (50 s on 1.36), which held an MDS takeover ~73 s. A Lease
// the operator has seen unchanged for half its duration reads as a silent node.
func TestObserverTreatsALeaseUnchangedForHalfItsDurationAsSilent(t *testing.T) {
	clk := newFakeClock()
	cl := fake.NewClientBuilder().WithObjects(append(leaseFixture(), activeNodeLease(clk.Now(), 40))...).Build()
	obs := &KubeObserver{Client: cl, LeaseReader: cl, Namespace: "ns", StatefulSet: stsName, Clock: clk}

	if g := observeActive(t, obs); !g.NodeReady || g.NodeSilent {
		t.Fatalf("first sight of a Lease = %+v, want Ready and not silent", g)
	}
	clk.advance(20 * time.Second)
	if g := observeActive(t, obs); !g.NodeReady || g.NodeSilent {
		t.Errorf("Lease unchanged for exactly 20 s = %+v, want Ready", g)
	}
	clk.advance(time.Second)
	if g := observeActive(t, obs); g.NodeReady || !g.NodeSilent {
		t.Errorf("Lease unchanged for 21 s = %+v, want not Ready and silent", g)
	}
}

// A node whose clock runs an hour behind the operator's still renews: its
// Lease changes, so it is judged by when the operator saw it change.
func TestObserverJudgesALeaseByTheOperatorsClockNotTheNodes(t *testing.T) {
	clk := newFakeClock()
	behind := clk.Now().Add(-time.Hour)
	cl := fake.NewClientBuilder().WithObjects(append(leaseFixture(), activeNodeLease(behind, 40))...).Build()
	obs := &KubeObserver{Client: cl, LeaseReader: cl, Namespace: "ns", StatefulSet: stsName, Clock: clk}

	for i := 1; i <= 6; i++ {
		clk.advance(10 * time.Second)
		renewLease(t, cl, "n2", behind.Add(time.Duration(i)*10*time.Second))
		if g := observeActive(t, obs); !g.NodeReady || g.NodeSilent {
			t.Fatalf("renewal %d of a node an hour behind = %+v, want Ready", i, g)
		}
	}
}

// A kubelet configured for a 120 s Lease renews every 30 s; a fixed threshold
// below that would call every such node silent.
func TestObserverDerivesTheStaleThresholdFromTheLeaseDuration(t *testing.T) {
	clk := newFakeClock()
	cl := fake.NewClientBuilder().WithObjects(append(leaseFixture(), activeNodeLease(clk.Now(), 120))...).Build()
	obs := &KubeObserver{Client: cl, LeaseReader: cl, Namespace: "ns", StatefulSet: stsName, Clock: clk}
	observeActive(t, obs)

	clk.advance(30 * time.Second)
	if g := observeActive(t, obs); !g.NodeReady {
		t.Errorf("a 120 s Lease unchanged for 30 s = %+v, want Ready", g)
	}
	clk.advance(31 * time.Second)
	if g := observeActive(t, obs); g.NodeReady || !g.NodeSilent {
		t.Errorf("a 120 s Lease unchanged for 61 s = %+v, want silent", g)
	}
}

// Failover worked before it read Leases; a Lease it cannot read must not stop it.
func TestObserverFallsBackToTheNodeConditionWhenTheLeaseCannotBeRead(t *testing.T) {
	clk := newFakeClock()
	objs := append(leaseFixture(), activeNodeLease(clk.Now(), 40))
	cl := fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*coordinationv1.Lease); ok {
				return apierrors.NewForbidden(coordinationv1.Resource("leases"), key.Name, errors.New("no grant"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	obs := &KubeObserver{Client: cl, LeaseReader: cl, Namespace: "ns", StatefulSet: stsName, Clock: clk}
	got, err := obs.Observe(context.Background())
	if err != nil {
		t.Fatalf("Observe with an unreadable Lease: %v, want the node condition to stand", err)
	}
	if g := got.Guests[1]; !g.NodeReady || g.NodeSilent {
		t.Errorf("guest on a Ready node with an unreadable Lease = %+v, want Ready", g)
	}
}

// Ready Unknown is the node controller's verdict after its grace: silence it
// already measured. Ready False is the kubelet itself reporting, so the node
// is alive.
func TestObserverTellsASilentNodeFromOneReportingNotReady(t *testing.T) {
	for _, tc := range []struct {
		status corev1.ConditionStatus
		silent bool
	}{
		{corev1.ConditionUnknown, true},
		{corev1.ConditionFalse, false},
	} {
		objs := observerFixture()
		for _, o := range objs {
			if n, ok := o.(*corev1.Node); ok && n.Name == "n2" {
				n.Status.Conditions[0].Status = tc.status
			}
		}
		cl := fake.NewClientBuilder().WithObjects(objs...).Build()
		obs := &KubeObserver{Client: cl, Namespace: "ns", StatefulSet: stsName, Clock: newFakeClock()}
		if g := observeActive(t, obs); g.NodeReady || g.NodeSilent != tc.silent {
			t.Errorf("Ready=%s: guest = %+v, want not Ready and silent=%v", tc.status, g, tc.silent)
		}
	}
}

func failingClient(objs []client.Object, failures *int, kind string) client.Client {
	return fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Node); ok && kind == "node" && *failures > 0 {
				*failures--
				return errors.New("apiserver blip")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok && kind == "pods" && *failures > 0 {
				*failures--
				return errors.New("apiserver blip")
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
}

func TestO38AnObservationRetriesABlipedRead(t *testing.T) {
	failures := 1
	clk := newFakeClock()
	obs := &KubeObserver{
		Client:    failingClient(observerFixture(), &failures, "pods"),
		Namespace: "ns", StatefulSet: stsName, Clock: clk,
	}
	if _, err := obs.Observe(context.Background()); err != nil {
		t.Fatalf("Observe: %v, want the retry to succeed", err)
	}
	if len(clk.sleeps) != 1 {
		t.Errorf("sleeps = %v, want one 2s pause", clk.sleeps)
	}
}

func TestO39AnObservationFailsWhenEveryRetryFails(t *testing.T) {
	failures := 100
	obs := &KubeObserver{
		Client:    failingClient(observerFixture(), &failures, "node"),
		Namespace: "ns", StatefulSet: stsName, Clock: newFakeClock(),
	}
	if _, err := obs.Observe(context.Background()); err == nil {
		t.Fatal("want an error when a node read fails every time")
	}
}

func TestO40TheThirdRetryOfANodeReadStillDecides(t *testing.T) {
	failures := 3
	obs := &KubeObserver{
		Client:    failingClient(observerFixture(), &failures, "node"),
		Namespace: "ns", StatefulSet: stsName, Clock: newFakeClock(),
	}
	if _, err := obs.Observe(context.Background()); err != nil {
		t.Fatalf("Observe: %v, want success on the third retry", err)
	}
	failures = 4
	if _, err := obs.Observe(context.Background()); err == nil {
		t.Fatal("want an error when the third retry fails too")
	}
}

func TestOrdinalAndInstance(t *testing.T) {
	if Ordinal("mds-12") != 12 || Ordinal(stsName) != -1 || Ordinal("mds-x") != -1 {
		t.Error("Ordinal is wrong")
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "u"}}
	if Instance(pod) != "u" {
		t.Errorf("a pod with no runner = %q, want its UID", Instance(pod))
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: ContainerName, ContainerID: "c"}}
	if Instance(pod) != "u/c" {
		t.Errorf("a pod with a runner = %q, want uid/containerID", Instance(pod))
	}
}

// Regression: Ordinal and utils.MDSStatefulSetNameOfPod split the same pod name
// with different checks, so a name one refused the other read an ordinal from.
func TestOrdinalRefusesWhatIsNotAPodName(t *testing.T) {
	for _, name := range []string{"", "mds", "mds-", "mds-x", "-1", "mds-+5", "mds-4294967296"} {
		if got := Ordinal(name); got != -1 {
			t.Errorf("Ordinal(%q) = %d, want -1", name, got)
		}
	}
}

// Review of PR #1011: a cached Lease freezes when the operator's watch stalls,
// and every node would then read silent. The Lease is read uncached.
func TestObserverReadsTheLeaseUncachedSoAStalledWatchFreezesNothing(t *testing.T) {
	clk := newFakeClock()
	cached := fake.NewClientBuilder().WithObjects(append(leaseFixture(), activeNodeLease(clk.Now(), 40))...).Build()
	live := fake.NewClientBuilder().WithObjects(activeNodeLease(clk.Now(), 40)).Build()
	obs := &KubeObserver{Client: cached, LeaseReader: live, Namespace: "ns", StatefulSet: stsName, Clock: clk}

	for range 4 {
		if g := observeActive(t, obs); !g.NodeReady || g.NodeSilent {
			t.Fatalf("a Lease the API server shows renewed = %+v, want Ready and not silent", g)
		}
		clk.advance(10 * time.Second)
		renewLease(t, live, "n2", clk.Now())
	}
}

func TestObserverWithoutALeaseReaderReadsTheNodeConditionAlone(t *testing.T) {
	clk := newFakeClock()
	cl := fake.NewClientBuilder().WithObjects(append(leaseFixture(), activeNodeLease(clk.Now(), 40))...).Build()
	obs := &KubeObserver{Client: cl, Namespace: "ns", StatefulSet: stsName, Clock: clk}
	observeActive(t, obs)
	clk.advance(time.Minute)
	if g := observeActive(t, obs); !g.NodeReady || g.NodeSilent {
		t.Errorf("no Lease reader, Ready node = %+v, want Ready", g)
	}
}

// leaseReads records the Leases read and can hang until the caller gives up.
type leaseReads struct {
	client.Reader
	hang  bool
	nodes []string
}

func (r *leaseReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.nodes = append(r.nodes, key.Name)
	if r.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

// Review of PR #1011: a hung API server held each uncached Lease GET ~45 s,
// stalling every MDS StatefulSet behind it. A Lease read has a short deadline.
func TestObserverGivesUpOnALeaseReadThatHangs(t *testing.T) {
	clk := newFakeClock()
	cl := fake.NewClientBuilder().WithObjects(append(leaseFixture(), activeNodeLease(clk.Now(), 40))...).Build()
	obs := &KubeObserver{Client: cl, LeaseReader: &leaseReads{Reader: cl, hang: true}, Namespace: "ns", StatefulSet: stsName, Clock: clk}

	done := make(chan Guest, 1)
	go func() { done <- observeActive(t, obs) }()
	select {
	case g := <-done:
		if !g.NodeReady || g.NodeSilent {
			t.Errorf("guest after a Lease read that timed out = %+v, want the node condition to stand", g)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Observe still blocked on a hung Lease read after 5 s")
	}
}

// Review of PR #1011: only the active's silence decides anything, so only its
// node's Lease is read, one uncached GET per pass.
func TestObserverReadsOnlyTheActivesLease(t *testing.T) {
	clk := newFakeClock()
	objs := leaseFixture()
	setNodeReady(objs, "n1", corev1.ConditionTrue)
	cl := fake.NewClientBuilder().WithObjects(append(objs, activeNodeLease(clk.Now(), 40))...).Build()
	reads := &leaseReads{Reader: cl}
	obs := &KubeObserver{Client: cl, LeaseReader: reads, Namespace: "ns", StatefulSet: stsName, Clock: clk}

	observeActive(t, obs)
	if len(reads.nodes) != 1 || reads.nodes[0] != "n2" {
		t.Errorf("Leases read = %v, want only n2, the active's node", reads.nodes)
	}
}

// Review of PR #1011: a node that no longer hosts the active is forgotten, so
// node churn cannot grow the observer's memory.
func TestObserverForgetsTheLeasesItNoLongerReads(t *testing.T) {
	clk := newFakeClock()
	objs := leaseFixture()
	setNodeReady(objs, "n1", corev1.ConditionTrue)
	n1 := activeNodeLease(clk.Now(), 40)
	n1.Name = "n1"
	cl := fake.NewClientBuilder().WithObjects(append(objs, activeNodeLease(clk.Now(), 40), n1)...).Build()
	obs := &KubeObserver{Client: cl, LeaseReader: cl, Namespace: "ns", StatefulSet: stsName, Clock: clk}
	observeActive(t, obs)

	var sts appsv1.StatefulSet
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: stsName}, &sts); err != nil {
		t.Fatal(err)
	}
	sts.Annotations[AnnotationActive], sts.Annotations[AnnotationActiveInstance] = pod0, boot0
	if err := cl.Update(context.Background(), &sts); err != nil {
		t.Fatal(err)
	}
	observeActive(t, obs)
	if _, kept := obs.leases["n2"]; kept || len(obs.leases) != 1 {
		t.Errorf("Leases remembered = %v, want only n1, the active's node now", obs.leases)
	}
}

// Review of PR #1011: a kubelet that reported NotReady still renews its Lease.
// If its node then loses power, Ready stays False for the node controller's
// grace, so the Lease is what shows the node went silent.
func TestObserverReadsTheLeaseOfANodeReportingNotReady(t *testing.T) {
	clk := newFakeClock()
	objs := leaseFixture()
	setNodeReady(objs, "n2", corev1.ConditionFalse)
	cl := fake.NewClientBuilder().WithObjects(append(objs, activeNodeLease(clk.Now(), 40))...).Build()
	obs := &KubeObserver{Client: cl, LeaseReader: cl, Namespace: "ns", StatefulSet: stsName, Clock: clk}

	if g := observeActive(t, obs); g.NodeSilent {
		t.Fatalf("NotReady node with a fresh Lease = %+v, want not silent", g)
	}
	clk.advance(21 * time.Second)
	if g := observeActive(t, obs); g.NodeReady || !g.NodeSilent {
		t.Errorf("NotReady node whose Lease stopped 21 s ago = %+v, want silent", g)
	}
}

// The failover judges a standby as a witness by when its session began.
func TestObserverReportsWhenEachSessionBegan(t *testing.T) {
	cl := fake.NewClientBuilder().WithObjects(observerFixture()...).Build()
	obs := &KubeObserver{Client: cl, Namespace: "ns", StatefulSet: stsName, Sessions: sessionSet{pod1: true}, Clock: newFakeClock()}
	got, err := obs.Observe(context.Background())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !got.Guests[1].SessionSince.Equal(linkedAt) || !got.Guests[0].SessionSince.IsZero() {
		t.Errorf("SessionSince = %v, %v; want zero for mds-0 and %v for mds-1",
			got.Guests[0].SessionSince, got.Guests[1].SessionSince, linkedAt)
	}
}
