// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The one StoragePool a StorageCluster is created with.
//
// A cluster with no pool can hold no volumes, so the first pool is not a
// decision worth making a prerequisite: the cluster's own creation path creates
// it, owns it by the same controller reference every pool has, and names it for
// the cluster it belongs to. What the default is for is the case where somebody
// wants storage from a cluster they just created and has not yet decided how to
// divide it.
//
// It is an ordinary pool in every other respect, deletion included. Its limits
// are empty, so it inherits whatever the control plane's own defaults are; it
// can be edited; and it deletes like any other pool, held only by the two things
// that hold any of them.
//
// **Nothing recreates it.** A cluster that has outgrown one pool per tenant is
// not obliged to keep one, so the annotation below records that the pool was
// written and the reconcile does not write it again. That is the same rule the
// pool controller applies to the default StorageClass, and for the same reason:
// recreating an object somebody deliberately deleted is the operator arguing
// with an administrator about something neither of them needs.
//
// design-storagepool.md §4.4 is the specification.

package cluster

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/pool"
)

// annotationDefaultPool records the name of the pool this cluster was created
// with. It is an annotation rather than a status field because it is a fact
// about work the operator did once, not an observation it keeps making, and it
// has to survive a status that is rebuilt from the control plane on every pass.
const annotationDefaultPool = "storage.simplyblock.io/default-pool"

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagepools,verbs=get;list;watch;create

// ensureDefaultPool writes the cluster's first pool, once.
//
// A failure here is reported and not returned. The default pool is a
// convenience, and a cluster whose pool could not be written is still a working
// cluster somebody can author a pool in; failing the cluster's reconcile over it
// would hold up everything else the cluster does.
func (r *StorageClusterReconciler) ensureDefaultPool(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster,
) {
	ensureDefaultPool(ctx, r.Client, r.Scheme, cluster)
}

// ensureDefaultPool writes the first pool of a cluster or a supercluster, once.
func ensureDefaultPool(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, cluster *simplyblockv1alpha2.StorageCluster,
) {
	log := logf.FromContext(ctx)

	if cluster.Annotations[annotationDefaultPool] != "" {
		return
	}

	name := pool.DefaultPoolName(cluster.Name)
	p := &simplyblockv1alpha2.StoragePool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace},
		Spec: simplyblockv1alpha2.StoragePoolSpec{
			ClusterRef: cluster.Name,
			// No limits: the control plane's own are what an administrator who
			// has not yet decided how to divide the cluster should get, and
			// guessing a ceiling here would be guessing one the immutability of
			// spec.volumeDefaults puts out of reach afterward.
			//
			// An empty volume defaults block is not the same as none, and the
			// difference is the filesystem. The API server only applies the
			// defaults declared inside an object that is present, so a nil block
			// leaves spec.volumeDefaults.filesystem unset, the generated class
			// carries no csi.storage.k8s.io/fstype, and the node plugin falls
			// back to ext4 — which is neither what the CRD declares nor what
			// every release before this one formatted with. Writing the block
			// empty asks for exactly the declared defaults: XFS, and no ceiling
			// of any kind, since filesystem is the only field that has one.
			VolumeDefaults: &simplyblockv1alpha2.VolumeDefaults{},
		},
	}
	if err := controllerutil.SetControllerReference(cluster, p, scheme); err != nil {
		log.Error(err, "leaving the default pool unwritten", "pool", name)
		return
	}

	err := c.Create(ctx, p)
	switch {
	case apierrors.IsAlreadyExists(err):
		// A pool of that name is already there, and it need not be this
		// cluster's: somebody may have authored one before the cluster existed,
		// naming a different cluster entirely. Annotating the cluster as having
		// written it would credit this cluster with a pool that carves up
		// another, and nothing would ever notice, because this runs once.
		existing := &simplyblockv1alpha2.StoragePool{}
		key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
		if getErr := c.Get(ctx, key, existing); getErr != nil {
			log.Error(getErr, "reading the pool that already has the default name", "pool", name)
			return
		}
		if existing.Spec.ClusterRef != cluster.Name || !metav1.IsControlledBy(existing, cluster) {
			log.Info("the default pool's name is taken by a pool this cluster does not own",
				"pool", name, "clusterRef", existing.Spec.ClusterRef)
			return
		}
	case err != nil:
		log.Error(err, "writing the cluster's default pool", "pool", name)
		return
	}

	if err := markDefaultPoolWritten(ctx, c, cluster, name); err != nil {
		// The pool exists and the note of it does not, so the next pass tries
		// the create again and finds it already there. That is the harmless
		// half of the two orderings; writing the note first would be the other
		// one, where a failed create is never retried.
		log.Error(err, "recording the cluster's default pool", "pool", name)
		return
	}
	log.Info("wrote the cluster's default pool", "pool", name)
}

func markDefaultPoolWritten(
	ctx context.Context, c client.Client, cluster *simplyblockv1alpha2.StorageCluster, name string,
) error {
	base := cluster.DeepCopy()
	if cluster.Annotations == nil {
		cluster.Annotations = map[string]string{}
	}
	cluster.Annotations[annotationDefaultPool] = name
	if err := c.Patch(ctx, cluster, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("annotate cluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	return nil
}
