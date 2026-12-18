/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// StorageNodeOpsReconciler drives all imperative StorageNode operations.
// It replaces the existing action-handling in StorageNodeSetReconciler and
// owns VolumeMigration CRs during drain (action=remove).
type StorageNodeOpsReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// apiReader is an uncached reader (mgr.GetAPIReader) used for the migrate
	// DNS gate (endpointSliceHasWorker). A stale informer cache could otherwise
	// miss the target worker's freshly-published storage-node-api endpoint and
	// wedge the migration in Preparing on "waiting for DNS" indefinitely.
	apiReader client.Reader
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodeops,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodeops/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodeops/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storagenodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *StorageNodeOpsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var ops simplyblockv1alpha1.StorageNodeOps
	if err := r.Get(ctx, req.NamespacedName, &ops); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Terminal — nothing left to do.
	if ops.Status.Phase == simplyblockv1alpha1.StorageNodeOpsPhaseSucceeded ||
		ops.Status.Phase == simplyblockv1alpha1.StorageNodeOpsPhaseFailed {
		return ctrl.Result{}, nil
	}

	// Fetch the target StorageNode.
	var sn simplyblockv1alpha1.StorageNode
	if err := r.Get(ctx, types.NamespacedName{
		Name:      ops.Spec.StorageNodeRef,
		Namespace: ops.Namespace,
	}, &sn); err != nil {
		if apierrors.IsNotFound(err) {
			return r.failOps(ctx, &ops, "target StorageNode not found")
		}
		return ctrl.Result{}, err
	}

	// Fetch the parent StorageNodeSet for cluster config.
	var sns simplyblockv1alpha1.StorageNodeSet
	if err := r.Get(ctx, types.NamespacedName{
		Name:      sn.Spec.StorageNodeSetRef,
		Namespace: sn.Namespace,
	}, &sns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Resolve cluster UUID.
	clusterUUID, err := utils.ResolveClusterUUID(ctx, r.Client, sn.Namespace, sns.Spec.ClusterName)
	if err != nil {
		log.Info("cluster UUID not ready, requeuing", "cluster", sns.Spec.ClusterName)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	apiClient := webapi.NewClient()

	// Mutual exclusion: only one ops may run per StorageNode at a time.
	if ops.Status.Phase == "" || ops.Status.Phase == simplyblockv1alpha1.StorageNodeOpsPhasePending {
		return r.acquireLock(ctx, &ops, &sn)
	}

	// Cluster pause check for drain operations.
	if ops.Spec.Action == utils.NodeActionRemove {
		if res, paused := r.clusterPauseCheck(ctx, &ops, apiClient); paused {
			return res, nil
		}
	}

	log.Info("dispatching ops", "action", ops.Spec.Action, "subPhase", ops.Status.SubPhase)
	return r.dispatch(ctx, &ops, &sn, &sns, clusterUUID, apiClient)
}

// acquireLock attempts to set StorageNode.status.activeOpsRef to this ops.
// Requeues if another ops holds the lock.
func (r *StorageNodeOpsReconciler) acquireLock(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if sn.Status.ActiveOpsRef != "" && sn.Status.ActiveOpsRef != ops.Name {
		// The lock is only as good as the op it names. A StorageNodeOps has no
		// finalizer, so one deleted mid-drain vanishes without running
		// releaseLock and leaves activeOpsRef pointing at nothing; every
		// later op on the node was then refused for ever ("another ops is
		// active, requeuing", 2026-09-28, after a stuck batch drain was
		// deleted to retry it). A finished op that failed to release is the
		// same case. Both are stale: take the lock over.
		stale, err := r.opsLockIsStale(ctx, ops.Namespace, sn.Status.ActiveOpsRef)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !stale {
			log.Info("another ops is active, requeuing", "activeOps", sn.Status.ActiveOpsRef)
			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}
		log.Info("activeOpsRef names an op that no longer runs; taking the lock over",
			"staleOps", sn.Status.ActiveOpsRef)
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "StaleOpsLock", "StaleOpsLock",
			"StorageNode %s was still locked by %s, which no longer runs; taking the lock over",
			sn.Name, sn.Status.ActiveOpsRef)
	}

	snPatch := client.MergeFrom(sn.DeepCopy())
	sn.Status.ActiveOpsRef = ops.Name
	if err := r.Status().Patch(ctx, sn, snPatch); err != nil {
		return ctrl.Result{}, fmt.Errorf("setting activeOpsRef: %w", err)
	}

	now := metav1.Now()
	opsPatch := client.MergeFrom(ops.DeepCopy())
	ops.Status.Phase = simplyblockv1alpha1.StorageNodeOpsPhaseRunning
	ops.Status.StartedAt = &now
	if ops.Spec.Action == utils.NodeActionRemove {
		ops.Status.SubPhase = simplyblockv1alpha1.StorageNodeOpsSubPhaseValidating
	}
	if err := r.Status().Patch(ctx, ops, opsPatch); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

// opsLockIsStale reports whether the StorageNodeOps named by a StorageNode's
// activeOpsRef no longer holds it: the op does not exist any more, or it has
// reached a terminal phase. Only a live, unfinished op keeps the lock.
func (r *StorageNodeOpsReconciler) opsLockIsStale(ctx context.Context, namespace, opsName string) (bool, error) {
	var holder simplyblockv1alpha1.StorageNodeOps
	err := r.Get(ctx, types.NamespacedName{Name: opsName, Namespace: namespace}, &holder)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking up lock holder %s: %w", opsName, err)
	}
	switch holder.Status.Phase {
	case simplyblockv1alpha1.StorageNodeOpsPhaseSucceeded, simplyblockv1alpha1.StorageNodeOpsPhaseFailed:
		return true, nil
	}
	return false, nil
}

// dispatch routes the ops to the correct handler.
func (r *StorageNodeOpsReconciler) dispatch(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	sns *simplyblockv1alpha1.StorageNodeSet,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	switch ops.Spec.Action {
	case utils.NodeActionRemove:
		return r.runDrain(ctx, ops, sn, clusterUUID, apiClient)
	case utils.NodeActionMigrate:
		return r.runMigrate(ctx, ops, sn, sns, clusterUUID, apiClient)
	case "shutdown", "restart", "suspend", "resume":
		return r.runSimpleAction(ctx, ops, sn, sns, clusterUUID, apiClient)
	default:
		return r.failOps(ctx, ops, fmt.Sprintf("unknown action %q", ops.Spec.Action))
	}
}

// runSimpleAction handles shutdown / restart / suspend / resume by posting to
// the backend and polling until the node reaches its terminal status.
func (r *StorageNodeOpsReconciler) runSimpleAction(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	_ *simplyblockv1alpha1.StorageNodeSet,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	nodeUUID := sn.Status.UUID
	action := ops.Spec.Action

	// POST the action if not yet triggered.
	if !ops.Status.Triggered {
		endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/%s",
			clusterUUID, nodeUUID, action)
		body := map[string]interface{}{}
		if ops.Spec.Force != nil && *ops.Spec.Force {
			body["force"] = true
		}
		if action == utils.NodeActionRestart && ops.Spec.ReattachVolume != nil {
			body["reattach_volume"] = *ops.Spec.ReattachVolume
		}
		// Destroys the node's journal: sent only on the explicit request, and
		// only for a restart (never for the restart a migration ends with).
		if action == utils.NodeActionRestart && ops.Spec.WipeCorruptJM {
			body["wipe_corrupt_jm"] = true
		}
		_, status, err := apiClient.Do(ctx, http.MethodPost, endpoint, body)
		if err != nil || status >= 300 {
			if err == nil {
				err = fmt.Errorf("status %d", status)
			}
			log.Error(err, "action POST failed", "action", action, "nodeUUID", nodeUUID)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.Triggered = true
		ops.Status.Message = fmt.Sprintf("%s request sent, waiting for node", action)
		if err := r.Status().Patch(ctx, ops, patch); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Poll node status until terminal.
	terminalStatus := map[string]string{
		"suspend":  utils.NodeStatusSuspended,
		"resume":   utils.NodeStatusOnline,
		"restart":  utils.NodeStatusOnline,
		"shutdown": "offline",
	}
	want := terminalStatus[action]

	currentStatus, err := getNodeBackendStatus(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil {
		log.Error(err, "failed to get node status during action poll")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	if currentStatus == want {
		return r.succeedOps(ctx, ops, sn)
	}
	log.Info("waiting for node to reach terminal status",
		"want", want, "current", currentStatus, "action", action)
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

// runMigrate relocates a storage node onto a different worker host. A migration
// is not a drain: the node keeps its UUID and its partitions/logical-volume
// assignments follow it. It is a restart with a target node_address — the same
// primitive the node-drain coordinator uses to bring a node back after a reboot
// (see nodedrain_controller.go), but pointed at a different worker's
// storage-node-api pod instead of the current one.
//
// The target worker must already be part of the StorageNodeSet topology (labeled
// and running a storage-node-api pod), otherwise node_address is unreachable.
func (r *StorageNodeOpsReconciler) runMigrate(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	sns *simplyblockv1alpha1.StorageNodeSet,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	nodeUUID := sn.Status.UUID
	target := ops.Spec.TargetWorkerNode

	// Validate the request.
	if target == "" {
		return r.failOps(ctx, ops, "targetWorkerNode is required for action=migrate")
	}
	if target == sn.Spec.WorkerNode {
		return r.failOps(ctx, ops, fmt.Sprintf("targetWorkerNode %q is the node's current worker", target))
	}

	// runMigrate is a four-phase state machine tracked via ops.Status.SubPhase:
	//
	//	Preparing → Migrating → Restarting → Promoting
	//
	// Preparing readies the target (config, label, pod, DNS); Migrating issues
	// the restart and waits for the node to enter in_restart; Restarting waits
	// for it to return online; Promoting issues /promote and re-points topology.
	// Each phase issues its one-shot control-plane call gated by
	// ops.Status.Triggered, which advanceSubPhase resets to false on every
	// transition, so a requeue within a phase never repeats the POST.
	switch ops.Status.SubPhase {
	case "":
		// Enter the state machine. Persist Preparing first so the phase is
		// observable before any preparation work begins.
		return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhasePreparing)
	case simplyblockv1alpha1.StorageNodeOpsSubPhasePreparing:
		return r.migratePrepare(ctx, ops, sn, sns, target, clusterUUID)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseMigrating:
		return r.migrateRestart(ctx, ops, sn, target, clusterUUID, nodeUUID, apiClient)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseRestarting:
		return r.migrateAwaitOnline(ctx, ops, target, clusterUUID, nodeUUID, apiClient)
	case simplyblockv1alpha1.StorageNodeOpsSubPhasePromoting:
		return r.migratePromote(ctx, ops, sn, sns, target, clusterUUID, nodeUUID, apiClient)
	default:
		return r.failOps(ctx, ops, fmt.Sprintf("migrate: unexpected sub-phase %q", ops.Status.SubPhase))
	}
}

// migratePrepare runs the Preparing sub-phase: it clones the source worker's
// per-node config onto the target, labels the target into the storage plane so
// the DaemonSet schedules a storage-node-api pod there, then blocks until that
// pod is Ready AND the target's per-pod DNS name is published in the
// storage-node-api EndpointSlice. Only then can the control-plane restart
// resolve node_address, so the phase does not advance to Migrating until the
// DNS precondition holds — otherwise the restart fails name resolution and the
// control plane resets the node to OFFLINE.
func (r *StorageNodeOpsReconciler) migratePrepare(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	sns *simplyblockv1alpha1.StorageNodeSet,
	target string,
	clusterUUID string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: target}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return r.failOps(ctx, ops, fmt.Sprintf("target worker node %q not found in the cluster", target))
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	workers := append([]string{sn.Spec.WorkerNode}, sns.Spec.WorkerNodes...)
	check := checkMigrateTarget(ops, sns, &node, workers, time.Now())
	if check.fatal != "" {
		return r.failOps(ctx, ops, check.fatal)
	}
	if check.wait != "" {
		return r.migrateWaiting(ctx, ops, check.wait)
	}

	// Clone the source worker's per-node config onto the target before the
	// storage-node pod is scheduled there, so it boots with the same effective
	// configuration as the node being migrated. Any additional NVMe devices
	// requested via spec.newSsdPcie are merged into the cloned PCI_ALLOWED so the
	// target host binds them on start. Done before labeling so the entry exists
	// by the time the pod's init container sources it.
	if err := r.ensureMigratedWorkerConfig(ctx, sns, sn.Spec.WorkerNode, target, ops.Spec.NewSsdPcie); err != nil {
		log.Error(err, "migrate: failed to clone per-node config to target worker",
			"source", sn.Spec.WorkerNode, "target", target)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Label the target so the storage-node DaemonSet schedules a storage-node-api
	// pod there and the StorageNodeSet reconcile publishes its per-pod DNS name
	// in the EndpointSlice. Reuse the canonical StorageNodeSet labeler so the
	// migration target receives the exact DaemonSet node-selector labels
	// (io.simplyblock.node-type AND io.simplyblock.storagenodeset) — the target is
	// not yet in sns.Spec.WorkerNodes (that swap happens in the Promoting phase),
	// so it is injected via extraWorkers.
	if node.Labels[kube.LabelNodeType] != kube.NodeTypeStoragePlaneValue(sns.Spec.ClusterName) ||
		node.Labels[kube.LabelStorageNodeSet] != sns.Name {
		if err := labelWorkerNodes(ctx, r.Client, r.Recorder, sns, clusterUUID, target); err != nil {
			log.Error(err, "migrate: failed to label target worker", "worker", target)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, "TargetWorkerLabeled", "TargetWorkerLabeled",
			"labeled worker %s for storage plane of cluster %s", target, sns.Spec.ClusterName)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeNormal, "TargetWorkerLabeled",
			fmt.Sprintf("labeled worker %s for storage plane of cluster %s", target, sns.Spec.ClusterName))
	}

	// The restart is aimed at a host that can run the node. On OpenShift the
	// label just set moves the target into the storage workers' machine-config
	// pool, which rolls its configuration onto it and reboots it, and the agent
	// pod below is Ready before that.
	if node.Spec.Unschedulable {
		return r.migrateWaiting(ctx, ops, fmt.Sprintf("waiting for target worker %s to be uncordoned", target))
	}
	configured, err := r.targetConfigured(ctx, sns, &node)
	if err != nil {
		log.Error(err, "migrate: failed to compare the target's machine configuration", "target", target)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if !configured {
		return r.migrateWaiting(ctx, ops, fmt.Sprintf(
			"waiting for target worker %s to take the machine configuration of the cluster's storage workers", target))
	}

	// Wait for the storage-node-api pod to be Running+Ready on the target.
	ready, err := r.storageNodePodReady(ctx, sns.Namespace, sns.Name, target)
	if err != nil {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if !ready {
		return r.migrateWaiting(ctx, ops, fmt.Sprintf("waiting for storage-node pod on worker %s", target))
	}

	// Gate: the control plane resolves node_address via the target's per-pod
	// headless DNS name, which only exists once the target is published in the
	// storage-node-api EndpointSlice (built from labeled storage-plane nodes).
	// Hold in Preparing until the entry appears so the restart can resolve it.
	inSlice, err := r.endpointSliceHasWorker(ctx, sns.Namespace, sns.Name, target)
	if err != nil {
		log.Error(err, "migrate: failed to read storage-node-api EndpointSlice", "target", target)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if !inSlice {
		return r.migrateWaiting(ctx, ops,
			fmt.Sprintf("waiting for worker %s DNS to be published before restart", target))
	}

	return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseMigrating)
}

// migrateRestart runs the Migrating sub-phase: it issues the control-plane
// restart pointed at the target worker's node_address (once, gated by
// Triggered), then waits until the node is observed to LEAVE online (enter
// in_restart). Because /restart is asynchronous — the POST returns immediately
// while the old primary keeps reporting online — a plain "status == online"
// check would pass on the pre-restart status and let /promote fire into the
// in-flight restart. Confirming the node entered in_restart here means the
// Restarting phase's later "back to online" is the genuine post-restart state.
func (r *StorageNodeOpsReconciler) migrateRestart(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	target, clusterUUID, nodeUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !ops.Status.Triggered {
		payload := map[string]any{
			// Migration relocates a still-online node, so the control-plane
			// restart must run with force=true — a non-forced restart is rejected
			// unless the node is already OFFLINE ("Node must be offline"). Default
			// to true and honor an explicit spec.force override only when set.
			"force":        ops.Spec.Force == nil || *ops.Spec.Force,
			"node_address": utils.StorageNodeSetAPIAddress(target, sn.Namespace),
		}
		if ops.Spec.ReattachVolume != nil {
			payload["reattach_volume"] = *ops.Spec.ReattachVolume
		}
		if len(ops.Spec.NewSsdPcie) > 0 {
			payload["new_ssd_pcie"] = ops.Spec.NewSsdPcie
		}
		endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/restart", clusterUUID, nodeUUID)
		respBody, status, err := apiClient.Do(ctx, http.MethodPost, endpoint, payload)
		if err != nil || status >= 300 {
			if err == nil {
				err = fmt.Errorf("status %d: %s", status, string(respBody))
			}
			log.Error(err, "migrate: restart POST failed", "nodeUUID", nodeUUID, "target", target)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.Triggered = true
		ops.Status.Message = fmt.Sprintf("migrating node %s to worker %s, waiting for restart to begin", nodeUUID, target)
		if err := r.Status().Patch(ctx, ops, patch); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, "MigrateStarted", "MigrateStarted",
			"restart with target worker %s issued for node %s", target, nodeUUID)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeNormal, "MigrateStarted",
			fmt.Sprintf("restart with target worker %s issued for node %s", target, nodeUUID))
		// Poll quickly so the (typically tens-of-seconds) in_restart window is
		// reliably observed before the node returns online.
		return ctrl.Result{RequeueAfter: migrateRestartPoll}, nil
	}

	currentStatus, err := getNodeBackendStatus(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil {
		log.Error(err, "migrate: failed to get node status during restart-start poll")
		return ctrl.Result{RequeueAfter: migrateRestartPoll}, nil
	}
	if currentStatus == utils.NodeStatusOnline {
		// Still the pre-restart online — the async restart has not taken the
		// node down yet. Keep waiting; do NOT advance, or /promote would race
		// the in-flight restart.
		return r.migrateWaitingAfter(ctx, ops, migrateRestartPoll,
			fmt.Sprintf("waiting for restart of node %s to begin on worker %s", nodeUUID, target))
	}

	// Node has left online (in_restart / offline) — the restart is underway.
	return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseRestarting)
}

// migrateAwaitOnline runs the Restarting sub-phase: the restart is confirmed
// in-flight (the node left online in Migrating), so it waits for the node to
// return to online on the target host — the genuine post-restart state — and
// only then advances to Promoting.
func (r *StorageNodeOpsReconciler) migrateAwaitOnline(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	target, clusterUUID, nodeUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	placement, err := getNodePlacement(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil {
		log.Error(err, "migrate: failed to get node status during online poll")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if placement.Status != utils.NodeStatusOnline {
		return r.migrateWaiting(ctx, ops,
			fmt.Sprintf("waiting for node %s to come online on worker %s (status %s)", nodeUUID, target, placement.Status))
	}

	// Online is not enough: a restart that failed on the target leaves the
	// control plane to bring the node back on the host it was on, and promoting
	// it there and re-pointing the topology onto the target would report a
	// relocation that did not happen and hand the worker the node still runs on
	// to the release (GCP, 2026-12-15). The restart is not sent again: this
	// control plane may choose and format the target's journal a second time on
	// a repeated relocation. The node keeps running where it is, and the
	// migration can be retried with a new operation.
	var worker corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: target}, &worker); err != nil {
		log.Error(err, "migrate: failed to read target worker", "target", target)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if !onWorker(placement, &worker) {
		msg := fmt.Sprintf("node %s came back online, but not on worker %s (management address %s, host %s): "+
			"the restart did not move it, and it is not promoted", nodeUUID, target,
			placement.ManagementIP, placement.Hostname)
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "RelocationNotLanded", "RelocationNotLanded", "%s", msg)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "RelocationNotLanded", msg)
		return r.failOps(ctx, ops, msg)
	}

	return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhasePromoting)
}

// migratePromote runs the Promoting sub-phase: it issues the control-plane
// /promote for the relocated node (once, gated by Triggered), then re-points the
// Kubernetes topology onto the target worker and completes the op. /promote
// activates the new host's devices, fails and migrates the origin host's devices
// (starting a rebalance), sets the primary, and re-homes the logical volumes
// onto the relocated node.
func (r *StorageNodeOpsReconciler) migratePromote(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	sns *simplyblockv1alpha1.StorageNodeSet,
	target, clusterUUID, nodeUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !ops.Status.Triggered {
		endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/promote", clusterUUID, nodeUUID)
		respBody, status, err := apiClient.Do(ctx, http.MethodPost, endpoint, nil)
		if err != nil || status >= 300 {
			if err == nil {
				err = fmt.Errorf("status %d: %s", status, string(respBody))
			}
			log.Error(err, "migrate: promote POST failed", "nodeUUID", nodeUUID, "target", target)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.Triggered = true
		ops.Status.Message = fmt.Sprintf("promoted node %s on worker %s; rebalance started", nodeUUID, target)
		if err := r.Status().Patch(ctx, ops, patch); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("migrate: promoted relocated node; rebalance started", "nodeUUID", nodeUUID, "target", target)
		r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, "MigratePromoted", "MigratePromoted",
			"promote issued for node %s on worker %s; rebalance started", nodeUUID, target)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeNormal, "MigratePromoted",
			fmt.Sprintf("promote issued for node %s on worker %s; rebalance started", nodeUUID, target))
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Promote issued — re-point the Kubernetes topology: update this StorageNode's
	// spec.workerNode and swap the owning StorageNodeSet's worker list (and status)
	// from the source to the target worker.
	if err := r.reconcileMigratedTopology(ctx, sn, sns, target, ops.Spec.NewSsdPcie); err != nil {
		log.Error(err, "migrate: failed to reconcile topology after migration", "target", target)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, "MigrateCompleted", "MigrateCompleted",
		"node %s is online on worker %s", nodeUUID, target)
	r.emitOnStorageNode(ctx, ops, corev1.EventTypeNormal, "MigrateCompleted",
		fmt.Sprintf("node %s is online on worker %s", nodeUUID, target))
	return r.succeedOps(ctx, ops, sn)
}

// migrateRestartPoll is the requeue interval while waiting for the asynchronous
// restart to be observed entering in_restart. It is short so the (typically
// tens-of-seconds) in_restart window is reliably caught before the node returns
// online — otherwise the op could miss it and stall in Migrating.
const migrateRestartPoll = 3 * time.Second

// migrateWaiting patches the op's status message and requeues (after 10s)
// without changing the sub-phase — used while a migrate precondition is pending.
func (r *StorageNodeOpsReconciler) migrateWaiting(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	msg string,
) (ctrl.Result, error) {
	return r.migrateWaitingAfter(ctx, ops, 10*time.Second, msg)
}

// migrateWaitingAfter is migrateWaiting with a caller-chosen requeue interval.
func (r *StorageNodeOpsReconciler) migrateWaitingAfter(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	after time.Duration,
	msg string,
) (ctrl.Result, error) {
	logf.FromContext(ctx).Info("migrate: " + msg)
	patch := client.MergeFrom(ops.DeepCopy())
	ops.Status.Message = msg
	if err := r.Status().Patch(ctx, ops, patch); err != nil {
		// Surface the failure so the reconciler backs off and retries rather
		// than silently spinning with a stale status message.
		return ctrl.Result{}, fmt.Errorf("migrate: updating status message %q: %w", msg, err)
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// endpointSliceHasWorker reports whether the storage-node-api EndpointSlice
// publishes the given worker's per-pod DNS hostname with at least one address —
// i.e. whether <worker>.simplyblock-storage-node-api.<ns>.svc resolves.
func (r *StorageNodeOpsReconciler) endpointSliceHasWorker(
	ctx context.Context,
	namespace, storageNodeSetName, worker string,
) (bool, error) {
	log := logf.FromContext(ctx)
	var eps discoveryv1.EndpointSlice
	// Uncached read via the APIReader: this is a liveness gate — if it reads a
	// stale slice and misses the target's freshly-published endpoint, the
	// migration wedges in Preparing on "waiting for DNS" with no error. Reading
	// straight from the API server removes any dependence on informer freshness.
	if err := r.apiReader.Get(ctx, types.NamespacedName{
		Name:      kube.StorageNodeSetAPIEndpointSliceName(storageNodeSetName),
		Namespace: namespace,
	}, &eps); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	want := utils.NodeHostnameLabel(worker)
	for i := range eps.Endpoints {
		e := eps.Endpoints[i]
		if e.Hostname != nil && *e.Hostname == want && len(e.Addresses) > 0 {
			return true, nil
		}
	}
	// Diagnostic: dump exactly what the read returned so a recurrence tells us
	// whether the worker was absent (slice not yet published) or present but
	// unmatched (hostname/address mismatch) — the two have different root causes.
	seen := make([]string, 0, len(eps.Endpoints))
	for i := range eps.Endpoints {
		h := "<nil>"
		if eps.Endpoints[i].Hostname != nil {
			h = *eps.Endpoints[i].Hostname
		}
		seen = append(seen, fmt.Sprintf("%s=%v", h, eps.Endpoints[i].Addresses))
	}
	log.Info("migrate: target worker not present in storage-node-api EndpointSlice",
		"want", want, "sliceResourceVersion", eps.ResourceVersion, "endpoints", seen)
	return false, nil
}

// reconcileMigratedTopology re-points the operator's Kubernetes topology at the
// target worker after the backend node has moved. It updates this StorageNode's
// spec.workerNode in place (permitted for the operator service account; blocked
// for users by the StorageNode validating webhook) and swaps the owning
// StorageNodeSet.spec.workerNodes from the source worker to the target. It also
// migrates the per-node config source of truth: spec.nodeConfigs[source] is
// cloned onto spec.nodeConfigs[target] with newSsdPcie merged into its
// PcieAllowList, and the source entry is dropped. Persisting this keeps the
// StorageNodeSet reconciler from rebuilding the target's ConfigMap entry back to
// fleet defaults (which would drop the newly bound devices) and removes the
// stale source-host config.
func (r *StorageNodeOpsReconciler) reconcileMigratedTopology(
	ctx context.Context,
	sn *simplyblockv1alpha1.StorageNode,
	sns *simplyblockv1alpha1.StorageNodeSet,
	target string,
	newSsdPcie []string,
) error {
	source := sn.Spec.WorkerNode

	// 1. Re-point the StorageNode CR at the target worker. The UUID and status
	//    are preserved — the same backend node simply runs on a different host.
	//    The name no longer encodes the worker, so the worker label is the
	//    human-facing indicator and is refreshed alongside the spec.
	if sn.Spec.WorkerNode != target {
		patch := client.MergeFrom(sn.DeepCopy())
		sn.Spec.WorkerNode = target
		if sn.Labels == nil {
			sn.Labels = map[string]string{}
		}
		sn.Labels["storage.simplyblock.io/worker"] = sanitiseDNSLabel(target)
		if err := r.Patch(ctx, sn, patch); err != nil {
			return fmt.Errorf("re-pointing StorageNode %s to worker %s: %w", sn.Name, target, err)
		}
	}

	// 2. Reconcile the StorageNodeSet worker list and per-node config: drop the
	//    source worker, add the target, and move nodeConfigs[source] to
	//    nodeConfigs[target] (with newSsdPcie merged in). Re-fetch to patch
	//    against the latest version.
	var fresh simplyblockv1alpha1.StorageNodeSet
	if err := r.Get(ctx, types.NamespacedName{Name: sns.Name, Namespace: sns.Namespace}, &fresh); err != nil {
		return err
	}

	// New worker list: source removed, target present.
	workers := make([]string, 0, len(fresh.Spec.WorkerNodes)+1)
	hasTarget := false
	workersChanged := false
	for _, w := range fresh.Spec.WorkerNodes {
		if w == source {
			workersChanged = true
			continue
		}
		if w == target {
			hasTarget = true
		}
		workers = append(workers, w)
	}
	if !hasTarget {
		workers = append(workers, target)
		workersChanged = true
	}

	// Migrated per-node config for the target. Prefer an existing target entry
	// (idempotent re-runs), otherwise clone the source's overrides. The effective
	// PcieAllowList is the entry's own list, or the fleet default when unset;
	// newSsdPcie is merged into it so the added devices persist across rebuilds.
	targetCfg, hadTargetCfg := fresh.Spec.NodeConfigs[target]
	_, hadSourceCfg := fresh.Spec.NodeConfigs[source]
	if !hadTargetCfg {
		targetCfg = fresh.Spec.NodeConfigs[source] // zero value if source has none
	}
	if len(newSsdPcie) > 0 {
		effPcie := targetCfg.PcieAllowList
		if len(effPcie) == 0 {
			effPcie = fresh.Spec.PcieAllowList
		}
		targetCfg.PcieAllowList = mergePcieList(effPcie, newSsdPcie)
	}
	setTarget := hadTargetCfg || hadSourceCfg || len(newSsdPcie) > 0

	if !workersChanged && !hadSourceCfg && !setTarget {
		// Spec already reconciled (idempotent re-run); still prune the stale
		// source-host status entry left behind by the move.
		if err := r.pruneMigratedSourceStatus(ctx, fresh.Name, fresh.Namespace, source, sn.Status.UUID); err != nil {
			return err
		}
		r.removeSourceWorkerLabels(ctx, source, sn.Status.UUID, fresh.Namespace)
		return nil
	}

	patch := client.MergeFrom(fresh.DeepCopy())
	fresh.Spec.WorkerNodes = workers
	if hadSourceCfg {
		delete(fresh.Spec.NodeConfigs, source)
	}
	if setTarget {
		if fresh.Spec.NodeConfigs == nil {
			fresh.Spec.NodeConfigs = map[string]simplyblockv1alpha1.StorageNodeOverrides{}
		}
		fresh.Spec.NodeConfigs[target] = targetCfg
	}
	if err := r.Patch(ctx, &fresh, patch); err != nil {
		return fmt.Errorf("reconciling StorageNodeSet %s topology: %w", fresh.Name, err)
	}

	// 3. Prune the stale source-host entry from status. The status sync keys
	//    Status.Nodes by hostname, so once the migrated node reports from the
	//    target it is appended as a new entry while the source entry (same
	//    backend UUID) lingers. Drop it so the set reflects only live hosts.
	if err := r.pruneMigratedSourceStatus(ctx, fresh.Name, fresh.Namespace, source, sn.Status.UUID); err != nil {
		return err
	}

	// 4. Remove storage-plane labels from the source K8s Node now that no
	//    storage node runs there. Best-effort: the migration itself has already
	//    succeeded at this point.
	r.removeSourceWorkerLabels(ctx, source, sn.Status.UUID, fresh.Namespace)
	return nil
}

// pruneMigratedSourceStatus removes the StorageNodeSet.Status.Nodes entry left
// on the source host after a node migrated away — matched by the source
// hostname and the migrated node's backend UUID so sibling nodes still on that
// host (multi-socket) and unrelated in-flight (UUID=="") entries are untouched.
func (r *StorageNodeOpsReconciler) pruneMigratedSourceStatus(
	ctx context.Context,
	name, namespace, source, uuid string,
) error {
	if uuid == "" {
		return nil // cannot match safely without the migrated node's UUID
	}
	var sns simplyblockv1alpha1.StorageNodeSet
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &sns); err != nil {
		return err
	}
	kept := make([]simplyblockv1alpha1.NodeStatus, 0, len(sns.Status.Nodes))
	removed := false
	for _, n := range sns.Status.Nodes {
		if n.Hostname == source && n.UUID == uuid {
			removed = true
			continue
		}
		kept = append(kept, n)
	}
	if !removed {
		return nil
	}
	patch := client.MergeFrom(sns.DeepCopy())
	sns.Status.Nodes = kept
	if err := r.Status().Patch(ctx, &sns, patch); err != nil {
		return fmt.Errorf("pruning migrated source status entry for %s on %s: %w", uuid, source, err)
	}
	return nil
}

// removeSourceWorkerLabels removes storage-plane K8s Node labels from the source
// worker after a successful migration. It removes:
//   - the UUID slot label whose value matches migratedUUID (identifies this node's slot)
//   - io.simplyblock.node-type and io.simplyblock.storagenodeset if no other
//     StorageNode CRs in the namespace still target this worker (multi-socket guard)
//
// Best-effort: errors are logged but do not block the migration result.
func (r *StorageNodeOpsReconciler) removeSourceWorkerLabels(
	ctx context.Context,
	source, migratedUUID, namespace string,
) {
	log := logf.FromContext(ctx)

	var snList simplyblockv1alpha1.StorageNodeList
	if err := r.List(ctx, &snList, client.InNamespace(namespace)); err != nil {
		log.Error(err, "removeSourceWorkerLabels: failed to list StorageNodes", "source", source)
		return
	}
	hasOtherSNs := false
	for _, sn := range snList.Items {
		if sn.Spec.WorkerNode == source {
			hasOtherSNs = true
			break
		}
	}

	var node corev1.Node
	if err := r.Get(ctx, client.ObjectKey{Name: source}, &node); err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(err, "removeSourceWorkerLabels: failed to get k8s Node", "source", source)
		}
		return
	}

	patch := client.MergeFrom(node.DeepCopy())
	changed := false

	// Remove the UUID slot label that identifies this storage node's slot.
	for k, v := range node.Labels {
		if strings.HasPrefix(k, storageNodeUUIDLabelPrefix) && v == migratedUUID {
			delete(node.Labels, k)
			changed = true
		}
	}

	// Remove cluster-level labels only when no sibling storage nodes remain on this host.
	if !hasOtherSNs {
		for _, lk := range []string{kube.LabelNodeType, kube.LabelStorageNodeSet} {
			if _, ok := node.Labels[lk]; ok {
				delete(node.Labels, lk)
				changed = true
			}
		}
	}

	if !changed {
		return
	}
	if err := r.Patch(ctx, &node, patch); err != nil {
		log.Error(err, "removeSourceWorkerLabels: failed to patch k8s Node", "source", source)
		return
	}
	log.Info("Removed storage-plane labels from migrated source node", "node", source)
}

// ensureMigratedWorkerConfig clones the source worker's entry in the per-node
// ConfigMap onto the target worker so the storage-node pod scheduled on the
// target boots with the same effective configuration. When newSsdPcie is
// non-empty those PCIe addresses are merged into the cloned entry's PCI_ALLOWED.
//
// It writes the ConfigMap directly because the target is not yet in
// spec.workerNodes, so the StorageNodeSet reconciler would not build an entry
// for it. reconcileMigratedTopology later persists the durable source of truth
// into spec.nodeConfigs[target]. Idempotent: an existing target entry is left
// untouched.
func (r *StorageNodeOpsReconciler) ensureMigratedWorkerConfig(
	ctx context.Context,
	sns *simplyblockv1alpha1.StorageNodeSet,
	source, target string,
	newSsdPcie []string,
) error {
	name := PerNodeConfigMapName(sns.Name)
	var cm corev1.ConfigMap
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: sns.Namespace}, &cm); err != nil {
		return fmt.Errorf("getting per-node ConfigMap %s: %w", name, err)
	}
	if _, ok := cm.Data[target]; ok {
		return nil // already cloned
	}
	srcEntry, ok := cm.Data[source]
	if !ok {
		return fmt.Errorf("per-node ConfigMap %s has no entry for source worker %q", name, source)
	}

	patch := client.MergeFrom(cm.DeepCopy())
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[target] = mergePcieAllowedIntoEnvFile(srcEntry, newSsdPcie)
	if err := r.Patch(ctx, &cm, patch); err != nil {
		return fmt.Errorf("cloning per-node config %q -> %q: %w", source, target, err)
	}
	return nil
}

// mergePcieAllowedIntoEnvFile returns the per-node env-file text with extra PCIe
// addresses merged into its PCI_ALLOWED= line (deduplicated, order preserved,
// shell-quoted to match buildPerNodeEnvFile). The input is returned unchanged
// when extra is empty. A PCI_ALLOWED line is appended if none is present.
func mergePcieAllowedIntoEnvFile(envFile string, extra []string) string {
	if len(extra) == 0 {
		return envFile
	}
	const prefix = "PCI_ALLOWED="
	lines := strings.Split(envFile, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		current := parseShellCSV(strings.TrimPrefix(line, prefix))
		lines[i] = prefix + utils.ShellQuote(strings.Join(mergePcieList(current, extra), ","))
		return strings.Join(lines, "\n")
	}
	// No PCI_ALLOWED line: append one, preserving a single trailing newline.
	trimmed := strings.TrimRight(envFile, "\n")
	return trimmed + "\n" + prefix + utils.ShellQuote(strings.Join(mergePcieList(nil, extra), ",")) + "\n"
}

// parseShellCSV parses a shell-quoted, comma-separated value (as produced by
// utils.ShellQuote) into its elements, dropping empties.
func parseShellCSV(v string) []string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && strings.HasPrefix(v, "'") && strings.HasSuffix(v, "'") {
		v = v[1 : len(v)-1]
		v = strings.ReplaceAll(v, `'\''`, "'") // undo ShellQuote escaping
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// mergePcieList concatenates base and extra, dropping empties and duplicates
// while preserving first-seen order.
func mergePcieList(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, group := range [][]string{base, extra} {
		for _, s := range group {
			if s == "" {
				continue
			}
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

// storageNodePodReady reports whether the storage-node DaemonSet pod on the given
// worker is Running and Ready, which is the precondition for the control plane to
// reach that host's storage-node-api at node_address. It selects on the per-set
// label so it inspects only the target StorageNodeSet's pods, not every set in
// the cluster.
func (r *StorageNodeOpsReconciler) storageNodePodReady(
	ctx context.Context,
	namespace, storageNodeSetName, workerName string,
) (bool, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods,
		client.InNamespace(namespace),
		client.MatchingLabels{kube.LabelApp: kube.AppStorageNode, kube.LabelStorageNodeSet: storageNodeSetName},
	); err != nil {
		return false, err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName != workerName || p.Status.Phase != corev1.PodRunning {
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				return true, nil
			}
		}
	}
	return false, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Drain state machine (action=remove)
// Phases: Validating → ShuttingDown → MigratingDevices → Migrating → Verifying → Removing
// (Suspending and Reshuffling are legacy phases a CR may still carry across
// an upgrade; runDrain carries them forward.)
// ─────────────────────────────────────────────────────────────────────────────

func (r *StorageNodeOpsReconciler) runDrain(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	switch ops.Status.SubPhase {
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseValidating:
		return r.drainValidate(ctx, ops, sn, clusterUUID, apiClient)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseShuttingDown:
		return r.drainShutdown(ctx, ops, sn, clusterUUID, apiClient)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseMigratingDevices:
		return r.drainMigrateDevices(ctx, ops, sn, clusterUUID, apiClient)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseMigrating:
		return r.drainMigrate(ctx, ops, sn, clusterUUID, apiClient)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseVerifying:
		return r.drainVerify(ctx, ops, sn, clusterUUID, apiClient)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseSuspending:
		// Legacy: a CR that was suspending its node when the operator was
		// upgraded. The drain shuts the node down now, and drainShutdown
		// already handles a node that is suspended (or stopped) rather than
		// online, so carrying the op into ShuttingDown is exact. Failing it
		// here -- which the default branch would -- left the node suspended
		// with nothing to resume it.
		return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseShuttingDown)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseReshuffling:
		// Legacy: a CR that entered this phase before replica reallocation moved
		// back into the removal. Nothing to do here any more -- the DELETE that
		// Removing issues reallocates the roles itself, in the order that step
		// requires. Advancing rather than failing lets an op that is mid-flight
		// across the upgrade finish instead of stranding its node.
		return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseRemoving)
	case simplyblockv1alpha1.StorageNodeOpsSubPhaseRemoving:
		return r.drainRemove(ctx, ops, sn, clusterUUID, apiClient)
	default:
		return r.failOps(ctx, ops, fmt.Sprintf("unknown drain sub-phase %q", ops.Status.SubPhase))
	}
}

func (r *StorageNodeOpsReconciler) drainValidate(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	nodeUUID := sn.Status.UUID

	volumes, err := listNodeVolumes(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil {
		log.Error(err, "drain: failed to list volumes during validation")
		return ctrl.Result{RequeueAfter: drainRequeueImmediate}, nil
	}

	sysFilter, err := r.resolveOpsSystemVolumeFilter(ops)
	if err != nil {
		return r.failOps(ctx, ops, "invalid systemVolumeFilterRegex: "+err.Error())
	}

	_, pinned, unmanaged, _, _, err := matchVolumesToPVs(ctx, r.Client, volumes, sysFilter)
	if err != nil {
		log.Error(err, "drain: matchVolumesToPVs failed during validation")
		return ctrl.Result{RequeueAfter: drainRequeueImmediate}, nil
	}

	if len(pinned) > 0 {
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "PinnedVolumeBlocking", "PinnedVolumeBlocking",
			"drain blocked: %d pinned volume(s) on node %s — remove the %s annotation to proceed",
			len(pinned), nodeUUID, kube.AnnoSelectedStorageNode)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "PinnedVolumeBlocking", fmt.Sprintf("drain blocked: %d pinned volume(s) on node %s — remove the %s annotation to proceed", len(pinned), nodeUUID, kube.AnnoSelectedStorageNode))
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.Message = fmt.Sprintf("blocked: %d pinned volume(s) — remove %s annotation", len(pinned), kube.AnnoSelectedStorageNode)
		_ = r.Status().Patch(ctx, ops, patch)
		return ctrl.Result{RequeueAfter: 60 * time.Second}, nil
	}

	if len(unmanaged) > 0 {
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "UnmanagedVolumeBlocking", "UnmanagedVolumeBlocking",
			"drain blocked: %d unmanaged volume(s) on node %s — remove them manually",
			len(unmanaged), nodeUUID)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "UnmanagedVolumeBlocking", fmt.Sprintf("drain blocked: %d unmanaged volume(s) on node %s — remove them manually", len(unmanaged), nodeUUID))
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.Message = fmt.Sprintf("blocked: %d unmanaged volume(s) — remove manually", len(unmanaged))
		_ = r.Status().Patch(ctx, ops, patch)
		return ctrl.Result{RequeueAfter: 60 * time.Second}, nil
	}

	// Failure-domain balance gate: the backend's own admission check
	// (check_fd_admission_for_remove) will refuse the DELETE call later in
	// this drain if removing this node would violate the +/-1 balance rule
	// -- but by then the node has already been shut down (ShuttingDown runs
	// before Removing), and a stopped node has no path back on its own.
	// Checking it here, before ShuttingDown, means an infeasible removal
	// never stops the node in the first place.
	//
	// Fails outright rather than blocking-and-requeuing like the
	// pinned/unmanaged-volume checks above: those resolve by acting ON THIS
	// NODE (drop the annotation, delete the volume), so the same ops can
	// just notice and proceed. Restoring failure-domain balance never does
	// -- it needs a deliberate cluster-wide change (add a host, or remove a
	// different node instead) that this ops has no way to detect on its
	// own, so silently polling every 60s would leave a permanently-stuck
	// Running ops easy to miss in `kubectl get storagenodeops`. Failing is
	// safe here specifically because handleDeletion (storagenode_controller.go)
	// now refuses to remove the StorageNode's finalizer while its remove
	// ops is Failed -- the CR stays, nothing gets orphaned, and a human
	// must either fix the imbalance and delete this ops to retry, or
	// restore the worker to spec.workerNodes to keep it.
	reason, err := r.fdRemovalBalanceCheck(ctx, sn)
	if err != nil {
		log.Error(err, "drain: failed to check failure-domain balance for removal")
		return ctrl.Result{RequeueAfter: drainRequeueImmediate}, nil
	}
	if reason != "" {
		return r.failOps(ctx, ops, fmt.Sprintf(
			"removing node %s would violate failure-domain balance: %s", nodeUUID, reason))
	}

	return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseShuttingDown)
}

// fdRemovalBalanceCheck reports whether removing sn would violate the
// cluster's failure-domain balance rule, mirroring the backend's
// check_fd_admission_for_remove (simplyblock_core), including its very
// first early-out: a no-op when the cluster doesn't have failure domains
// enabled at all. Re-fetches the parent StorageNodeSet (and StorageCluster)
// rather than threading them through runDrain's whole dispatch chain --
// Validating is the only sub-phase that needs them. Returns ("", nil) when
// removal is fine (including when FD data isn't populated yet, same as the
// backend's own early-outs); a non-empty reason means drainValidate must
// fail rather than advance to ShuttingDown.
func (r *StorageNodeOpsReconciler) fdRemovalBalanceCheck(
	ctx context.Context, sn *simplyblockv1alpha1.StorageNode,
) (string, error) {
	var sns simplyblockv1alpha1.StorageNodeSet
	if err := r.Get(ctx, types.NamespacedName{
		Name:      sn.Spec.StorageNodeSetRef,
		Namespace: sn.Namespace,
	}, &sns); err != nil {
		return "", fmt.Errorf("fetching StorageNodeSet %s: %w", sn.Spec.StorageNodeSetRef, err)
	}
	var cluster simplyblockv1alpha1.StorageCluster
	if err := r.Get(ctx, types.NamespacedName{
		Name:      sns.Spec.ClusterName,
		Namespace: sn.Namespace,
	}, &cluster); err != nil {
		return "", fmt.Errorf("fetching StorageCluster %s: %w", sns.Spec.ClusterName, err)
	}
	if !ptr.BoolFromOrFalse(cluster.Spec.EnableFailureDomains) {
		return "", nil
	}
	hostDomains, err := clusterFailureDomainHosts(ctx, r.Client, sn.Namespace, sns.Spec.ClusterName)
	if err != nil {
		return "", fmt.Errorf("computing failure-domain host map: %w", err)
	}
	// Counts are built from the PRE-removal host map so every domain that
	// currently has a host stays represented -- including at zero, once
	// decremented below -- rather than being derived from a post-removal
	// hostDomains that has the affected host's key deleted outright (which
	// would drop the domain from the map entirely once it had no
	// surviving host, and hide that from fdRemovalBalanceViolation).
	counts := map[int32]int{}
	for _, fd := range hostDomains {
		counts[fd]++
	}
	if sn.Status.Ports != nil {
		if removedDomain, ok := hostDomains[sn.Status.Ports.Management]; ok &&
			!hostHasSurvivingSibling(ctx, r.Client, sn.Namespace, sns.Spec.ClusterName, sn.Status.Ports.Management, sn.Status.UUID) {
			// Multi-node hosts (spec.socketsToUse / spec.nodesPerSocket > 1)
			// run more than one StorageNode per physical host, all sharing
			// this management IP -- only decrement the domain's count when
			// no sibling StorageNode at this IP survives the removal, so
			// removing one node on a shared host doesn't make the whole
			// host (and a sibling still running on it) vanish from the count.
			counts[removedDomain]--
		}
	}
	return fdRemovalBalanceViolation(counts), nil
}

// isNodeStopped reports whether a node's SPDK is no longer serving, which is
// what the drain waits for before it moves anything.
//
// Several statuses mean it: the shutdown's landing status offline, and the
// removal statuses a re-driven drain may already have reached. Waiting for one
// exact status would hang whenever the node arrived at a different one -- and
// the shutdown's landing status is not something this controller chooses.
//
// in_shutdown is deliberately not one of them: it means the shutdown is still
// running, and that shutdown ends by writing offline. Advancing on it started
// the device step under a live shutdown, whose offline write then undid the
// step's migrating_devices stamp, and the rebuild of the node's own distribs
// queued on the node itself for ever (2026-09-30, runs 19 and 24).
func isNodeStopped(status string) bool {
	switch status {
	case utils.NodeStatusOffline,
		nodeStatusMigratingDevices,
		nodeStatusMigratingLvols,
		nodeStatusInRemoval,
		utils.NodeStatusRemoved,
		nodeStatusRemovedFailed:
		return true
	default:
		return false
	}
}

func (r *StorageNodeOpsReconciler) drainShutdown(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	nodeUUID := sn.Status.UUID

	if !ops.Status.Triggered {
		currentStatus, err := getNodeBackendStatus(ctx, apiClient, clusterUUID, nodeUUID)
		if err != nil {
			log.Error(err, "drain: could not read node status before suspend, retrying")
			return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
		}
		if currentStatus == utils.NodeStatusInShutdown {
			// Somebody else's shutdown is running. Triggering the removal
			// under it would stamp pending_removal over in_shutdown, and that
			// shutdown then ends by writing offline. Wait for it to land first.
			log.Info("drain: node is shutting down; triggering the removal once it has stopped")
			patch := client.MergeFrom(ops.DeepCopy())
			ops.Status.Message = "node is shutting down; waiting for it to stop before triggering the removal"
			_ = r.Status().Patch(ctx, ops, patch)
			return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
		}

		// The removal's first step, on the control plane: admit the node,
		// mark it pending_removal (no way back from there), shut it down and
		// rebuild its devices. Sent for a node that is already stopped too:
		// the admission, the status and the rebuild are all still needed.
		endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/prepare-removal", clusterUUID, nodeUUID)
		body, status, err := apiClient.Do(ctx, http.MethodPost, endpoint, nil)
		if err != nil || status >= 300 {
			class := webapi.ClassifyError(err, status)
			if err == nil {
				err = fmt.Errorf("prepare-removal returned status %d: %s", status, string(body))
			}
			if class.Retryable {
				log.Error(err, "drain: transient error triggering the removal, retrying")
				return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
			}
			// Refused at admission: nothing was changed on the node, so there
			// is nothing to resume either.
			return r.failOps(ctx, ops, fmt.Sprintf("the control plane refused to remove node %s: %v", nodeUUID, err))
		}
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.Triggered = true
		ops.Status.Message = "removal triggered; waiting for the node to stop"
		_ = r.Status().Patch(ctx, ops, patch)
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
	}

	// Poll node status.
	endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s", clusterUUID, nodeUUID)
	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil || status >= 300 {
		if err == nil {
			err = fmt.Errorf("status %d", status)
		}
		log.Error(err, "drain: failed to GET node status during suspend poll")
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
	}
	var nodeResp utils.NodeStatusResponse
	if err := json.Unmarshal(body, &nodeResp); err != nil {
		log.Error(err, "drain: failed to unmarshal node status")
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
	}
	if !isNodeStopped(nodeResp.Status) {
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "DrainShutdownPending", "DrainShutdownPending",
			"waiting for node %s to stop (current status: %s)", nodeUUID, nodeResp.Status)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "DrainShutdownPending", fmt.Sprintf("waiting for node %s to stop (current status: %s)", nodeUUID, nodeResp.Status))
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
	}
	// Devices before lvols: the node's devices are failed and rebuilt onto peers
	// first, and only then are its volumes drained. The volumes are served from
	// their replicas throughout, which is slower than being served locally, so
	// MigratingDevices reports its progress rather than leaving that unexplained.
	return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseMigratingDevices)
}

func (r *StorageNodeOpsReconciler) drainMigrate(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	nodeUUID := sn.Status.UUID

	var vmigList simplyblockv1alpha1.VolumeMigrationList
	if err := r.List(ctx, &vmigList,
		client.InNamespace(ops.Namespace),
		client.MatchingLabels{"storage.simplyblock.io/drain-node": nodeUUID},
	); err != nil {
		log.Error(err, "drain: failed to list VolumeMigration CRs")
		return ctrl.Result{RequeueAfter: drainRequeueMigrate}, nil
	}

	// Handle failed migrations.
	if res, handled := r.handleFailedVolumeMigrations(ctx, ops, apiClient, vmigList.Items); handled {
		return res, nil
	}

	// Counted in volumes: a CR that carries a shared subsystem moves every
	// member volume, and the operator reads "N of M volumes".
	completed, inProgress, completedCRs := 0, 0, 0
	for i := range vmigList.Items {
		n := drainMigrationVolumes(&vmigList.Items[i])
		if vmigList.Items[i].Status.Phase == simplyblockv1alpha1.VolumeMigrationPhaseCompleted {
			completed += n
			completedCRs++
		} else {
			inProgress += n
		}
	}

	existingVMNames := make(map[string]struct{}, len(vmigList.Items))
	for i := range vmigList.Items {
		existingVMNames[vmigList.Items[i].Name] = struct{}{}
	}

	if len(vmigList.Items) == 0 || r.hasMissingVolumeMigrationsOps(ctx, apiClient, clusterUUID, nodeUUID, ops, existingVMNames, vmigList.Items) {
		return r.createMissingVolumeMigrationsOps(ctx, apiClient, clusterUUID, ops, sn, vmigList.Items, existingVMNames)
	}

	if inProgress == 0 && completedCRs == len(vmigList.Items) {
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.VolumesMigrated = completed
		ops.Status.VolumesPending = 0
		_ = r.Status().Patch(ctx, ops, patch)

		for i := range vmigList.Items {
			vm := &vmigList.Items[i]
			if err := r.Delete(ctx, vm); err != nil {
				log.Error(err, "drain: failed to delete completed VolumeMigration", "name", vm.Name)
			}
		}
		r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, "MigrationCompleted", "MigrationCompleted",
			"all %d volume migrations completed", completed)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeNormal, "MigrationCompleted", fmt.Sprintf("all %d volume migrations completed", completed))
		return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseVerifying)
	}

	patch := client.MergeFrom(ops.DeepCopy())
	ops.Status.VolumesMigrated = completed
	ops.Status.VolumesPending = inProgress
	ops.Status.Message = fmt.Sprintf("Migrating: %d of %d volumes migrated", completed, completed+inProgress)
	_ = r.Status().Patch(ctx, ops, patch)
	return ctrl.Result{RequeueAfter: drainRequeueMigrate}, nil
}

func (r *StorageNodeOpsReconciler) handleFailedVolumeMigrations(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	apiClient *webapi.Client,
	items []simplyblockv1alpha1.VolumeMigration,
) (ctrl.Result, bool) {
	log := logf.FromContext(ctx)
	// Failed and Aborted are both retried, but only Failed says anything
	// about the target. An abort is a decision -- spec.abort set, a cancel
	// from elsewhere -- not a verdict on the node the volume was heading to,
	// so it is deleted and re-issued without the target being recorded or
	// counted; otherwise every abort of a drain's own CR burnt a good node.
	var failed, aborted []simplyblockv1alpha1.VolumeMigration
	switch_ := func(vm simplyblockv1alpha1.VolumeMigration) {
		switch vm.Status.Phase {
		case simplyblockv1alpha1.VolumeMigrationPhaseFailed:
			failed = append(failed, vm)
		case simplyblockv1alpha1.VolumeMigrationPhaseAborted:
			aborted = append(aborted, vm)
		}
	}
	for i := range items {
		switch_(items[i])
	}
	if len(failed)+len(aborted) == 0 {
		return ctrl.Result{}, false
	}

	// The target is recorded as exhausted BEFORE any delete, and the status
	// write is what makes the next attempt a different attempt. Deleting alone
	// re-picks from the same ordered candidate list, so the volume goes back to
	// the node it just failed on -- with one volume, for ever. The event says
	// "will retry with new target"; recording it is what makes that true.
	//
	// That holds on the pause path too. It used to delete first and count
	// never, and a drain reads "cluster is rebalancing" most of the time, so a
	// target the control plane refuses outright was offered again ~320 times
	// in ten minutes with one failure counted (2026-09-29, run 10).
	opsPatch := client.MergeFrom(ops.DeepCopy())
	recorded := recordExhaustedTargets(ops, failed)
	if recorded {
		if err := r.Status().Patch(ctx, ops, opsPatch); err != nil {
			// Deleting without the record would lose the escalation, so leave
			// the CRs alone and come back: a failed CR is idle, not harmful.
			log.Error(err, "drain: could not record exhausted migration targets; not deleting yet")
			return ctrl.Result{RequeueAfter: drainRequeueImmediate}, true
		}
	}

	// Cluster paused: delete and wait; the next pass recreates them.
	if res, paused := r.clusterPauseCheck(ctx, ops, apiClient); paused {
		for i := range failed {
			_ = r.Delete(ctx, &failed[i])
		}
		for i := range aborted {
			_ = r.Delete(ctx, &aborted[i])
		}
		log.Info("drain: cluster not ready, deleted failed VMs and pausing", "count", len(failed)+len(aborted))
		return res, true
	}

	// Cluster ready: delete failed CRs and let createMissingVolumeMigrationsOps recreate them.

	for i := range failed {
		vm := &failed[i]
		if err := r.Delete(ctx, vm); err != nil {
			log.Error(err, "drain: failed to delete failed VolumeMigration", "name", vm.Name)
			continue
		}
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "MigrationRetry", "MigrationRetry",
			"VolumeMigration %s failed on %s, deleted and will retry with another target",
			vm.Name, vm.Spec.TargetNodeUUID)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "MigrationRetry",
			fmt.Sprintf("VolumeMigration %s failed on %s, deleted and will retry with another target",
				vm.Name, vm.Spec.TargetNodeUUID))
	}
	for i := range aborted {
		vm := &aborted[i]
		if err := r.Delete(ctx, vm); err != nil {
			log.Error(err, "drain: failed to delete aborted VolumeMigration", "name", vm.Name)
			continue
		}
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "MigrationRetry", "MigrationRetry",
			"VolumeMigration %s was aborted, deleted and will be re-issued (target %s not blamed)",
			vm.Name, vm.Spec.TargetNodeUUID)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "MigrationRetry",
			fmt.Sprintf("VolumeMigration %s was aborted, deleted and will be re-issued (target %s not blamed)",
				vm.Name, vm.Spec.TargetNodeUUID))
	}
	return ctrl.Result{RequeueAfter: drainRequeueImmediate}, true
}

// recordExhaustedTargets marks the target of every failed migration that the
// target can actually be blamed for. Returns true if anything changed, so the
// caller only writes status when there is something new to write.
//
// Separate from the reconcile it is called from so the decision -- which
// failures burn a target and which do not -- is testable without an API server
// behind it.
func recordExhaustedTargets(
	ops *simplyblockv1alpha1.StorageNodeOps,
	failed []simplyblockv1alpha1.VolumeMigration,
) bool {
	recorded := false
	for i := range failed {
		target := failed[i].Spec.TargetNodeUUID
		if target == "" {
			continue
		}
		pv := failed[i].Spec.PVName

		// Once per failed CR. The CR outlives the pass that counts it until
		// the delete lands, so a pass cut short -- status write refused,
		// delete refused, operator restarted -- re-observes the same Failed
		// CR and would count it again, pushing the unattributed count toward
		// the bound on repeats of one failure. A recreated CR has a new UID.
		if markFailureCounted(ops, pv, string(failed[i].UID)) {
			continue
		}

		// Attribution decides how FAST a target is abandoned, never whether it
		// ever is. A failure the target caused burns it at once. One it did not
		// cause is retried, but counted -- otherwise the drain recreates the
		// same migration against the same node for ever, which is what happens
		// when nothing can be blamed and nothing is bounded.
		if targetWasEngaged(&failed[i]) || targetRefusedByBackend(&failed[i]) {
			if recordDrainTargetTried(ops, pv, target) {
				recorded = true
			}
			continue
		}

		if bumpUnattributedFailure(ops, pv, target) >= MaxUnattributedFailures {
			if recordDrainTargetTried(ops, pv, target) {
				resetUnattributedFailures(ops, pv)
				recorded = true
			}
			continue
		}
		recorded = true // the count itself is state worth persisting
	}
	return recorded
}

// MaxUnattributedFailures bounds how many times one volume's migration may fail
// for a reason outside the target before that target is abandoned anyway.
//
// Mirrors NODE_DRAIN_MAX_RESTARTS_PER_TARGET in the control plane's own drain,
// which has always had this bound; the operator's escalation was written
// without it and could loop indefinitely.
const MaxUnattributedFailures = 10

// bumpUnattributedFailure increments and returns the count of consecutive
// unattributed failures of pvName's migration against target.
//
// The count is per target, not per volume. Failures nobody can pin on a node
// are only comparable while the node stays the same: the bound exists to
// abandon a target that keeps failing for reasons outside itself, and ten
// such failures spread over three candidates -- the online set changed, a
// retry landed elsewhere -- say nothing about the third. A count kept per
// volume alone reached the bound on that third node and burnt it for
// failures it never saw. A different target restarts the count at one.
func bumpUnattributedFailure(ops *simplyblockv1alpha1.StorageNodeOps, pvName, target string) int {
	for i := range ops.Status.DrainTargetsTried {
		entry := &ops.Status.DrainTargetsTried[i]
		if entry.PVName != pvName {
			continue
		}
		if entry.FailingTarget != target {
			entry.FailingTarget = target
			entry.Failures = 0
		}
		entry.Failures++
		return entry.Failures
	}
	ops.Status.DrainTargetsTried = append(ops.Status.DrainTargetsTried,
		simplyblockv1alpha1.VolumeDrainTargets{PVName: pvName, Failures: 1, FailingTarget: target})
	return 1
}

// resetUnattributedFailures clears the count so the next candidate target is
// judged on its own attempts rather than inheriting the previous one's.
func resetUnattributedFailures(ops *simplyblockv1alpha1.StorageNodeOps, pvName string) {
	for i := range ops.Status.DrainTargetsTried {
		if ops.Status.DrainTargetsTried[i].PVName == pvName {
			ops.Status.DrainTargetsTried[i].Failures = 0
			ops.Status.DrainTargetsTried[i].FailingTarget = ""
			return
		}
	}
}

// targetWasEngaged reports whether a failed migration ever reached the point of
// working against its target, and so whether the failure says anything about
// that target.
//
// A migration fails for two very different kinds of reason. Some are about the
// target -- the register on its replica failed, it went offline mid-copy. Others
// are about the environment and would fail identically against every node: the
// volume's consumer pod is not Running, the PV cannot be resolved, the cluster
// is busy. Burning a target for the second kind destroys good candidates for
// something that was never their fault.
//
// Observed on 2026-09-25: the volume's fio pod died, so every later attempt
// failed the consumer-pod precondition inside a minute, before touching the
// target -- and three untried, perfectly good targets were marked exhausted on
// the strength of it. With all six gone the drain stalled permanently, on what
// was a recoverable situation.
//
// SourceNodeUUID is the marker because reconcileRunning is the only place that
// writes it (volumemigration_controller.go), and it does so from the first
// successful poll after the migration starts moving data. Its presence
// therefore means "this migration actually ran against this target"; its
// absence means the failure happened in validation or earlier, where the target
// is not implicated. Phase cannot be used instead: setFailed overwrites it with
// Failed, losing the phase the failure came from.
func targetWasEngaged(vm *simplyblockv1alpha1.VolumeMigration) bool {
	return vm.Status.SourceNodeUUID != ""
}

// targetRefusedByBackend reports whether the control plane refused this
// target itself when the migration was created -- "Cannot migrate to node X:
// ..." (X is the fallback source, is the volume's own node, cannot host it).
// No retry against the same node can succeed, so it burns the target at once
// even though the migration never engaged it.
func targetRefusedByBackend(vm *simplyblockv1alpha1.VolumeMigration) bool {
	target := vm.Spec.TargetNodeUUID
	return target != "" && strings.Contains(vm.Status.ErrorMessage, "Cannot migrate to node "+target)
}

// markFailureCounted records that the failed CR with uid has been counted for
// pvName, and reports whether it already had been. An empty uid (an object
// that never went through the API server) is never deduplicated.
func markFailureCounted(ops *simplyblockv1alpha1.StorageNodeOps, pvName, uid string) bool {
	if uid == "" {
		return false
	}
	for i := range ops.Status.DrainTargetsTried {
		if ops.Status.DrainTargetsTried[i].PVName != pvName {
			continue
		}
		if ops.Status.DrainTargetsTried[i].CountedFailure == uid {
			return true
		}
		ops.Status.DrainTargetsTried[i].CountedFailure = uid
		return false
	}
	ops.Status.DrainTargetsTried = append(ops.Status.DrainTargetsTried,
		simplyblockv1alpha1.VolumeDrainTargets{PVName: pvName, CountedFailure: uid})
	return false
}

// recordDrainTargetTried marks target as exhausted for pvName. Returns true if
// this changed the status, so the caller only writes when there is something
// new -- a reconcile that re-observes the same failed CR must not keep patching.
func recordDrainTargetTried(ops *simplyblockv1alpha1.StorageNodeOps, pvName, target string) bool {
	if pvName == "" || target == "" {
		return false
	}
	for i := range ops.Status.DrainTargetsTried {
		if ops.Status.DrainTargetsTried[i].PVName != pvName {
			continue
		}
		if slices.Contains(ops.Status.DrainTargetsTried[i].Targets, target) {
			return false
		}
		ops.Status.DrainTargetsTried[i].Targets = append(
			ops.Status.DrainTargetsTried[i].Targets, target)
		return true
	}
	ops.Status.DrainTargetsTried = append(ops.Status.DrainTargetsTried,
		simplyblockv1alpha1.VolumeDrainTargets{PVName: pvName, Targets: []string{target}})
	return true
}

// drainTargetsTriedFor returns the targets already exhausted for pvName.
func drainTargetsTriedFor(ops *simplyblockv1alpha1.StorageNodeOps, pvName string) []string {
	for i := range ops.Status.DrainTargetsTried {
		if ops.Status.DrainTargetsTried[i].PVName == pvName {
			return ops.Status.DrainTargetsTried[i].Targets
		}
	}
	return nil
}

func (r *StorageNodeOpsReconciler) hasMissingVolumeMigrationsOps(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID, nodeUUID string,
	ops *simplyblockv1alpha1.StorageNodeOps,
	existingVMNames map[string]struct{},
	existingItems []simplyblockv1alpha1.VolumeMigration,
) bool {
	vols, err := listNodeVolumes(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil {
		return false
	}
	sf, err := r.resolveOpsSystemVolumeFilter(ops)
	if err != nil {
		return false
	}
	pvm, _, _, pvByVol, _, err := matchVolumesToPVs(ctx, r.Client, vols, sf)
	if err != nil {
		return false
	}
	// A PV is covered by the CR of its subsystem, which its canonical PV
	// carries -- see drainSubsystemGroups.
	canonicalByPV, _ := drainSubsystemGroups(vols, pvm, pvByVol)
	covered := drainCoveredPVs(existingItems)
	for _, volUUID := range pvm {
		if pvName, ok := pvByVol[volUUID]; ok {
			if _, done := covered[pvName]; done {
				continue
			}
			if _, exists := existingVMNames[drainMigrationName(nodeUUID, canonicalByPV[pvName])]; !exists {
				return true
			}
		}
	}
	return false
}

func (r *StorageNodeOpsReconciler) createMissingVolumeMigrationsOps(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterUUID string,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	existingItems []simplyblockv1alpha1.VolumeMigration,
	existingVMNames map[string]struct{},
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	nodeUUID := sn.Status.UUID

	volumes, err := listNodeVolumes(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil {
		log.Error(err, "drain: failed to list volumes for migration creation")
		return ctrl.Result{RequeueAfter: drainRequeueMigrateNew}, nil
	}

	sysFilter, err := r.resolveOpsSystemVolumeFilter(ops)
	if err != nil {
		return r.failOps(ctx, ops, "invalid systemVolumeFilterRegex: "+err.Error())
	}

	pvManaged, _, _, pvNameByVolumeUUID, pvcFetchFailed, err := matchVolumesToPVs(ctx, r.Client, volumes, sysFilter)
	if err != nil {
		log.Error(err, "drain: matchVolumesToPVs failed")
		return ctrl.Result{RequeueAfter: drainRequeueMigrateNew}, nil
	}
	if pvcFetchFailed {
		log.Info("drain: PVC fetch failed — retrying to avoid skipping volumes")
		return ctrl.Result{RequeueAfter: drainRequeueMigrateNew}, nil
	}

	if len(pvManaged) == 0 && len(existingItems) == 0 {
		return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseVerifying)
	}

	// One CR per subsystem: the control plane moves a subsystem whole, so the
	// PVs sharing one travel with its canonical PV's CR (drainSubsystemGroups).
	// Targets are chosen per subsystem for the same reason -- the members
	// cannot go to different nodes.
	_, membersByCanonical := drainSubsystemGroups(volumes, pvManaged, pvNameByVolumeUUID)
	covered := drainCoveredPVs(existingItems)
	pvNames := make([]string, 0, len(membersByCanonical))
	for canonical, members := range membersByCanonical {
		if _, exists := existingVMNames[drainMigrationName(nodeUUID, canonical)]; exists {
			continue
		}
		if anyCovered(members, covered) {
			continue
		}
		pvNames = append(pvNames, canonical)
	}
	sort.Strings(pvNames) // round-robin offsets follow list order; keep it stable
	if len(pvNames) == 0 {
		return ctrl.Result{RequeueAfter: drainRequeueMigrate}, nil
	}

	targetByPV, err := roundRobinTargetNodes(ctx, apiClient, clusterUUID, nodeUUID, pvNames,
		func(pv string) []string { return drainTargetsTriedFor(ops, pv) })
	if errors.Is(err, errTargetsExhausted) {
		// Every online peer has failed this volume. The bound on retries
		// exists so the drain can say so and stop; waiting here would be the
		// very "hand it back for ever" the bound was written to prevent.
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "DrainTargetsExhausted", "DrainTargetsExhausted",
			"drain cannot continue: %v", err)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "DrainTargetsExhausted", fmt.Sprintf("drain cannot continue: %v", err))
		return r.resumeAndFail(ctx, ops, sn, apiClient, clusterUUID, err.Error())
	}
	if err != nil {
		log.Error(err, "drain: no available target nodes for migration")
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "DrainNoMigrationTarget", "DrainNoMigrationTarget",
			"drain stalled: no online storage node available as migration target for node %s", nodeUUID)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "DrainNoMigrationTarget", fmt.Sprintf("drain stalled: no online storage node available as migration target for node %s", nodeUUID))
		return ctrl.Result{RequeueAfter: drainRequeueMigrateNew}, nil
	}

	createdVolumes := 0
	for _, pvName := range pvNames {
		migName := drainMigrationName(nodeUUID, pvName)
		members := membersByCanonical[pvName]
		vmig := &simplyblockv1alpha1.VolumeMigration{
			ObjectMeta: metav1.ObjectMeta{
				Name:      migName,
				Namespace: ops.Namespace,
				Labels:    map[string]string{"storage.simplyblock.io/drain-node": nodeUUID},
			},
			Spec: simplyblockv1alpha1.VolumeMigrationSpec{
				PVName:         pvName,
				TargetNodeUUID: targetByPV[pvName],
			},
		}
		if len(members) > 1 {
			vmig.Annotations = map[string]string{annoSubsystemMembers: strings.Join(members, ",")}
		}
		if err := controllerutil.SetControllerReference(ops, vmig, r.Scheme); err != nil {
			log.Error(err, "drain: failed to set controller reference", "name", migName)
			continue
		}
		if err := r.Create(ctx, vmig); err != nil {
			log.Error(err, "drain: failed to create VolumeMigration", "name", migName)
			continue
		}
		if len(members) > 1 {
			log.Info("drain: one VolumeMigration for a shared subsystem",
				"name", migName, "volumes", len(members), "members", members)
		}
		createdVolumes += len(members)
	}

	patch := client.MergeFrom(ops.DeepCopy())
	ops.Status.VolumesPending = createdVolumes
	ops.Status.VolumesMigrated = 0
	ops.Status.Message = fmt.Sprintf("Migrating: 0 of %d volumes migrated", createdVolumes)
	_ = r.Status().Patch(ctx, ops, patch)
	return ctrl.Result{RequeueAfter: drainRequeueMigrateNew}, nil
}

func (r *StorageNodeOpsReconciler) drainVerify(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	nodeUUID := sn.Status.UUID

	pools, volumes, err := fetchPoolVolumes(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil {
		log.Error(err, "drain: failed to list volumes during verification")
		return ctrl.Result{RequeueAfter: drainRequeueVerify}, nil
	}

	sysFilter, err := r.resolveOpsSystemVolumeFilter(ops)
	if err != nil {
		return r.failOps(ctx, ops, "invalid systemVolumeFilterRegex: "+err.Error())
	}

	var nonSystem, systemVols []string
	for _, vol := range volumes {
		if sysFilter.MatchString(vol.Name) {
			systemVols = append(systemVols, vol.UUID)
		} else {
			nonSystem = append(nonSystem, vol.UUID)
		}
	}

	if len(nonSystem) > 0 {
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "DrainVerifyPending", "DrainVerifyPending",
			"node %s still has %d non-system volume(s) after migration; waiting for backend to confirm empty",
			nodeUUID, len(nonSystem))
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "DrainVerifyPending", fmt.Sprintf("node %s still has %d non-system volume(s) after migration; waiting for backend to confirm empty", nodeUUID, len(nonSystem)))
		return ctrl.Result{RequeueAfter: drainRequeueVerify}, nil
	}

	if len(systemVols) > 0 {
		poolByVol := make(map[string]string)
		for _, pool := range pools {
			vols, err := apiClient.GetPoolVolumes(ctx, clusterUUID, pool.UUID)
			if err != nil {
				continue
			}
			for _, v := range vols {
				poolByVol[v.UUID] = pool.UUID
			}
		}
		for _, volUUID := range systemVols {
			poolUUID, ok := poolByVol[volUUID]
			if !ok {
				continue
			}
			endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-pools/%s/volumes/%s/",
				clusterUUID, poolUUID, volUUID)
			_, delStatus, delErr := apiClient.Do(ctx, http.MethodDelete, endpoint, nil)
			delClass := webapi.ClassifyError(delErr, delStatus)
			switch {
			case delErr == nil && (delStatus == http.StatusOK || delStatus == http.StatusNoContent || delStatus == http.StatusNotFound):
				log.Info("drain: deleted system volume", "volUUID", volUUID)
			case delClass.Retryable:
				log.Error(delErr, "drain: transient error deleting system volume, retrying", "volUUID", volUUID)
			default:
				return r.resumeAndFail(ctx, ops, sn, apiClient, clusterUUID,
					fmt.Sprintf("system volume %s delete rejected by backend (status %d)", volUUID, delStatus))
			}
		}
		return ctrl.Result{RequeueAfter: drainRequeueVerify}, nil
	}

	// The removal's second step closes on the control plane's own check that
	// the node hosts nothing any more -- volumes and snapshots alike -- before
	// the DELETE dismantles it.
	drained, err := verifyNodeDrained(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil {
		log.Error(err, "drain: could not verify the node is drained, retrying")
		return ctrl.Result{RequeueAfter: drainRequeueVerify}, nil
	}
	if !drained.Drained {
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.Message = fmt.Sprintf("Verifying: node still hosts %d volume(s) and %d snapshot(s)",
			len(drained.Lvols), len(drained.Snapshots))
		_ = r.Status().Patch(ctx, ops, patch)
		return ctrl.Result{RequeueAfter: drainRequeueVerify}, nil
	}

	return r.advanceSubPhase(ctx, ops, simplyblockv1alpha1.StorageNodeOpsSubPhaseRemoving)
}

// drainVerification is the control plane's answer to verify-drained.
type drainVerification struct {
	Drained   bool     `json:"drained"`
	Lvols     []string `json:"lvols"`
	Snapshots []string `json:"snapshots"`
}

// verifyNodeDrained asks the control plane whether the node still hosts a
// volume or a snapshot.
func verifyNodeDrained(ctx context.Context, apiClient *webapi.Client, clusterUUID, nodeUUID string) (drainVerification, error) {
	var v drainVerification
	endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/verify-drained", clusterUUID, nodeUUID)
	body, status, err := apiClient.Do(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return v, err
	}
	if status >= 300 {
		return v, fmt.Errorf("verify-drained returned status %d", status)
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return v, fmt.Errorf("decoding verify-drained: %w", err)
	}
	return v, nil
}

func (r *StorageNodeOpsReconciler) drainRemove(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	clusterUUID string,
	apiClient *webapi.Client,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	nodeUUID := sn.Status.UUID

	// The DELETE queues the removal; it does not perform it. The control plane
	// then runs its own phases -- in_removal, its replicas torn down, the
	// roles it hosted reallocated, its devices dismantled -- and the node reads
	// "removed" only at the end, or "removed_failed" once it has given up.
	// Succeeding on the 204 reported the node removed while it was still at
	// the first of those, and hid a removal that never finished behind a
	// Succeeded op (2026-09-26). So the DELETE is sent once, and the op then
	// follows the node to its terminal status.
	if !ops.Status.RemoveTriggered {
		endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s?force_remove=false",
			clusterUUID, nodeUUID)
		_, status, err := apiClient.Do(ctx, http.MethodDelete, endpoint, nil)

		switch {
		case err == nil && (status == http.StatusOK || status == http.StatusNoContent || status == http.StatusNotFound):
			patch := client.MergeFrom(ops.DeepCopy())
			ops.Status.RemoveTriggered = true
			ops.Status.Message = "removal queued; waiting for the node to be removed"
			_ = r.Status().Patch(ctx, ops, patch)
			r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, "NodeRemovalQueued", "NodeRemovalQueued",
				"removal of storage node %s accepted by the control plane", nodeUUID)
			return ctrl.Result{RequeueAfter: drainRequeueImmediate}, nil
		case webapi.ClassifyError(err, status).Retryable:
			log.Error(err, "drain: transient error on node DELETE, retrying", "status", status)
			return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
		}

		// A 400 is the control plane's answer to every refused removal, the
		// final ones and the passing ones alike: "cluster is not active",
		// "cluster is rebalancing", "task found" come back exactly like a
		// removal that can never succeed, and the body carries no reason
		// (the endpoint maps remove_storage_node's False to a bare 400). So a
		// removal issued while the cluster was still settling from the
		// volume migrations was failed outright -- on a stopped node, with
		// nothing to resume. The cluster's own state tells the two apart:
		// while it is not active or is rebalancing, the refusal is the
		// passing kind, and the op waits for it exactly as the other drain
		// steps do; refused with the cluster active, it is final.
		if status == http.StatusBadRequest {
			if res, paused := r.clusterPauseCheck(ctx, ops, apiClient); paused {
				log.Info("drain: node DELETE refused while the cluster is not ready; retrying", "status", status)
				return res, nil
			}
		}

		// The DELETE was refused before anything was dismantled. A node that
		// is still up can be handed back; one the drain has already stopped
		// cannot be resumed -- the resume itself fails, and retrying it
		// forever is how a refused DELETE turned into an op that never ended.
		// resumeAndFail itself declines to resume a node the drain has
		// already stopped, and fails the op outright instead.
		return r.resumeAndFail(ctx, ops, sn, apiClient, clusterUUID,
			fmt.Sprintf("DELETE node returned status %d", status))
	}

	current, code, err := getNodeBackendStatusWithCode(ctx, apiClient, clusterUUID, nodeUUID)
	if err != nil && code != http.StatusNotFound {
		log.Error(err, "drain: could not read the node while waiting for its removal, retrying")
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
	}

	switch {
	case code == http.StatusNotFound, current == utils.NodeStatusRemoved:
		r.Recorder.Eventf(ops, nil, corev1.EventTypeNormal, "NodeRemoved", "NodeRemoved",
			"storage node %s removed successfully", nodeUUID)
		r.emitOnStorageNode(ctx, ops, corev1.EventTypeNormal, "NodeRemoved", fmt.Sprintf("storage node %s removed successfully", nodeUUID))
		return r.succeedOps(ctx, ops, sn)
	case current == nodeStatusRemovedFailed:
		return r.failOps(ctx, ops, fmt.Sprintf("the control plane gave up removing node %s (removed_failed)", nodeUUID))
	}

	patch := client.MergeFrom(ops.DeepCopy())
	ops.Status.Message = fmt.Sprintf("removal in progress: node is %s", current)
	_ = r.Status().Patch(ctx, ops, patch)
	return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
}

// The statuses the control plane stamps on a node during a removal, as its
// API reports them: pending_removal -> migrating_devices -> migrating_lvols ->
// in_removal -> removed, or removed_failed once it has given up. The operator
// can re-drive a removed_failed node, so an op that reaches it fails rather
// than waits. "removed" itself is utils.NodeStatusRemoved.
const (
	nodeStatusMigratingDevices = "migrating_devices"
	nodeStatusMigratingLvols   = "migrating_lvols"
	nodeStatusInRemoval        = "in_removal"
	nodeStatusRemovedFailed    = "removed_failed"
	nodeStatusPendingRemoval   = "pending_removal"
)

// isNodeInRemoval reports whether a node is in the part of a removal that has
// already shut it down: migrating_devices through removed_failed. Such a node
// belongs to the removal until it is removed; a bulk restart or a worker drain
// must leave it alone. A shutdown of it would write in_shutdown over the
// removal status, and a restart would bring it back into service mid-removal
// (the control plane now refuses both, but the operator should not ask).
// pending_removal is not in the set: the node is still up then, and the
// removal's own shutdown has not run yet.
func isNodeInRemoval(status string) bool {
	switch status {
	case nodeStatusMigratingDevices, nodeStatusMigratingLvols, nodeStatusInRemoval,
		utils.NodeStatusRemoved, nodeStatusRemovedFailed:
		return true
	}
	return false
}

func (r *StorageNodeOpsReconciler) resumeAndFail(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
	apiClient *webapi.Client,
	clusterUUID, reason string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	nodeUUID := sn.Status.UUID

	// Resume only makes sense for a node that is still up. Once the drain has
	// stopped it (ShuttingDown and everything after), /resume fails -- there
	// is no SPDK to resume -- and that failure is a 500 the client classifies
	// as retryable, so the op requeued on "resume pending" for ever. Every
	// step after the shutdown ends up here on failure (a device that would
	// not rebuild, a system volume the backend refused to delete, a refused
	// DELETE), which is why the rule lives here rather than at each caller.
	if current, _, err := getNodeBackendStatusWithCode(ctx, apiClient, clusterUUID, nodeUUID); err == nil && isNodeStopped(current) {
		return r.failOps(ctx, ops, reason+" (node already stopped; not resuming)")
	} else if err == nil && current == nodeStatusPendingRemoval {
		// The removal was triggered (prepare-removal): there is no way back
		// from pending_removal. The node stays in the removal, to be driven
		// again, not resumed into service.
		return r.failOps(ctx, ops, reason+" (removal already triggered; not resuming)")
	}

	resumeEndpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s/resume", clusterUUID, nodeUUID)
	_, resumeStatus, resumeErr := apiClient.Do(ctx, http.MethodPost, resumeEndpoint, nil)
	resumeClass := webapi.ClassifyError(resumeErr, resumeStatus)
	if resumeClass.Retryable {
		log.Error(resumeErr, "drain: transient error resuming node, will retry", "status", resumeStatus)
		patch := client.MergeFrom(ops.DeepCopy())
		ops.Status.Message = fmt.Sprintf("resume pending after failure: %s", reason)
		_ = r.Status().Patch(ctx, ops, patch)
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, nil
	}
	r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "NodeResumed", "NodeResumed",
		"drain failed, attempted resume of node %s: %s", nodeUUID, reason)
	r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "NodeResumed", fmt.Sprintf("drain failed, attempted resume of node %s: %s", nodeUUID, reason))
	return r.failOps(ctx, ops, reason)
}

// clusterPauseCheck returns (requeue, true) if the cluster is not ready for drain operations.
func (r *StorageNodeOpsReconciler) clusterPauseCheck(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	apiClient *webapi.Client,
) (ctrl.Result, bool) {
	log := logf.FromContext(ctx)

	// Resolve the StorageNode to get the namespace and cluster name.
	var sn simplyblockv1alpha1.StorageNode
	if err := r.Get(ctx, types.NamespacedName{Name: ops.Spec.StorageNodeRef, Namespace: ops.Namespace}, &sn); err != nil {
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, false
	}
	var sns simplyblockv1alpha1.StorageNodeSet
	if err := r.Get(ctx, types.NamespacedName{Name: sn.Spec.StorageNodeSetRef, Namespace: sn.Namespace}, &sns); err != nil {
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, false
	}

	clusterCR, err := utils.ResolveClusterCR(ctx, r.Client, ops.Namespace, sns.Spec.ClusterName)
	if err != nil {
		log.Error(err, "drain: could not resolve cluster CR")
		return ctrl.Result{RequeueAfter: drainRequeueSuspend}, false
	}

	reason := drainPauseReason(clusterCR.Status.Status, r.clusterFlags(ctx, apiClient, clusterCR))

	if reason == "" {
		return ctrl.Result{}, false
	}

	patch := client.MergeFrom(ops.DeepCopy())
	ops.Status.Message = "drain paused: " + reason
	_ = r.Status().Patch(ctx, ops, patch)
	r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, "DrainPaused", "DrainPaused",
		"drain paused: %s — will resume when cluster is active", reason)
	r.emitOnStorageNode(ctx, ops, corev1.EventTypeWarning, "DrainPaused", fmt.Sprintf("drain paused: %s — will resume when cluster is active", reason))
	log.Info("drain: pausing — cluster not ready", "reason", reason)
	return ctrl.Result{RequeueAfter: 60 * time.Second}, true
}

// drainClusterFlags is what the drain reads about the cluster beside its
// status.
type drainClusterFlags struct {
	// Status is the control plane's own status when it could be read, else
	// the CR's mirror of it.
	Status string
	// DataRebalancing: the cluster is moving data by itself. A drain migrates
	// the node's volumes, and is_re_balancing -- mirrored into
	// status.rebalancing -- counts those migrations too, so the drain paused on
	// its own work for the whole of every removal (2026-09-29).
	// is_data_rebalancing leaves them out.
	DataRebalancing bool
	// DegradedByRemoval: the status is degraded only because of the node
	// being removed.
	DegradedByRemoval bool
}

// clusterFlags reads the cluster's status and flags from the API, falling back
// to the CR's mirror when the API cannot be asked or does not report them.
func (r *StorageNodeOpsReconciler) clusterFlags(
	ctx context.Context,
	apiClient *webapi.Client,
	clusterCR *simplyblockv1alpha1.StorageCluster,
) drainClusterFlags {
	flags := drainClusterFlags{
		Status:          clusterCR.Status.Status,
		DataRebalancing: clusterCR.Status.Rebalancing != nil && *clusterCR.Status.Rebalancing,
	}
	if apiClient == nil || clusterCR.Status.UUID == "" {
		return flags
	}
	body, status, err := apiClient.Do(ctx, http.MethodGet,
		fmt.Sprintf("/api/v2/clusters/%s", clusterCR.Status.UUID), nil)
	if err != nil || status >= 300 {
		return flags
	}
	resp, err := webapi.ParseClusterResponse(body)
	if err != nil {
		return flags
	}
	if resp.Status != "" {
		flags.Status = resp.Status
	}
	if resp.DataRebalancing != nil {
		flags.DataRebalancing = *resp.DataRebalancing
	}
	flags.DegradedByRemoval = resp.IsDegradedByRemoval()
	return flags
}

// drainPauseReason says why a drain must wait, or "" when it may go on.
//
// It waits for a cluster that is not active -- except one that is degraded
// only because of the node being removed: that degraded state lasts until the
// node's data is rebuilt, and the drain is what rebuilds it, so waiting for it
// to clear would wait for ever (a k=1 cluster did exactly that). Shrinking, the
// removal's own flag, is never a reason to wait.
func drainPauseReason(status string, flags drainClusterFlags) string {
	if flags.Status != "" {
		status = flags.Status
	}
	switch {
	case status == "" || status == utils.ClusterStatusActive:
	case status == utils.ClusterStatusDegraded && flags.DegradedByRemoval:
	default:
		return fmt.Sprintf("cluster status is %q (not active)", status)
	}
	if flags.DataRebalancing {
		return "cluster is rebalancing"
	}
	return ""
}

// advanceSubPhase patches ops.status.subPhase and requeues immediately.
func (r *StorageNodeOpsReconciler) advanceSubPhase(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	next simplyblockv1alpha1.StorageNodeOpsSubPhase,
) (ctrl.Result, error) {
	patch := client.MergeFrom(ops.DeepCopy())
	ops.Status.SubPhase = next
	ops.Status.Triggered = false
	ops.Status.Message = fmt.Sprintf("entering phase %s", next)
	if err := r.Status().Patch(ctx, ops, patch); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: drainRequeueImmediate}, nil
}

// succeedOps marks the ops as Succeeded and releases the lock on the StorageNode.
func (r *StorageNodeOpsReconciler) succeedOps(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	sn *simplyblockv1alpha1.StorageNode,
) (ctrl.Result, error) {
	now := metav1.Now()
	patch := client.MergeFrom(ops.DeepCopy())
	ops.Status.Phase = simplyblockv1alpha1.StorageNodeOpsPhaseSucceeded
	ops.Status.SubPhase = ""
	// Message is progress commentary for a running op -- the last step's pause
	// or wait. Left in place it outlived the op: a Succeeded drain kept
	// reporting "drain paused: cluster status is in_shrink" (2026-09-26).
	// failOps writes the reason; success has nothing to add to the phase.
	ops.Status.Message = ""
	ops.Status.CompletedAt = &now
	if err := r.Status().Patch(ctx, ops, patch); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.releaseLock(ctx, sn, ops.Name)
}

// failOps marks the ops as Failed with the given reason and releases the lock.
func (r *StorageNodeOpsReconciler) failOps(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	reason string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Error(nil, "ops failed", "ops", ops.Name, "reason", reason)
	r.Recorder.Eventf(ops, nil, "Warning", "OpsFailed", "OpsFailed", "%s", reason)
	r.emitOnStorageNode(ctx, ops, "Warning", "OpsFailed", reason)

	now := metav1.Now()
	patch := client.MergeFrom(ops.DeepCopy())
	ops.Status.Phase = simplyblockv1alpha1.StorageNodeOpsPhaseFailed
	ops.Status.SubPhase = ""
	ops.Status.Message = reason
	ops.Status.CompletedAt = &now
	if err := r.Status().Patch(ctx, ops, patch); err != nil {
		return ctrl.Result{}, err
	}

	var sn simplyblockv1alpha1.StorageNode
	if err := r.Get(ctx, types.NamespacedName{
		Name:      ops.Spec.StorageNodeRef,
		Namespace: ops.Namespace,
	}, &sn); err == nil {
		_ = r.releaseLock(ctx, &sn, ops.Name)
	}
	return ctrl.Result{}, nil
}

// emitOnStorageNode emits an event on the StorageNode that this ops targets,
// mirroring events that are also emitted on the StorageNodeOps CR itself.
func (r *StorageNodeOpsReconciler) emitOnStorageNode(
	ctx context.Context,
	ops *simplyblockv1alpha1.StorageNodeOps,
	eventType, reason, message string,
) {
	var sn simplyblockv1alpha1.StorageNode
	if err := r.Get(ctx, types.NamespacedName{Name: ops.Spec.StorageNodeRef, Namespace: ops.Namespace}, &sn); err != nil {
		return
	}
	r.Recorder.Eventf(&sn, nil, eventType, reason, reason, "%s", message)
}

// releaseLock clears StorageNode.status.activeOpsRef if it still points to opsName.
func (r *StorageNodeOpsReconciler) releaseLock(
	ctx context.Context,
	sn *simplyblockv1alpha1.StorageNode,
	opsName string,
) error {
	if sn.Status.ActiveOpsRef != opsName {
		return nil
	}
	patch := client.MergeFrom(sn.DeepCopy())
	sn.Status.ActiveOpsRef = ""
	return r.Status().Patch(ctx, sn, patch)
}

// resolveOpsSystemVolumeFilter compiles the system volume filter regex from the ops,
// falling back to the default pattern.
func (r *StorageNodeOpsReconciler) resolveOpsSystemVolumeFilter(
	ops *simplyblockv1alpha1.StorageNodeOps,
) (*regexp.Regexp, error) {
	pattern := simplyblockv1alpha1.DefaultSystemVolumeFilterRegex
	if ops.Spec.Drain != nil && ops.Spec.Drain.SystemVolumeFilterRegex != nil {
		pattern = *ops.Spec.Drain.SystemVolumeFilterRegex
	}
	return regexp.Compile(pattern)
}

// storageNodeToOpsRequests maps a StorageNode change to any pending
// StorageNodeOps that targets it, so ops waiting on lock acquisition requeue
// immediately when activeOpsRef is cleared rather than waiting for the poll timer.
func (r *StorageNodeOpsReconciler) storageNodeToOpsRequests(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	var opsList simplyblockv1alpha1.StorageNodeOpsList
	if err := r.List(ctx, &opsList,
		client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{"spec.storageNodeRef": obj.GetName()},
	); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(opsList.Items))
	for _, ops := range opsList.Items {
		if ops.Status.Phase == simplyblockv1alpha1.StorageNodeOpsPhasePending ||
			ops.Status.Phase == "" {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
				Name:      ops.Name,
				Namespace: ops.Namespace,
			}})
		}
	}
	return reqs
}

// SetupWithManager registers the StorageNodeOpsReconciler with the controller manager.
func (r *StorageNodeOpsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Index StorageNodeOps by their target StorageNode for efficient watch lookups.
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&simplyblockv1alpha1.StorageNodeOps{},
		"spec.storageNodeRef",
		func(obj client.Object) []string {
			ops := obj.(*simplyblockv1alpha1.StorageNodeOps)
			return []string{ops.Spec.StorageNodeRef}
		},
	); err != nil {
		return err
	}

	// Uncached reader for the migrate DNS gate (endpointSliceHasWorker).
	r.apiReader = mgr.GetAPIReader()

	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha1.StorageNodeOps{}).
		Named("storagenodeops").
		Watches(
			&simplyblockv1alpha1.StorageNode{},
			handler.EnqueueRequestsFromMapFunc(r.storageNodeToOpsRequests),
		).
		Owns(&simplyblockv1alpha1.VolumeMigration{}).
		Complete(r)
}
