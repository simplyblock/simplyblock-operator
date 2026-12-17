// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a steady-state pass learns of the control plane's local storage driver
// (design-controlplane-storage.md §4.2, §6.8, and §9): the nodes holding a
// volume without a size limit, the plugin as a component, the PVs whose node
// is gone, and the driver's metrics.

package controlplane

import (
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	// provisionerFinalizer is the external-provisioner's. In distributed
	// provisioning only the provisioner on a PV's node removes it, so a PV
	// whose node is gone keeps it forever.
	provisionerFinalizer = "external-provisioner.volume.kubernetes.io/finalizer"

	// localStorageBackingAttribute is the volume-context key the driver
	// records a volume's backing under.
	localStorageBackingAttribute = "storage.simplyblock.io/backing"
	backingDirectory             = "Directory"
)

// localStorageReport is the driver's part of a steady-state pass.
type localStorageReport struct {
	component simplyblockv1alpha2.ControlPlaneComponentStatus
	status    simplyblockv1alpha2.ControlPlaneLocalStorageStatus
}

// observeLocalStorage reads the driver's volumes and plugin, removes the PVs
// whose node is gone, and reports the rest.
func (r *ControlPlaneReconciler) observeLocalStorage(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (localStorageReport, error) {
	var pvs corev1.PersistentVolumeList
	if err := r.List(ctx, &pvs); err != nil {
		return localStorageReport{}, fmt.Errorf("listing the control plane's volumes: %w", err)
	}
	var volumes []*corev1.PersistentVolume
	for i := range pvs.Items {
		if pv := &pvs.Items[i]; pv.Spec.CSI != nil && pv.Spec.CSI.Driver == LocalStorageDriverName {
			volumes = append(volumes, pv)
		}
	}

	held := map[string]bool{}
	var unbounded []string
	localStorageVolumes.DeletePartialMatch(map[string]string{"namespace": cp.Namespace})
	for _, pv := range volumes {
		node := volumeNode(pv)
		removed, err := r.removeIfOrphaned(ctx, cp, pv, node)
		if err != nil {
			return localStorageReport{}, err
		}
		if removed || node == "" {
			continue
		}
		held[node] = true
		backing := pv.Spec.CSI.VolumeAttributes[localStorageBackingAttribute]
		localStorageVolumes.WithLabelValues(cp.Namespace, node, backing).Inc()
		if backing != backingDirectory {
			continue
		}
		unbounded = append(unbounded, node)
		if _, seen := r.announced.LoadOrStore("unbounded/"+pv.Name, true); !seen {
			r.emit(cp, corev1.EventTypeWarning, ControlPlaneVolumeUnbounded, fmt.Sprintf(
				"volume %s on node %s is a directory whose size nothing limits, because the node "+
					"provides no loop devices", pv.Name, node))
		}
	}
	slices.Sort(unbounded)

	component, err := r.observePlugin(ctx, cp, held)
	if err != nil {
		return localStorageReport{}, err
	}
	if err := r.recordAvailable(ctx, cp); err != nil {
		return localStorageReport{}, err
	}
	return localStorageReport{
		component: component,
		status:    simplyblockv1alpha2.ControlPlaneLocalStorageStatus{UnboundedNodes: slices.Compact(unbounded)},
	}, nil
}

// removeIfOrphaned removes a released or failed PV whose node no longer exists.
// A node that exists may come back with the data whether it is ready or not,
// so its PVs are left alone.
func (r *ControlPlaneReconciler) removeIfOrphaned(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, pv *corev1.PersistentVolume, node string,
) (bool, error) {
	if node == "" || (pv.Status.Phase != corev1.VolumeReleased && pv.Status.Phase != corev1.VolumeFailed) {
		return false, nil
	}
	err := r.Get(ctx, client.ObjectKey{Name: node}, &corev1.Node{})
	if err == nil {
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("reading node %s of volume %s: %w", node, pv.Name, err)
	}
	if slices.Contains(pv.Finalizers, provisionerFinalizer) {
		base := pv.DeepCopy()
		pv.Finalizers = slices.DeleteFunc(pv.Finalizers, func(f string) bool { return f == provisionerFinalizer })
		if err := r.Patch(ctx, pv, client.MergeFrom(base)); err != nil {
			return false, fmt.Errorf("releasing volume %s of the gone node %s: %w", pv.Name, node, err)
		}
	}
	if err := r.Delete(ctx, pv); client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("removing volume %s of the gone node %s: %w", pv.Name, node, err)
	}
	localStorageOrphansRemoved.WithLabelValues(cp.Namespace).Inc()
	r.emit(cp, corev1.EventTypeNormal, ControlPlaneVolumeOrphanRemoved, fmt.Sprintf(
		"removed volume %s: its node %s no longer exists. If the node joins again with its disk, "+
			"the storage plugin there deletes the volume's files", pv.Name, node))
	log.FromContext(ctx).Info("removed a control-plane volume of a gone node", "pv", pv.Name, "node", node)
	return true, nil
}

// observePlugin reports the plugin's DaemonSet as a component, and warns once
// for every node holding volumes without a ready plugin pod, where pods using
// those volumes can neither start nor stop.
func (r *ControlPlaneReconciler) observePlugin(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, held map[string]bool,
) (simplyblockv1alpha2.ControlPlaneComponentStatus, error) {
	status := simplyblockv1alpha2.ControlPlaneComponentStatus{Name: ComponentLocalStorage}
	var ds appsv1.DaemonSet
	err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: localStorageName}, &ds)
	switch {
	case apierrors.IsNotFound(err):
		return status, nil
	case err != nil:
		return status, fmt.Errorf("reading the control plane's storage plugin: %w", err)
	}
	status.Desired, status.Ready = ds.Status.DesiredNumberScheduled, ds.Status.NumberReady
	if len(held) == 0 {
		return status, nil
	}

	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(cp.Namespace),
		client.MatchingLabels(ds.Spec.Selector.MatchLabels)); err != nil {
		return status, fmt.Errorf("listing the storage plugin's pods: %w", err)
	}
	served := map[string]bool{}
	for _, p := range pods.Items {
		if podReady(&p) {
			served[p.Spec.NodeName] = true
		}
	}
	for node := range held {
		key := "unavailable/" + node
		if served[node] {
			r.announced.Delete(key)
			continue
		}
		if _, seen := r.announced.LoadOrStore(key, true); !seen {
			r.emit(cp, corev1.EventTypeWarning, ControlPlaneStorageUnavailable, fmt.Sprintf(
				"node %s holds control-plane volumes and has no ready storage plugin, so pods "+
					"there cannot start or stop", node))
		}
	}
	return status, nil
}

// recordAvailable exports the capacity each node publishes for the class.
func (r *ControlPlaneReconciler) recordAvailable(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	var capacities storagev1.CSIStorageCapacityList
	if err := r.List(ctx, &capacities, client.InNamespace(cp.Namespace)); err != nil {
		return fmt.Errorf("listing the storage plugin's published capacity: %w", err)
	}
	localStorageAvailable.DeletePartialMatch(map[string]string{"namespace": cp.Namespace})
	for _, c := range capacities.Items {
		if c.StorageClassName != LocalStorageClassName || c.Capacity == nil || c.NodeTopology == nil {
			continue
		}
		if node := c.NodeTopology.MatchLabels[localStorageTopologyKey]; node != "" {
			localStorageAvailable.WithLabelValues(cp.Namespace, node).Set(c.Capacity.AsApproximateFloat64())
		}
	}
	return nil
}
