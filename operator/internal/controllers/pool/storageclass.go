// The StorageClass the operator writes for a pool: the one a cluster's default
// pool gets without asking, and the one any other pool asks for through
// spec.storageClass.
//
// It lives apart from the reconciler because it is the one object the pool
// controller creates outside the control plane, and the rules for it are about
// Kubernetes rather than about the pool: a class is cluster-scoped, so its name
// may already be taken by something unrelated, and most of it is immutable, so
// it is written once, complete, or not at all. Which classes count as a pool's
// is assignment.go's; this file only writes one of them.

package pool

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// annoKubernetesDefaultClass is Kubernetes' own marker for the StorageClass a
// claim naming no class is provisioned from.
const annoKubernetesDefaultClass = "storageclass.kubernetes.io/is-default-class"

// PoolStorageClassName is the name of the class the operator writes for pool p.
//
// The default pool keeps the name its class has always had, which is
// DefaultStorageClassName's. Any other pool's class is that name followed by
// the pool's, because a cluster may have many pools and a StorageClass name is
// unique across the whole Kubernetes cluster. The name is only what the
// operator chooses when it creates the class: nothing reads it back, since the
// pool records what was written in status.defaultStorageClassName.
func PoolStorageClassName(p *simplyblockv1alpha2.StoragePool) string {
	base := DefaultStorageClassName(p.Namespace, p.Spec.ClusterRef)
	if p.Name == DefaultPoolName(p.Spec.ClusterRef) {
		return base
	}
	return base + "-" + p.Name
}

// wantsClass reports whether the operator writes a class for pool p: always for
// a cluster's default pool, and for any other pool that states spec.storageClass.
func wantsClass(p *simplyblockv1alpha2.StoragePool) bool {
	return p.Spec.StorageClass != nil || p.Spec.EnableS3 || p.Name == DefaultPoolName(p.Spec.ClusterRef)
}

// dhchapSelectorPending reports whether pool p's class has to carry the DHCHAP
// node selector and its key cannot be stated yet. The key is derived from the
// pool's backend identity: its UUID, or for a supercluster pool its UID once a
// member holds it. StorageClass.parameters is immutable, so a class written
// before then would never gain the selector, and every volume provisioned
// through it would be free to land on any node.
func dhchapSelectorPending(p *simplyblockv1alpha2.StoragePool) bool {
	d := p.Spec.VolumeDefaults
	return d != nil && ptr.BoolFromOrFalse(d.EnableDHCHAP) &&
		len(p.Spec.AllowedNodes) > 0 && poolLabelID(p) == ""
}

// ensurePoolClass writes pool p's class, once, if the pool is meant to have one.
//
// status.defaultStorageClassName records that the class was written, so a class
// absent while the field is set was deleted deliberately and is not written
// again: recreating it would be the operator arguing with an administrator about
// a class the pool does not need in order to work.
func (r *StoragePoolReconciler) ensurePoolClass(
	ctx context.Context, p *simplyblockv1alpha2.StoragePool, clusterUUID string,
) error {
	if !wantsClass(p) || p.Status.DefaultStorageClassName != "" || dhchapSelectorPending(p) {
		return nil
	}

	class := poolClass(p, clusterUUID)
	err := r.Create(ctx, class)
	switch {
	case apierrors.IsAlreadyExists(err):
		// The name is taken. A StorageClass is cluster-scoped, so the occupant
		// may be nothing to do with this pool, and recording it as the pool's
		// class would leave the pool claiming one that provisions somewhere
		// else, and never writing the one it needs, since this runs once. The
		// name is only adopted when the object is recognizably the one this
		// operator would have written.
		existing := &storagev1.StorageClass{}
		if getErr := r.Get(ctx, client.ObjectKey{Name: class.Name}, existing); getErr != nil {
			return fmt.Errorf("read the storage class %q that already exists: %w", class.Name, getErr)
		}
		if !isOurClass(existing, p) {
			r.event(p, corev1.EventTypeWarning, StorageClassNameTaken,
				"storage class %q already exists and is not this pool's, so the pool has none "+
					"written for it; assign a class to it by label, or delete the class occupying the name",
				class.Name)
			return nil
		}
	case err != nil:
		return fmt.Errorf("create the storage class %q: %w", class.Name, err)
	}

	base := p.DeepCopy()
	p.Status.DefaultStorageClassName = class.Name
	if err := r.Status().Patch(ctx, p, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("record the storage class on pool %s/%s: %w", p.Namespace, p.Name, err)
	}
	r.event(p, corev1.EventTypeNormal, StorageClassCreated,
		"wrote storage class %q for pool %q", class.Name, p.Name)
	return nil
}

// poolClass builds the class the operator writes for pool p.
//
// The parameters are ClassParameters', which is to say the pool's volume
// defaults and the DHCHAP node selector, and nothing invented. The rest comes
// from spec.storageClass, and a field it leaves out takes the default the API
// documents: WaitForFirstConsumer, because a volume is placed where its workload
// runs and binding it before the scheduler has chosen would place it somewhere
// else; Delete, which is what Kubernetes itself defaults a class to; and volume
// expansion allowed. The class is marked as Kubernetes' default only when the
// pool asks, because that makes every claim naming no class bind through this
// driver cluster-wide, which is a decision an administrator can see the
// consequences of and this operator cannot.
func poolClass(p *simplyblockv1alpha2.StoragePool, clusterUUID string) *storagev1.StorageClass {
	var settings simplyblockv1alpha2.PoolStorageClass
	if p.Spec.StorageClass != nil {
		settings = *p.Spec.StorageClass
	}
	reclaim := settings.ReclaimPolicy
	if reclaim == "" {
		reclaim = corev1.PersistentVolumeReclaimDelete
	}
	binding := settings.VolumeBindingMode
	switch {
	case binding != "":
	case p.Spec.EnableS3:
		// No pod mounts a bucket's claim, so it would never get a first
		// consumer and never bind.
		binding = storagev1.VolumeBindingImmediate
	default:
		binding = storagev1.VolumeBindingWaitForFirstConsumer
	}

	labels := AssignmentLabels(p)
	labels[LabelManagedBy] = ManagedByStorageCluster
	class := &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: PoolStorageClassName(p), Labels: labels},
		Provisioner:          utils.CSIProvisioner,
		Parameters:           ClassParameters(p, clusterUUID),
		VolumeBindingMode:    ptr.To(binding),
		ReclaimPolicy:        ptr.To(reclaim),
		AllowVolumeExpansion: ptr.To(!settings.DisableVolumeExpansion),
		MountOptions:         slices.Clone(settings.MountOptions),
	}
	if settings.EnableClusterDefault {
		class.Annotations = map[string]string{annoKubernetesDefaultClass: "true"}
	}
	return class
}

// isOurClass reports whether an existing class is the one this operator would
// have written for pool p.
//
// The test is the assignment labels plus the managed marker, and not the
// parameters: a class the operator wrote under an earlier release carries the
// older QoS spelling, and parameters are immutable, so demanding they match
// would refuse the operator's own class forever.
func isOurClass(class *storagev1.StorageClass, p *simplyblockv1alpha2.StoragePool) bool {
	if !IsOperatorManaged(class) || class.Provisioner != utils.CSIProvisioner {
		return false
	}
	for key, want := range AssignmentLabels(p) {
		if class.Labels[key] != want {
			return false
		}
	}
	return true
}
