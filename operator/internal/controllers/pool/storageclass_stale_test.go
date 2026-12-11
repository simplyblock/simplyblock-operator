// Tests for a pool class left behind by an earlier cluster of the same name.
//
// A StorageClass is cluster-scoped, so deleting a StorageCluster's namespace,
// which is how the operator is reinstalled, leaves the class it wrote. The new
// cluster's pool finds the name taken by a class that carries its labels, and
// adopting it as it stands binds every new claim to the old cluster's ID, where
// provisioning fails. Its parameters are immutable, so the class is replaced.

package pool

import (
	"context"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// staleClusterUUID is the backend ID of the cluster a reinstall replaced.
const staleClusterUUID = "0b9e7d52-1f3a-4c86-8e2d-5a7f9c1e4d60"

// staleDefaultClass is the default pool's class as an earlier cluster called
// testCluster in testNamespace wrote it.
func staleDefaultClass() *storagev1.StorageClass {
	return newClass(DefaultStorageClassName(testNamespace, testCluster), map[string]string{
		LabelNamespace: testNamespace,
		LabelCluster:   testCluster,
		LabelPool:      DefaultPoolName(testCluster),
		LabelManagedBy: ManagedByStorageCluster,
	}, map[string]string{
		kube.ParamClusterID: staleClusterUUID,
		kube.ParamPool:      DefaultPoolName(testCluster),
	})
}

// clusterIDOf reads back the cluster_id the named class provisions on.
func clusterIDOf(t *testing.T, r *StoragePoolReconciler, name string) string {
	t.Helper()
	var class storagev1.StorageClass
	if err := r.Get(context.Background(), client.ObjectKey{Name: name}, &class); err != nil {
		t.Fatalf("storage class %q is missing: %v", name, err)
	}
	return class.Parameters[kube.ParamClusterID]
}

// Regression: after a reinstall the default pool adopted the old cluster's class
// and every claim through it failed to provision (EKS, 2026-12-10).
func TestAClassLeftByAnEarlierClusterIsReplaced(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	name := DefaultPoolName(testCluster)
	defaultPool := newPool(name, func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), defaultPool, staleDefaultClass())

	p, _ := reconcileSettled(t, r, name)

	className := DefaultStorageClassName(testNamespace, testCluster)
	if got := clusterIDOf(t, r, className); got != testClusterUUID {
		t.Errorf("cluster_id = %q, want %q: the class still provisions on the cluster that was replaced",
			got, testClusterUUID)
	}
	if p.Status.DefaultStorageClassName != className {
		t.Errorf("status.defaultStorageClassName = %q, want %q", p.Status.DefaultStorageClassName, className)
	}
	if !rec.has(StorageClassReplaced) {
		t.Errorf("no %s event, so nothing says the class was rewritten: %+v", StorageClassReplaced, rec.events)
	}
}

// A pool that adopted the old cluster's class before the replacement existed
// has it replaced too: its status already names the class, which otherwise
// stops the class from being looked at again.
func TestAStaleClassAlreadyAdoptedIsReplaced(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	name := DefaultPoolName(testCluster)
	className := DefaultStorageClassName(testNamespace, testCluster)
	defaultPool := newPool(name, func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Status.DefaultStorageClassName = className
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), defaultPool, staleDefaultClass())

	reconcileSettled(t, r, name)

	if got := clusterIDOf(t, r, className); got != testClusterUUID {
		t.Errorf("cluster_id = %q, want %q", got, testClusterUUID)
	}
}

// A class that is this cluster's own is left alone, however often the pool is
// reconciled.
func TestACurrentClassIsNotReplaced(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	name := DefaultPoolName(testCluster)
	defaultPool := newPool(name, func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), defaultPool)

	reconcileSettled(t, r, name)
	reconcileSettled(t, r, name)

	if rec.has(StorageClassReplaced) {
		t.Errorf("the operator replaced the class it had just written for this cluster: %+v", rec.events)
	}
}
