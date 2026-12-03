package pool

// What a StoragePool tells about whether volumes can be made in it: the control
// plane disabling it and enabling it again, and an allowed-nodes list that
// stops resolving to any node and resolves again. Each once, on the change.

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func aReadyPool(mutate ...func(*simplyblockv1alpha2.StoragePool)) *simplyblockv1alpha2.StoragePool {
	return newPool("tenant-a", append([]func(*simplyblockv1alpha2.StoragePool){
		func(p *simplyblockv1alpha2.StoragePool) { p.Status.UUID = testPoolUUID },
	}, mutate...)...)
}

func TestAPoolTheControlPlaneDisablesIsAWarningOnce(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), aReadyPool())
	reconcileSettled(t, r, "tenant-a")
	cp.pool.Status = "inactive"

	reconcileSettled(t, r, "tenant-a")
	// The status is written again while the pool stays disabled: no new news.
	cp.pool.MaxRwIOPS = 5000
	reconcileSettled(t, r, "tenant-a")

	if n := rec.count(PoolInactive); n != 1 || !rec.hasTyped(corev1.EventTypeWarning, PoolInactive) {
		t.Fatalf("%d %s Warning(s), want one: %+v", n, PoolInactive, rec.events)
	}
	if note := rec.noteOf(PoolInactive); !strings.Contains(note, testPoolUUID) || !strings.Contains(note, "no volume") {
		t.Errorf("message %q does not name the pool and what it means", note)
	}

	cp.pool.Status = "online"
	reconcileSettled(t, r, "tenant-a")
	if !rec.hasTyped(corev1.EventTypeNormal, PoolActive) || rec.count(PoolActive) != 1 {
		t.Errorf("no single Normal %s once it is enabled again: %+v", PoolActive, rec.events)
	}
}

func TestAPoolWhoseAllowedNodesAllVanishIsAWarningOnce(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	pool := aReadyPool(func(p *simplyblockv1alpha2.StoragePool) { p.Spec.AllowedNodes = []string{"worker-gone"} })
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), pool)

	reconcileSettled(t, r, "tenant-a")
	// The status is written again while nothing resolves: no new news.
	cp.pool.MaxRwIOPS = 5000
	reconcileSettled(t, r, "tenant-a")

	if n := rec.count(AllowedNodesUnresolved); n != 1 || !rec.hasTyped(corev1.EventTypeWarning, AllowedNodesUnresolved) {
		t.Fatalf("%d %s Warning(s), want one: %+v", n, AllowedNodesUnresolved, rec.events)
	}
	if note := rec.noteOf(AllowedNodesUnresolved); !strings.Contains(note, "worker-gone") {
		t.Errorf("message %q does not name the nodes it looked for", note)
	}

	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-gone", UID: "worker-gone-uid"}}
	if err := r.Create(context.Background(), worker); err != nil {
		t.Fatal(err)
	}
	reconcileSettled(t, r, "tenant-a")
	if !rec.hasTyped(corev1.EventTypeNormal, AllowedNodesResolved) {
		t.Errorf("no Normal %s once a node resolves again: %+v", AllowedNodesResolved, rec.events)
	}
}
