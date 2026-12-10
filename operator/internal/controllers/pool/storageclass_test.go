// Tests for the StorageClass the operator writes for a pool that asks for one
// through spec.storageClass: that it is written at all, what it is called, what
// a field left out of spec.storageClass defaults to in the class, and that the
// DHCHAP node selector reaches it.
//
// The selector tests matter more than they look. StorageClass.parameters is
// immutable, so a class written one pass before the selector key can be stated
// never gains it, and every volume of the pool is then unrestricted for as long
// as the class exists.

package pool

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// annotationIsDefaultClass is Kubernetes' own marker for the cluster's default
// StorageClass, spelled out here rather than taken from the code under test.
const annotationIsDefaultClass = "storageclass.kubernetes.io/is-default-class"

// readClass returns the named class, failing the test when it was not written.
func readClass(t *testing.T, r *StoragePoolReconciler, name string) *storagev1.StorageClass {
	t.Helper()
	var class storagev1.StorageClass
	if err := r.Get(context.Background(), client.ObjectKey{Name: name}, &class); err != nil {
		t.Fatalf("storage class %q was not written: %v", name, err)
	}
	return &class
}

// tenantAClassName is the name the class of pool tenant-a in the test cluster
// is expected to carry: the default pool's name for the cluster, then the pool.
func tenantAClassName() string {
	return DefaultStorageClassName(testNamespace, testCluster) + "-tenant-a"
}

// A pool with spec.storageClass present and empty gets a class, and every field
// it left out takes the default the API documents.
func TestAPoolAskingForAClassGetsOneWithTheDefaults(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	pool := newPool("tenant-a", func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Spec.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{IOPS: ptr.To[int32](5000)}
		p.Spec.StorageClass = &simplyblockv1alpha2.PoolStorageClass{}
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), pool)

	p, _ := reconcileSettled(t, r, "tenant-a")

	name := tenantAClassName()
	if p.Status.DefaultStorageClassName != name {
		t.Errorf("status.defaultStorageClassName = %q, want %q", p.Status.DefaultStorageClassName, name)
	}
	class := readClass(t, r, name)

	if class.Provisioner != "csi.simplyblock.io" {
		t.Errorf("provisioner = %q, want csi.simplyblock.io", class.Provisioner)
	}
	if got := ptr.From(class.VolumeBindingMode, ""); got != storagev1.VolumeBindingWaitForFirstConsumer {
		t.Errorf("volumeBindingMode = %q, want WaitForFirstConsumer", got)
	}
	if got := ptr.From(class.ReclaimPolicy, ""); got != corev1.PersistentVolumeReclaimDelete {
		t.Errorf("reclaimPolicy = %q, want Delete", got)
	}
	if !ptr.From(class.AllowVolumeExpansion, false) {
		t.Error("allowVolumeExpansion is not true")
	}
	if len(class.MountOptions) != 0 {
		t.Errorf("mountOptions = %v, want none", class.MountOptions)
	}
	if _, ok := class.Annotations[annotationIsDefaultClass]; ok {
		t.Errorf("the class is marked as the cluster default: %v", class.Annotations)
	}

	wantLabels := AssignmentLabels(p)
	wantLabels[LabelManagedBy] = ManagedByStorageCluster
	if diff := cmp.Diff(wantLabels, class.Labels); diff != "" {
		t.Errorf("labels (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(ClassParameters(p, testClusterUUID), class.Parameters); diff != "" {
		t.Errorf("parameters (-want +got):\n%s", diff)
	}
	if got := class.Parameters[kube.ParamMaxIOPS]; got != "5000" {
		t.Errorf("%s = %q, want the pool's volume default 5000", kube.ParamMaxIOPS, got)
	}
	if !rec.has(StorageClassCreated) {
		t.Errorf("no %s event: %+v", StorageClassCreated, rec.events)
	}
}

// Every field of spec.storageClass reaches the class.
func TestThePoolsClassSettingsReachTheClass(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	pool := newPool("tenant-a", func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Spec.StorageClass = &simplyblockv1alpha2.PoolStorageClass{
			ReclaimPolicy:          corev1.PersistentVolumeReclaimRetain,
			VolumeBindingMode:      storagev1.VolumeBindingImmediate,
			DisableVolumeExpansion: true,
			MountOptions:           []string{"noatime", "nodiscard"},
			EnableClusterDefault:   true,
		}
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), pool)

	reconcileSettled(t, r, "tenant-a")

	class := readClass(t, r, tenantAClassName())
	if got := ptr.From(class.ReclaimPolicy, ""); got != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("reclaimPolicy = %q, want Retain", got)
	}
	if got := ptr.From(class.VolumeBindingMode, ""); got != storagev1.VolumeBindingImmediate {
		t.Errorf("volumeBindingMode = %q, want Immediate", got)
	}
	if ptr.From(class.AllowVolumeExpansion, true) {
		t.Error("allowVolumeExpansion is not false")
	}
	if diff := cmp.Diff([]string{"noatime", "nodiscard"}, class.MountOptions); diff != "" {
		t.Errorf("mountOptions (-want +got):\n%s", diff)
	}
	if got := class.Annotations[annotationIsDefaultClass]; got != "true" {
		t.Errorf("%s = %q, want \"true\"", annotationIsDefaultClass, got)
	}
}

// The default pool's class keeps its name and takes the settings of
// spec.storageClass when the pool states any.
func TestTheDefaultPoolsClassTakesItsSettings(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	name := DefaultPoolName(testCluster)
	defaultPool := newPool(name, func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Spec.StorageClass = &simplyblockv1alpha2.PoolStorageClass{
			ReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
		}
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), defaultPool)

	reconcileSettled(t, r, name)

	class := readDefaultClass(t, r)
	if got := ptr.From(class.ReclaimPolicy, ""); got != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("reclaimPolicy = %q, want Retain", got)
	}
}

// A requested class is written once, and a deleted one is not written again:
// deleting it is how it is given up.
func TestARequestedClassIsNotRecreatedOnceDeleted(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	pool := newPool("tenant-a", func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Spec.StorageClass = &simplyblockv1alpha2.PoolStorageClass{}
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), pool)

	reconcileSettled(t, r, "tenant-a")
	if err := r.Delete(context.Background(), readClass(t, r, tenantAClassName())); err != nil {
		t.Fatalf("delete the class: %v", err)
	}
	reconcileSettled(t, r, "tenant-a")

	var class storagev1.StorageClass
	if err := r.Get(context.Background(), client.ObjectKey{Name: tenantAClassName()}, &class); err == nil {
		t.Error("the deleted class was written again")
	}
}

// A DHCHAP pool's requested class selects on the key the reconcile labels the
// allowed nodes with.
func TestARequestedClassCarriesTheDHCHAPSelector(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	pool := newPool("tenant-a", func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Spec.AllowedNodes = []string{"worker-1"}
		p.Spec.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{EnableDHCHAP: ptr.To(true)}
		p.Spec.StorageClass = &simplyblockv1alpha2.PoolStorageClass{}
	})
	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", UID: "worker-1-uid"}}
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), pool, worker)

	reconcileSettled(t, r, "tenant-a")

	selector := readClass(t, r, tenantAClassName()).Parameters[paramDHCHAPNodeSelector]
	if want := kube.PoolNodeLabelKey(testPoolUUID); selector != want {
		t.Fatalf("%s = %q, want %q", paramDHCHAPNodeSelector, selector, want)
	}
	var node corev1.Node
	if err := r.Get(context.Background(), client.ObjectKey{Name: "worker-1"}, &node); err != nil {
		t.Fatalf("read the node back: %v", err)
	}
	if _, ok := node.Labels[selector]; !ok {
		t.Errorf("the class selects on %q and the node carries %v", selector, node.Labels)
	}
}

// A supercluster pool's selector key is the pool's UID, which the operator only
// uses once a member holds the pool. Its class is written after that, and not
// on the first pass without the selector, since a class can never gain one.
func TestASuperclusterPoolsClassWaitsForTheDHCHAPSelector(t *testing.T) {
	cp, rec := newMemberControlPlane(t), &recorder{}
	name := DefaultPoolName(theSupercluster)
	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", UID: "uid-worker-1"}}
	r := superclusterReconciler(t, cp, rec, aSupercluster(), worker,
		aMember(memberA, memberAUUID, simplyblockv1alpha2.StorageClusterPhaseOnline),
		aSuperclusterPool(name, func(p *simplyblockv1alpha2.StoragePool) {
			p.Spec.AllowedNodes = []string{"worker-1"}
			p.Spec.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{EnableDHCHAP: ptr.To(true)}
		}))

	p, _ := reconcileSettled(t, r, name)

	class := readClass(t, r, DefaultStorageClassName(testNamespace, theSupercluster))
	if got, want := class.Parameters[paramDHCHAPNodeSelector], kube.PoolNodeLabelKey(string(p.UID)); got != want {
		t.Errorf("%s = %q, want %q", paramDHCHAPNodeSelector, got, want)
	}
}
