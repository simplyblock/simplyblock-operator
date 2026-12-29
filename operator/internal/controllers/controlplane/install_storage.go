// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the ApplyingStorage and AwaitingStorage install steps perform
// (design-controlplane-storage.md §6.9): recording the class of the control
// plane's volumes, applying the local storage driver when that class is its,
// and holding until the plugin can serve the first FoundationDB claims.

package controlplane

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// localStorageTopologyKey is the driver's topology segment, one per node,
// which every PV of the driver carries in its node affinity.
const localStorageTopologyKey = "topology.controlplane-storage.csi.simplyblock.io/node"

// recordChosenClass writes the class chooseStorageClass decided to status.
// The EBS path records its gp3 class with the prerequisites, before the
// machine runs, so it has nothing to record here.
func (r *ControlPlaneReconciler) recordChosenClass(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	choice, err := r.chooseStorageClass(ctx, cp)
	if err != nil || choice.name == "" {
		return err
	}
	base := cp.DeepCopy()
	cp.Status.StorageClassName = choice.name
	if err := r.Status().Patch(ctx, cp, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("recording the StorageClass %s of the control plane's volumes: %w", choice.name, err)
	}
	log.FromContext(ctx).Info("chose the StorageClass of the control plane's volumes", "storageClass", choice.name)
	return nil
}

// applyLocalStorage applies every object of the driver. None carries an owner
// reference to the ControlPlane: deleting the ControlPlane would otherwise
// collect the plugin while its volumes are still mounted, so every object is
// marked with the managed-by label instead.
func (r *ControlPlaneReconciler) applyLocalStorage(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	nodes, err := r.localStorageVolumeNodes(ctx)
	if err != nil {
		return err
	}
	objects, err := localStorageObjects(cp, r.OpenShift, nodes)
	if err != nil {
		return err
	}
	// The key exists before the plugin that encrypts with it is applied.
	if err := ensureLocalStorageKEK(ctx, r.Client, cp); err != nil {
		return err
	}
	if err := applyAllUnowned(ctx, r.Client, r.Scheme, objects); err != nil {
		return err
	}
	return unmarkLocalStorageClassDefault(ctx, r.Client)
}

// localStorageVolumeNodes is every node holding a PV of the driver, read from
// the PV's node affinity.
func (r *ControlPlaneReconciler) localStorageVolumeNodes(ctx context.Context) ([]string, error) {
	var pvs corev1.PersistentVolumeList
	if err := r.List(ctx, &pvs); err != nil {
		return nil, fmt.Errorf("listing PersistentVolumes to place the storage plugin: %w", err)
	}
	var nodes []string
	for _, pv := range pvs.Items {
		if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != LocalStorageDriverName {
			continue
		}
		if node := volumeNode(&pv); node != "" {
			nodes = append(nodes, node)
		}
	}
	return nodes, nil
}

// volumeNode is the node a PV of the driver lives on, or empty when its
// affinity names none.
func volumeNode(pv *corev1.PersistentVolume) string {
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		return ""
	}
	for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
		for _, req := range term.MatchExpressions {
			if req.Key == localStorageTopologyKey && len(req.Values) == 1 {
				return req.Values[0]
			}
		}
	}
	return ""
}

// awaitLocalStorage holds until the plugin can serve the first FoundationDB
// claims: ready on as many nodes as the log class spreads over, or on every
// eligible node where there are fewer, and that many nodes publishing room
// for one FoundationDB volume.
func (r *ControlPlaneReconciler) awaitLocalStorage(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (done bool, held string, err error) {
	var ds appsv1.DaemonSet
	err = r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: localStorageName}, &ds)
	if apierrors.IsNotFound(err) {
		return false, "the control plane's storage plugin has not been created yet", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("reading the control plane's storage plugin: %w", err)
	}
	desired := ds.Status.DesiredNumberScheduled
	if desired < 1 {
		return false, "no node is in the placement of the control plane's storage plugin: " +
			"it runs where the control plane and its FoundationDB processes may run, " +
			"as their node selectors and tolerations allow", nil
	}
	needed := min(int64(desired), coordinatorCount(foundationDBSpecOf(cp))+1)
	if ready := int64(ds.Status.NumberReady); ready < needed {
		return false, fmt.Sprintf("the control plane's storage plugin is ready on %d of %d nodes", ready, needed), nil
	}
	room, err := r.nodesWithRoom(ctx, cp.Namespace)
	if err != nil {
		return false, "", err
	}
	if room < needed {
		return false, fmt.Sprintf("%d of %d nodes have room for a FoundationDB volume of %s",
			room, needed, fdbCoordinatorDisk), nil
	}
	return true, "", nil
}

// nodesWithRoom counts the nodes whose published capacity for the class holds
// one FoundationDB volume.
func (r *ControlPlaneReconciler) nodesWithRoom(ctx context.Context, namespace string) (int64, error) {
	var capacities storagev1.CSIStorageCapacityList
	if err := r.List(ctx, &capacities, client.InNamespace(namespace)); err != nil {
		return 0, fmt.Errorf("listing the storage plugin's published capacity: %w", err)
	}
	volume := resource.MustParse(fdbCoordinatorDisk)
	nodes := map[string]bool{}
	for _, c := range capacities.Items {
		if c.StorageClassName != LocalStorageClassName || c.Capacity == nil || c.NodeTopology == nil {
			continue
		}
		node := c.NodeTopology.MatchLabels[localStorageTopologyKey]
		if node != "" && c.Capacity.Cmp(volume) >= 0 {
			nodes[node] = true
		}
	}
	return int64(len(nodes)), nil
}

// applyStorageOrReport applies the local storage driver, and on failure warns
// and reports the API server's message in the control plane's status.
func (r *ControlPlaneReconciler) applyStorageOrReport(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	err := r.applyLocalStorage(ctx, cp)
	if err == nil {
		return nil
	}
	r.emit(cp, corev1.EventTypeWarning, ControlPlaneStorageUnavailable, err.Error())
	return errors.Join(err, r.report(ctx, cp, simplyblockv1alpha2.ControlPlanePhaseInstalling, err.Error()))
}
