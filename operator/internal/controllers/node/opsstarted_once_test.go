package node

// An operation is announced as started once. The first pass writes twice: the
// lock moves it to Running, then the start enters its first step. A cache that
// delivered the version in between hands the next pass an operation that is
// Running with no step; that pass skips the lock and enters the first step
// again, its write conflicts, and the retry reads the operation as it is. It
// must neither announce the start again nor move the first step's deadline
// (seen on cluster_111: OperationStarted counted twice on one StorageNodeOps).

import (
	"context"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// startedOp is the operation these tests start.
const startedOp = "a-suspend-once"

func countReason(rec *events.FakeRecorder, reason string) int {
	n := 0
	for _, e := range drainReasons(rec) {
		if strings.Contains(e, " "+reason+" ") {
			n++
		}
	}
	return n
}

func TestAnOperationIsAnnouncedAsStartedOnce(t *testing.T) {
	ops := anOperation(startedOp, simplyblockv1alpha2.StorageNodeOpsActionSuspend)
	ops.Finalizers = []string{OpsFinalizer}

	// stale is the operation as a lagging cache would hand the second pass:
	// the version between the lock's write and the start's.
	var (
		mu         sync.Mutex
		stale      *simplyblockv1alpha2.StorageNodeOps
		serveStale bool
	)
	funcs := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
		obj client.Object, opts ...client.GetOption) error {
		mu.Lock()
		useStale := serveStale && stale != nil && key.Name == startedOp
		if useStale {
			serveStale = false
		}
		mu.Unlock()
		if target, ok := obj.(*simplyblockv1alpha2.StorageNodeOps); ok && useStale {
			stale.DeepCopyInto(target)
			return nil
		}
		return c.Get(ctx, key, obj, opts...)
	}}
	r, apiClient := anOpsWorldWith(t, aControlPlane(), funcs, ops)

	pass(t, r, startedOp)
	started := operationRead(t, apiClient, startedOp)
	if started.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseRunning || started.Status.Step.State == "" {
		t.Fatalf("status %+v after the first pass, want Running in its first step", started.Status)
	}
	stale = started.DeepCopy()
	stale.Status.Step.State, stale.Status.Step.Deadline, stale.Status.Step.Claim = "", nil, nil
	stale.ResourceVersion = "1"
	rec := r.Recorder.(*events.FakeRecorder)
	first := countReason(rec, OperationStarted)
	if first == 0 {
		t.Fatal("the first pass announced no start")
	}

	mu.Lock()
	serveStale = true
	mu.Unlock()
	pass(t, r, startedOp)

	if again := countReason(rec, OperationStarted); again != 0 {
		t.Errorf("a pass from a stale copy announced the start %d more time(s)", again)
	}
	after := operationRead(t, apiClient, startedOp)
	if !after.Status.Step.Deadline.Equal(started.Status.Step.Deadline) {
		t.Errorf("the first step's deadline moved from %v to %v", started.Status.Step.Deadline, after.Status.Step.Deadline)
	}
}
