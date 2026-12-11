// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image list reconciler's watches (design-image-list.md §9.2). Every event
// enqueues the one object it reconciles, simplyblock-images: the two image
// ConfigMaps, a StorageCluster created or deleted, a spec change of a kind
// whose spec sets images, a StorageNode reporting another image, and one event
// at startup, which is when the comparison of §8.3 runs even where no watched
// object exists yet.

package imagelist

import (
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// SetupWithManager registers the reconciler and its watches.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	key := client.ObjectKey{Namespace: r.Namespace, Name: images.ImagesConfigMap}
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: key}}
	})
	startup := make(chan event.GenericEvent, 1)
	startup <- event.GenericEvent{Object: &corev1.ConfigMap{}}

	b := ctrl.NewControllerManagedBy(mgr).
		Named("imagelist").
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		WatchesRawSource(source.Channel(startup, enqueue)).
		Watches(&corev1.ConfigMap{}, enqueue, builder.WithPredicates(r.imageConfigMaps())).
		Watches(&simplyblockv1alpha2.StorageCluster{}, enqueue, builder.WithPredicates(creationAndDeletion())).
		Watches(&simplyblockv1alpha2.StorageNode{}, enqueue, builder.WithPredicates(reportedImageChanges())).
		Watches(&appsv1.Deployment{}, enqueue, builder.WithPredicates(controlPlaneRollouts()))
	for _, gk := range images.SpecKinds() {
		obj, err := mgr.GetScheme().New(gk.WithVersion(simplyblockv1alpha2.GroupVersion.Version))
		if err != nil {
			return fmt.Errorf("watch %s: %w", gk, err)
		}
		cobj, ok := obj.(client.Object)
		if !ok {
			return fmt.Errorf("watch %s: %T is not an object", gk, obj)
		}
		b = b.Watches(cobj, enqueue, builder.WithPredicates(specChanges()))
	}
	return b.Complete(r)
}

// imageConfigMaps passes the two image ConfigMaps of the operator's namespace.
func (r *Reconciler) imageConfigMaps() predicate.Funcs {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		name := obj.GetName()
		return obj.GetNamespace() == r.Namespace &&
			(name == images.ImagesConfigMap || name == images.OverridesConfigMap)
	})
}

// specChanges passes the creation, the deletion, and a spec change of an
// object, which is what changes the images its spec sets.
func specChanges() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
		},
	}
}

// creationAndDeletion passes a StorageCluster created or deleted, which
// changes the clusters map of resolved.yaml and which keys are in use.
func creationAndDeletion() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// reportedImageChanges passes a StorageNode created, deleted, or reporting
// another SPDK or SPDK proxy image, which clears or sets pending (§8.5).
// controlPlaneRollouts passes every event of the Deployments that run the
// control plane's own image: each step of their rollout can end simplyblock's
// pending.
func controlPlaneRollouts() predicate.Funcs {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return slices.Contains(controlPlaneDeployments, obj.GetName())
	})
}

func reportedImageChanges() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			old, okOld := e.ObjectOld.(*simplyblockv1alpha2.StorageNode)
			updated, okNew := e.ObjectNew.(*simplyblockv1alpha2.StorageNode)
			return !okOld || !okNew || old.Status.SpdkImage != updated.Status.SpdkImage ||
				old.Status.SpdkProxyImage != updated.Status.SpdkProxyImage
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}
