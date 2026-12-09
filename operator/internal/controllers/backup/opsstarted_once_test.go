package backup

// An operation is announced as started once: a pass that read a cached copy
// from before the start, and finds the first step entered once its write
// conflicts, neither announces the start again nor moves that step's deadline.

import (
	"context"
	"strings"
	"testing"

	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestARestoreIsAnnouncedAsStartedOnce(t *testing.T) {
	r := opsReconciler(t, nil, restoreOps("restore-1"))
	ctx := context.Background()
	start := func(ops *simplyblockv1alpha2.StorageBackupOps) {
		t.Helper()
		machine, err := restoreGraph().FromSnapshot(ctx, statemachine.Action(ops.Spec.Action),
			statemachine.FromKube[step](ops.Status.Step))
		if err != nil {
			t.Fatal(err)
		}
		defer machine.Close()
		if _, err := r.enterInitialStep(ctx, ops, machine); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *simplyblockv1alpha2.StorageBackupOps {
		var ops simplyblockv1alpha2.StorageBackupOps
		if err := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "restore-1"}, &ops); err != nil {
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

	n := 0
	rec := r.Recorder.(*events.FakeRecorder)
	for len(rec.Events) > 0 {
		if strings.Contains(<-rec.Events, " "+ReasonOperationStarted+" ") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("OperationStarted recorded %d times, want once", n)
	}
	if after := read(); !after.Status.Step.Deadline.Equal(started.Status.Step.Deadline) {
		t.Errorf("the first step's deadline moved from %v to %v", started.Status.Step.Deadline, after.Status.Step.Deadline)
	}
}
