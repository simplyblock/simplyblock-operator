// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Keeps the topology keys each CSI node plugin registered in step with the
// labels its worker carries now.
//
// kubelet asks a node plugin for its topology once, when the plugin registers,
// and records the keys in the worker's CSINode. external-provisioner builds a
// CreateVolume's accessibility requirements from the selected Node's labels for
// those keys and no others, and fails the call when the Node lacks one of them.
// Two families of keys change while the plugin runs, because the operator
// writes them after the plugin has started: the per-slot storage-node-uuid
// label, which pod-affinity placement reads, and the per-pool allowed-node
// label. A plugin that registered before a key was added never passes it on,
// so placement never sees the slot, and one that registered before a key was
// removed fails every claim on its worker (#1090).
//
// Nothing short of a restart makes a running plugin register again: kubelet
// calls NodeGetInfo when the registrar's socket appears, and the registrar
// creates it once, at start. So when a worker's labels and its CSINode disagree
// on those keys, the node plugin pod on that worker is deleted, and the
// DaemonSet's replacement registers what the worker carries at that point.
//
// It lives with the driver because the driver owns the node DaemonSet and is
// what knows which pods are its plugins. It compares, rather than reacting to
// the label writes, so a restart the operator missed (a crash between the label
// write and the delete, or a cluster upgraded from a release without this) is
// still made on the next pass.

package driver

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/simplyblock/atlas/kube"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// topologyRefreshedForAnnotation records on a worker the key set its node
// plugins were last restarted for, as a sorted, comma-separated list. An empty
// value is the empty set.
//
// It is what stops a restart loop. A plugin that still does not list the
// worker's keys after its restart, such as an older driver image that does not
// publish one of them, is not restarted again until the worker's keys change.
const topologyRefreshedForAnnotation = "storage.simplyblock.io/csi-topology-refreshed-for"

// NodePluginTopologyStaleReason is the event a worker is given when its node
// plugin is restarted to register the worker's current topology keys.
const NodePluginTopologyStaleReason = "NodePluginTopologyStale"

// NodeTopologyReconciler restarts a node plugin whose registered topology keys
// no longer match its worker's labels. Requests are keyed by worker name, which
// is also the name of the worker's CSINode.
type NodeTopologyReconciler struct {
	client.Client
	Recorder events.EventRecorder
}

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=csinodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=simplyblockdrivers,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// SetupWithManager registers the controller. A worker is reconciled when it is
// first seen, which covers every worker at operator start, when its runtime
// topology keys change, and whenever its CSINode changes, which is how a
// replacement plugin's registration is seen.
func (r *NodeTopologyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Node{}, builder.WithPredicates(runtimeTopologyKeysChanged())).
		Watches(&storagev1.CSINode{}, &handler.EnqueueRequestForObject{}).
		Named("csi-node-topology").
		Complete(r)
}

// runtimeTopologyKeysChanged passes a Node's creation and any update that
// changes its runtime topology keys. The annotation this controller writes, and
// every other change to the Node, is filtered out.
func runtimeTopologyKeysChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			return !slices.Equal(runtimeTopologyKeys(e.ObjectOld.GetLabels()),
				runtimeTopologyKeys(e.ObjectNew.GetLabels()))
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// Reconcile compares one worker's runtime topology keys with the ones each
// simplyblock driver's plugin registered on it, and restarts every plugin that
// disagrees.
func (r *NodeTopologyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var node corev1.Node
	if err := r.Get(ctx, client.ObjectKey{Name: req.Name}, &node); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	wanted := runtimeTopologyKeys(node.Labels)
	encoded := strings.Join(wanted, ",")
	if recorded, ok := node.Annotations[topologyRefreshedForAnnotation]; ok && recorded == encoded {
		return ctrl.Result{}, nil
	}

	var csiNode storagev1.CSINode
	if err := r.Get(ctx, client.ObjectKey{Name: node.Name}, &csiNode); err != nil {
		// No CSINode is no plugin registered yet, and one that registers later
		// reads the labels as they are then.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	var drivers simplyblockv1alpha2.SimplyblockDriverList
	if err := r.List(ctx, &drivers); err != nil {
		return ctrl.Result{}, fmt.Errorf("list the simplyblock drivers: %w", err)
	}

	restarted := false
	for i := range drivers.Items {
		d := &drivers.Items[i]
		if !d.DeletionTimestamp.IsZero() {
			continue
		}
		registered, ok := registeredRuntimeTopologyKeys(&csiNode, driverName(d))
		if !ok || slices.Equal(registered, wanted) {
			continue
		}
		deleted, err := r.restartNodePlugin(ctx, d, node.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if deleted == "" {
			continue
		}
		restarted = true
		logf.FromContext(ctx).Info("restarted a node plugin whose registered topology is stale",
			"worker", node.Name, "pod", deleted, "registered", registered, "wanted", wanted)
		r.Recorder.Eventf(&node, nil, corev1.EventTypeNormal,
			NodePluginTopologyStaleReason, NodePluginTopologyStaleReason,
			"Node plugin %s registered topology keys %v, but the worker carries %v; restarted it to register again",
			deleted, registered, wanted)
	}
	if !restarted {
		return ctrl.Result{}, nil
	}

	// Recorded after the restart and not before: a crash between the two then
	// costs one more restart, where the other order could cost the restart.
	patch := client.MergeFrom(node.DeepCopy())
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[topologyRefreshedForAnnotation] = encoded
	if err := r.Patch(ctx, &node, patch); err != nil {
		return ctrl.Result{}, fmt.Errorf("record the topology restart on worker %s: %w", node.Name, err)
	}
	return ctrl.Result{}, nil
}

// restartNodePlugin deletes the driver's node plugin pod on one worker and
// answers its name, or the empty string when there is no running pod to delete.
func (r *NodeTopologyReconciler) restartNodePlugin(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver, worker string,
) (string, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(d.Namespace),
		client.MatchingLabels{"app": names(d).nodeDaemonSet}); err != nil {
		return "", fmt.Errorf("list the node plugin pods of %s: %w", d.Name, err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName != worker || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID})
		if client.IgnoreNotFound(err) != nil {
			return "", fmt.Errorf("delete node plugin pod %s on %s: %w", pod.Name, worker, err)
		}
		return pod.Name, nil
	}
	return "", nil
}

// runtimeTopologyKeys are the topology keys the node plugin publishes from a
// worker's labels that the operator adds and removes while the plugin runs,
// sorted. They are the keys csi-driver's buildAccessibleTopology takes from the
// storage-node slot labels and the allowed pool labels.
func runtimeTopologyKeys(labels map[string]string) []string {
	keys := []string{}
	for key, value := range labels {
		if strings.HasPrefix(key, kube.LabelStorageNodeUUIDPrefix) ||
			(strings.HasPrefix(key, kube.LabelPoolPrefix) && value == kube.LabelPoolAllowed) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

// registeredRuntimeTopologyKeys are the runtime topology keys a driver's plugin
// registered in a CSINode, sorted, and false when the plugin has not registered
// on that worker.
func registeredRuntimeTopologyKeys(csiNode *storagev1.CSINode, driver string) ([]string, bool) {
	for _, entry := range csiNode.Spec.Drivers {
		if entry.Name != driver {
			continue
		}
		keys := []string{}
		for _, key := range entry.TopologyKeys {
			if strings.HasPrefix(key, kube.LabelStorageNodeUUIDPrefix) ||
				strings.HasPrefix(key, kube.LabelPoolPrefix) {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		return keys, true
	}
	return nil, false
}
