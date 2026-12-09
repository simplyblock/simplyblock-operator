package cluster

// An operation is announced as started once: a pass that read a cached copy
// from before the start, and finds the first step entered once its write
// conflicts, neither announces the start again nor moves that step's deadline.

import (
	"context"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestAClusterOperationIsAnnouncedAsStartedOnce(t *testing.T) {
	rec := &recorder{}
	r := newOpsReconciler(t, &fakeControlPlane{}, rec, newTestCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionActivate))
	ctx := context.Background()
	start := func(ops *simplyblockv1alpha2.StorageClusterOps) {
		t.Helper()
		machine, err := graphs().FromSnapshot(ctx, action(ops.Spec.Action), statemachine.FromKube[step](ops.Status.Step))
		if err != nil {
			t.Fatal(err)
		}
		defer machine.Close()
		if _, err := r.enterInitialStep(ctx, ops, machine); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *simplyblockv1alpha2.StorageClusterOps {
		var ops simplyblockv1alpha2.StorageClusterOps
		if err := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testOpsName}, &ops); err != nil {
			t.Fatal(err)
		}
		return &ops
	}

	start(read())
	started := read()
	stale := started.DeepCopy()
	stale.Status.Step.State, stale.Status.Step.Deadline = "", nil
	stale.ResourceVersion = "1"
	start(stale)

	if n := rec.count(OperationStarted); n != 1 {
		t.Errorf("OperationStarted recorded %d times, want once", n)
	}
	if after := read(); !after.Status.Step.Deadline.Equal(started.Status.Step.Deadline) {
		t.Errorf("the first step's deadline moved from %v to %v", started.Status.Step.Deadline, after.Status.Step.Deadline)
	}
}
