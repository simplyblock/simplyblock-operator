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
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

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

// LabelLocalStorageHolder marks a node that holds a volume of the control
// plane's storage driver. The plugin's DaemonSet selects it beside the two
// placements, so the plugin stays where a volume still has to be unmounted
// and deleted, whatever the placement labels of that node become.
const LabelLocalStorageHolder = "controlplane-storage.simplyblock.io/holder"

// applyLocalStorage applies every object of the driver. None carries an owner
// reference to the ControlPlane: deleting the ControlPlane would otherwise
// collect the plugin while its volumes are still mounted, so every object is
// marked with the managed-by label instead.
//
// The holders are labeled before the DaemonSet is written. An operator that
// named each holder in the pod template wrote a DaemonSet with those terms,
// and the one written here has none: a holder outside both placements keeps
// the plugin only if its label is there first. The label comes off after the
// write, and never fails the pass.
func (r *ControlPlaneReconciler) applyLocalStorage(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	holders, err := r.localStorageVolumeNodes(ctx)
	if err != nil {
		return err
	}
	unlabeled := r.labelVolumeHolders(ctx, cp, holders)
	objects, err := localStorageObjects(cp, r.OpenShift)
	if err != nil {
		return err
	}
	if unlabeled != nil {
		// Everything of the driver but the DaemonSet is written: the label
		// decides nothing else.
		objects = slices.DeleteFunc(objects, func(obj client.Object) bool {
			_, plugin := obj.(*appsv1.DaemonSet)
			return plugin
		})
	}
	// The key exists before the plugin that encrypts with it is applied.
	if err := ensureLocalStorageKEK(ctx, r.Client, cp); err != nil {
		return err
	}
	if err := applyAllUnowned(ctx, r.Client, r.Scheme, objects); err != nil {
		return err
	}
	if err := unmarkLocalStorageClassDefault(ctx, r.Client); err != nil {
		return err
	}
	if unlabeled != nil {
		return fmt.Errorf("%w, so the storage plugin's DaemonSet was left as it is: %w", errHolderNotLabeled, unlabeled)
	}
	r.unlabelFormerHolders(ctx, holders)
	return nil
}

// errHolderNotLabeled marks the one failure of applyLocalStorage that holds
// back nothing but the plugin's DaemonSet. Its callers go on with the rest of
// their pass and return it at the end, so the pass is retried: the database
// and the API do not depend on the label, and a node the API server will not
// patch for hours must not freeze them.
var errHolderNotLabeled = errors.New("a node holding a volume of the control plane could not be labeled as a holder")

// localStorageVolumeNodes is every node holding a PV of the driver, read from
// the PV's node affinity.
func (r *ControlPlaneReconciler) localStorageVolumeNodes(ctx context.Context) ([]string, error) {
	var pvs corev1.PersistentVolumeList
	if err := r.List(ctx, &pvs); err != nil {
		return nil, fmt.Errorf("listing PersistentVolumes to place the storage plugin: %w", err)
	}
	var nodes []string
	for i := range pvs.Items {
		if node := localStorageVolumeNode(&pvs.Items[i]); node != "" {
			nodes = append(nodes, node)
		}
	}
	return nodes, nil
}

// localStorageVolumeNode is the node a PV lives on when the PV is the
// driver's, and empty for every other PV.
func localStorageVolumeNode(pv *corev1.PersistentVolume) string {
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != LocalStorageDriverName {
		return ""
	}
	return volumeNode(pv)
}

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch

// labelVolumeHolders puts the holder label on every node that holds a volume
// and does not carry it. A holder whose Node is gone is passed over: no plugin
// can run there, and its volumes are the gone-node cleanup's
// (localstorage_status.go).
//
// A holder that cannot be read or labeled ends the pass only where the label
// is all that keeps the plugin on it: an affinity is rendered and neither
// placement selects the node, or the node cannot be read to tell. Everywhere
// else the DaemonSet written next places the plugin on the node without the
// label, so the failure is logged and the next pass labels the node. One node
// the API server will not patch then does not hold the database, the API, and
// the status of the control plane back.
func (r *ControlPlaneReconciler) labelVolumeHolders(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, holders []string,
) error {
	placements := localStoragePlacements(cp)
	logger := log.FromContext(ctx)
	for _, name := range slices.Compact(slices.Sorted(slices.Values(holders))) {
		var node corev1.Node
		if err := r.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			if placements != nil {
				return fmt.Errorf("reading node %s, which holds a volume of the control plane: %w", name, err)
			}
			logger.Info("a node that holds a volume of the control plane could not be read to label it as a holder",
				"node", name, "error", err.Error())
			continue
		}
		if _, labeled := node.Labels[LabelLocalStorageHolder]; labeled {
			continue
		}
		base := node.DeepCopy()
		if node.Labels == nil {
			node.Labels = map[string]string{}
		}
		node.Labels[LabelLocalStorageHolder] = ""
		err := r.Patch(ctx, &node, client.MergeFrom(base))
		switch {
		case err == nil:
			logger.Info("labeled a node that holds a volume of the control plane, so the storage plugin stays on it",
				"node", name)
		case apierrors.IsNotFound(err):
		case placements != nil && !placementSelects(placements, base):
			return fmt.Errorf("labeling node %s as a holder of the control plane's volumes: %w", name, err)
		default:
			logger.Info("a node that holds a volume of the control plane could not be labeled as a holder",
				"node", name, "error", err.Error())
		}
	}
	return nil
}

// localStoragePlacements is the two placements as the terms localStorageAffinity
// renders for them, and nil when no affinity is rendered.
func localStoragePlacements(cp *simplyblockv1alpha2.ControlPlane) *corev1.NodeSelector {
	controlPlane, fdb := cp.Spec.Source.Local.NodeSelector, foundationDBNodeSelector(cp)
	if len(controlPlane) == 0 || len(fdb) == 0 {
		return nil
	}
	return &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
		selectorTerm(controlPlane), selectorTerm(fdb),
	}}
}

// placementSelects reports whether a placement selects the node, decided with
// the scheduler's own matcher as the DaemonSet controller decides it. A node
// that cannot be matched is not selected.
func placementSelects(placements *corev1.NodeSelector, node *corev1.Node) bool {
	selected, err := corev1helpers.MatchNodeSelectorTerms(node, placements)
	return err == nil && selected
}

// unlabelFormerHolders takes the holder label off every node that holds no
// volume anymore and where no pod still uses one. A label that stays too long
// keeps a plugin on a node that needs none, which costs nothing, so nothing
// here fails the pass: what cannot be read or written is logged and tried
// again by the next pass.
func (r *ControlPlaneReconciler) unlabelFormerHolders(ctx context.Context, holders []string) {
	logger := log.FromContext(ctx)
	var labeled corev1.NodeList
	if err := r.List(ctx, &labeled, client.HasLabels{LabelLocalStorageHolder}); err != nil {
		logger.Info("the nodes labeled as holders of the control plane's volumes could not be listed", "error", err.Error())
		return
	}
	former := slices.DeleteFunc(labeled.Items, func(node corev1.Node) bool { return slices.Contains(holders, node.Name) })
	if len(former) == 0 {
		return
	}
	// Read once for the pass, and only when a label may come off.
	inUse, err := r.nodesWhosePodsUseLocalStorage(ctx)
	if err != nil {
		logger.Info("keeping the holder labels of nodes whose pods could not be read", "error", err.Error())
		return
	}
	for i := range former {
		node := &former[i]
		if inUse[node.Name] {
			continue
		}
		base := node.DeepCopy()
		delete(node.Labels, LabelLocalStorageHolder)
		if err := r.Patch(ctx, node, client.MergeFrom(base)); err != nil {
			if !apierrors.IsNotFound(err) {
				logger.Info("the holder label could not be taken off a node that holds no volume of the control plane",
					"node", node.Name, "error", err.Error())
			}
			continue
		}
		logger.Info("took the holder label off a node that holds no volume of the control plane anymore",
			"node", node.Name)
	}
}

// nodesWhosePodsUseLocalStorage is the nodes where a running pod can still
// have a volume of the driver mounted after its PV is gone.
//
// A PV can be deleted while its volume is still mounted: the driver deletes a
// directory volume that is still bind-mounted, and a claim deleted with its
// protection removed takes the PV with it. The pod's object stays until the
// kubelet has unmounted its volumes, and the plugin has to be on the node for
// that.
//
// A pod counts when it has not ended and names a claim of the driver's class.
// A claim that is gone cannot say whose it was, so it counts only in the
// namespace of a control plane on the driver, the one namespace the driver
// serves (design-controlplane-storage.md §5.5). A pod that has ended holds
// nothing: the kubelet unmounts its volumes at once, and its object can stay
// for weeks. A pod deleted without a grace period leaves no object to read.
func (r *ControlPlaneReconciler) nodesWhosePodsUseLocalStorage(ctx context.Context) (map[string]bool, error) {
	served := map[string]bool{}
	for _, request := range r.localStorageRequests(ctx) {
		served[request.Namespace] = true
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods); err != nil {
		return nil, fmt.Errorf("listing pods: %w", err)
	}
	nodes := map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		ended := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
		if pod.Spec.NodeName == "" || ended || nodes[pod.Spec.NodeName] {
			continue
		}
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim == nil {
				continue
			}
			var claim corev1.PersistentVolumeClaim
			key := client.ObjectKey{Namespace: pod.Namespace, Name: volume.PersistentVolumeClaim.ClaimName}
			err := r.Get(ctx, key, &claim)
			switch {
			case apierrors.IsNotFound(err):
				nodes[pod.Spec.NodeName] = nodes[pod.Spec.NodeName] || served[pod.Namespace]
			case err != nil:
				return nil, fmt.Errorf("reading claim %s of pod %s: %w", key, pod.Name, err)
			case ptr.Deref(claim.Spec.StorageClassName, "") == LocalStorageClassName:
				nodes[pod.Spec.NodeName] = true
			}
		}
	}
	return nodes, nil
}

// localStorageRequests is one request for each control plane whose volumes are
// the local storage driver's.
func (r *ControlPlaneReconciler) localStorageRequests(ctx context.Context) []reconcile.Request {
	var planes simplyblockv1alpha2.ControlPlaneList
	if err := r.List(ctx, &planes); err != nil {
		log.FromContext(ctx).V(1).Info("the control planes could not be listed, so none is woken for the storage driver",
			"error", err.Error())
		return nil
	}
	var requests []reconcile.Request
	for i := range planes.Items {
		if usesLocalStorage(&planes.Items[i]) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&planes.Items[i])})
		}
	}
	return requests
}

// holderNodeRequests maps a Node whose holder label changed to the control
// planes on the driver. Their pass decides from the volumes whether the label
// belongs there, so nothing is read here but the control planes.
func (r *ControlPlaneReconciler) holderNodeRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	if _, ok := obj.(*corev1.Node); !ok {
		return nil
	}
	return r.localStorageRequests(ctx)
}

// holderLabelChanged passes a Node whose holder label was put on or taken off,
// and a Node that appears carrying it. Every other update of a Node passes
// nothing: a label the pass could not set right is retried by that pass's own
// backoff and by the steady-state interval, not at the rate the kubelet
// updates the Node.
func holderLabelChanged() predicate.Predicate {
	labeled := func(obj client.Object) bool {
		_, ok := obj.GetLabels()[LabelLocalStorageHolder]
		return ok
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return labeled(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return labeled(e.ObjectOld) != labeled(e.ObjectNew) },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// volumeRequests maps a PV of the driver to the control planes on the driver,
// so the node of a first volume is labeled by the pass its creation wakes and
// not by the next steady-state one.
func (r *ControlPlaneReconciler) volumeRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	pv, ok := obj.(*corev1.PersistentVolume)
	if !ok || localStorageVolumeNode(pv) == "" {
		return nil
	}
	return r.localStorageRequests(ctx)
}

// volumeComesOrGoes passes the creation and the deletion of a PV and none of
// its updates: a holder is a node with a PV, whatever the PV's phase.
func volumeComesOrGoes() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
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
// and reports the API server's message in the control plane's status. A holder
// that could not be labeled warns and holds the install back no further: only
// the plugin's DaemonSet was left as it is, and every later pass applies the
// driver again.
func (r *ControlPlaneReconciler) applyStorageOrReport(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	err := r.applyLocalStorage(ctx, cp)
	if err == nil {
		return nil
	}
	r.emit(cp, corev1.EventTypeWarning, ControlPlaneStorageUnavailable, err.Error())
	if errors.Is(err, errHolderNotLabeled) {
		log.FromContext(ctx).Info("going on with the install without writing the storage plugin's DaemonSet", "error", err.Error())
		return nil
	}
	return errors.Join(err, r.report(ctx, cp, simplyblockv1alpha2.ControlPlanePhaseInstalling, err.Error()))
}
