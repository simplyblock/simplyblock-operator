// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Migrate action: relocating a node onto another worker.
//
// A migration moves a storage node to a different worker host without draining
// it. The node keeps its backend UUID, its partitions, and its logical-volume
// assignments, and what changes is the machine the SPDK process runs on. It is
// therefore not a removal followed by an add, and no volume migration is created.
//
//	Preparing ──► Relocating ──► AwaitingNode ──► Promoting
//
// The mechanism is a control-plane restart pointed at a different node_address,
// which is the same primitive a host maintenance uses aimed somewhere else.
//
// Relocating and AwaitingNode are two steps because one would race. The restart is
// asynchronous, so a node still reporting online immediately after the call may be
// reporting the state from before it. This is the one place in the design where a
// step's completion condition is a negative predicate, and it is worth naming as a
// weakness: a stream that coalesces can deliver online before and online after
// without ever delivering what is in between, so the departure can be missed. What
// makes it tolerable is that Promoting re-reads the node before issuing, so a
// promote that would race is refused there. §16 Q4 is the control-plane request
// that would make the observation positive instead.
//
// design-storagenode.md §9 is the specification.

package node

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/pci"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/deviceclaim"
)

// performMigrateStep runs one step of the relocation.
func (r *StorageNodeOpsReconciler) performMigrateStep(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, current step,
) (bool, error) {
	target := ops.Spec.MigrateParams().TargetWorkerNode
	if target == "" {
		return false, fatalf("spec.migrate.targetWorkerNode is empty; there is nowhere to relocate to")
	}

	node, err := r.node(ctx, ops)
	if err != nil {
		return false, err
	}
	if node.Spec.WorkerNode == target && current == stepPreparing {
		// The node is already where the operation would move it, which is what a
		// re-run of a finished migration looks like. There is nothing to prepare
		// and nothing to relocate, and saying so beats issuing a restart that
		// moves a node onto the host it is on.
		return true, nil
	}

	clusterID, nodeID, err := r.target(ctx, ops)
	if err != nil {
		return false, err
	}

	switch current {
	case stepPreparing:
		return r.migratePrepare(ctx, ops, node, target)
	case stepRelocating:
		return r.migrateRelocate(ctx, ops, node, target, clusterID, nodeID)
	case stepAwaitingNode:
		return r.migrateAwaitNode(ctx, clusterID, nodeID)
	case stepPromoting:
		return r.migratePromote(ctx, ops, node, target, clusterID, nodeID)
	default:
		return false, fatalf("step %s does not belong to the Migrate action", current)
	}
}

// migratePrepare puts the target host into the storage plane and holds until the
// control plane will be able to resolve it.
//
// It blocks on DNS, not on readiness. The control plane resolves node_address
// itself, and a name that does not resolve makes the restart fail inside the
// control plane, whose response is to reset the node to offline. Pod readiness
// happens before the EndpointSlice is published, so waiting on readiness alone
// leaves a window in which the restart is issued against a name that does not yet
// exist (§9).
func (r *StorageNodeOpsReconciler) migratePrepare(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	node *simplyblockv1alpha2.StorageNode,
	target string,
) (bool, error) {
	var worker corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: target}, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fatalf("target worker %s is not a node of this Kubernetes cluster", target)
		}
		return false, fmt.Errorf("read target worker %s: %w", target, err)
	}
	if !workerReady(&worker) {
		return false, fatalf("target worker %s is not Ready", target)
	}

	// The devices the migration brings onto the target are asked about again,
	// here, where the migration can still stop: past Promoting it has no abort
	// edge. Preparing is re-entered until the target's pod is ready, so from the
	// second pass on this runs after CloneWorkerConfig and LabelWorker below. A
	// refusal then does not undo them; the message says so.
	cluster, err := deviceclaim.ClusterOf(ctx, r.claimReader(), node)
	if err != nil {
		return false, err
	}
	claim := deviceclaim.Of(&node.Spec.Config, cluster).With(addedDevices(ops)...)
	if err := r.refuseClaimedDevices(ctx, node, target, claim,
		"migrating node "+node.Name+" brings devices",
		"The migration stops before the node moves. If an earlier pass of this migration "+
			"already set worker "+target+" up, the worker keeps the storage-plane label and the "+
			"configuration entry that pass gave it"); err != nil {
		return false, err
	}

	// The target's per-node configuration is written before it is labeled, so the
	// entry exists by the time the pod's init container sources it. Any drives
	// spec.migrate.newSsdPcie names are merged into the cloned allow list, so the
	// target host binds them on start and they survive a later rebuild (§3.2).
	err = r.Workload.CloneWorkerConfig(ctx, node.Namespace, node.Spec.ClusterRef,
		node.Spec.WorkerNode, target, addedDevices(ops))
	if err != nil {
		return false, fmt.Errorf("clone the node's configuration onto worker %s: %w", target, err)
	}

	if err := r.Workload.LabelWorker(ctx, node.Namespace, node.Spec.ClusterRef, target); err != nil {
		return false, fmt.Errorf("label worker %s into the storage plane: %w", target, err)
	}

	ready, err := r.Workload.PodReady(ctx, node.Namespace, node.Spec.ClusterRef, target)
	if err != nil {
		return false, err
	}
	if !ready {
		return false, nil
	}

	// The EndpointSlice is read through an uncached reader. A stale informer cache
	// can miss a freshly published endpoint, and the consequence is a migration
	// that waits on DNS forever while the name has in fact resolved for minutes
	// (§5.4).
	return r.Workload.PublishedInDNS(ctx, node.Namespace, node.Spec.ClusterRef, target)
}

// migrateRelocate issues the restart pointed at the target and completes when the
// node has left online, which is the observation that the restart has actually
// started.
//
// The restart is forced by default. A migration relocates a node that is still
// online, and the control plane rejects a non-forced restart of a node that is not
// already offline. spec.force is honored when it is set explicitly, which is the
// one place a default of true is the right one (§9).
func (r *StorageNodeOpsReconciler) migrateRelocate(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	node *simplyblockv1alpha2.StorageNode,
	target, clusterID, nodeID string,
) (bool, error) {
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil {
		return false, err
	}
	if reading.Status != nodeStatusOnline {
		return true, nil
	}

	force := true
	if ops.Spec.Force != nil {
		force = *ops.Spec.Force
	}
	params := RestartParams{
		NodeAddress:    r.Workload.NodeAddress(ctx, node.Namespace, node.Spec.ClusterRef, target),
		Force:          force,
		ReattachVolume: boolValue(ops.Spec.ReattachVolume),
		NewSsdPcie:     addedDevices(ops),
		// The node comes up on the target on its desired images, which is the
		// restart that puts it there.
		SpdkImage:      node.Status.DesiredSpdkImage,
		SpdkProxyImage: node.Status.DesiredSpdkProxyImage,
	}
	_, err = r.once(ctx, ops, func() error {
		if err := r.API.RestartNode(ctx, clusterID, nodeID, params); err != nil {
			return fmt.Errorf("relocate node %s onto worker %s: %w",
				ops.Spec.NodeRef, target, err)
		}
		return nil
	})
	return false, err
}

// migrateAwaitNode waits for the node to be online again, on the host it was
// relocated onto. It performs nothing: the restart is running and this step is the
// half of the pair that observes it finish.
func (r *StorageNodeOpsReconciler) migrateAwaitNode(
	ctx context.Context, clusterID, nodeID string,
) (bool, error) {
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil {
		return false, err
	}
	return reading.Status == nodeStatusOnline, nil
}

// migratePromote activates the relocated node and then re-points the Kubernetes
// view of where it runs.
//
// The promote is the step with no way back: it activates the target host's
// devices, fails and migrates the origin host's, starts a rebalance, and re-homes
// the logical volumes. The graph declares no edge from Promoting to an aborted
// state for that reason.
//
// The topology re-point happens after the promote and never before. Doing it first
// would leave the Kubernetes view describing a relocation the control plane had
// not performed.
func (r *StorageNodeOpsReconciler) migratePromote(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	node *simplyblockv1alpha2.StorageNode,
	target, clusterID, nodeID string,
) (bool, error) {
	// The promote is separately guarded, which is what makes the negative
	// predicate in Relocating tolerable: a node that is not online has not
	// finished its restart, and promoting into an in-flight one leaves the
	// relocated devices stuck in `new` (§9).
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil {
		return false, err
	}
	if reading.Status != nodeStatusOnline {
		return false, nil
	}

	// A node whose object already names the target has been promoted by an
	// earlier pass: the re-point below is the last thing this step does, so its
	// presence is the record that the promote landed.
	//
	// The promote and the re-point are one claimed call, so a pass reading the
	// node and the step from before them promotes nothing.
	if node.Spec.WorkerNode != target {
		claimed, err := r.once(ctx, ops, func() error {
			if err := r.API.Promote(ctx, clusterID, nodeID); err != nil {
				return fmt.Errorf("promote node %s on worker %s: %w",
					ops.Spec.NodeRef, target, err)
			}
			return r.repointTopology(ctx, node, target, addedDevices(ops))
		})
		if err != nil || !claimed {
			return false, err
		}
	}

	// The source worker keeps its storage-plane labels while any other node still
	// runs there, and loses them when none does. Removing them from a worker that
	// still hosts a node would unschedule it. The node goes in as this pass holds
	// it, re-pointed, because the release must not learn where it is from a cache
	// that may predate the re-point.
	err = r.Workload.ReleaseWorker(ctx, node.Namespace, node.Spec.ClusterRef, node)
	return err == nil, err
}

// repointTopology moves the Kubernetes half of the relocation: the node's worker,
// the drives the migration bound on the target, and the storage-plane labels that
// follow the worker.
//
// The device-list merge is why spec.config.deviceNames is guarded by the webhook
// rather than by an immutability marker: this is the one legitimate writer of it,
// and the addresses have to survive a later rebuild of the node (§3.2).
func (r *StorageNodeOpsReconciler) repointTopology(
	ctx context.Context,
	node *simplyblockv1alpha2.StorageNode,
	target string,
	newSsdPcie []string,
) error {
	cluster, err := deviceclaim.ClusterOf(ctx, r.Client, node)
	if err != nil {
		return err
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Spec.WorkerNode = target
	listDevices(&node.Spec.Config, cluster, newSsdPcie)
	if err := r.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("re-point node %s onto worker %s: %w", node.Name, target, err)
	}
	return r.Workload.LabelWorker(ctx, node.Namespace, node.Spec.ClusterRef, target)
}

// addedDevices is the devices the operation adds to its node, spelled the way
// they are sent and listed: an address in lower case, the spelling the control
// plane and the host compare by, so 0000:3B:00.0 and 0000:3b:00.0 are one
// device everywhere. A device path is case-sensitive and kept as written.
func addedDevices(ops *simplyblockv1alpha2.StorageNodeOps) []string {
	var devices []string
	switch ops.Spec.Action {
	case simplyblockv1alpha2.StorageNodeOpsActionMigrate:
		devices = ops.Spec.MigrateParams().NewSsdPcie
	case simplyblockv1alpha2.StorageNodeOpsActionRestart:
		devices = ops.Spec.RestartParams().NewSsdPcie
	}
	if len(devices) == 0 {
		return nil
	}
	canonical := make([]string, 0, len(devices))
	for _, device := range devices {
		canonical = append(canonical, deviceSpelling(device))
	}
	return canonical
}

// deviceSpelling is a device name as lists carry it: an address in lower case,
// anything else as written.
func deviceSpelling(device string) string {
	if address, err := pci.ParseAddress(device); err == nil {
		return address
	}
	return device
}

// listNodeDevices adds the devices a restart added to spec.config.deviceNames
// of the node and of every other node of its cluster on its worker. It is the
// restart's half of what repointTopology does for a migration, and like it the
// operator is the list's one legitimate writer.
//
// The other nodes are there because a worker has one entry in the per-node
// configuration, which the host splits among the worker's nodes and which is
// rendered from any one of them. A device on one node's list alone reaches the
// host or not depending on which node that is. A node of another cluster has
// its own configuration and is left alone.
//
// A device a list already carries writes nothing, so a re-entered step is
// harmless. Each patch carries the version it read, so a concurrent writer of
// the list (a migration folding its allow list) is retried over rather than
// overwritten.
func (r *StorageNodeOpsReconciler) listNodeDevices(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, devices []string,
) error {
	if len(devices) == 0 {
		return nil
	}
	node, err := r.node(ctx, ops)
	if err != nil {
		return fmt.Errorf("read node %s to list the devices its restart adds: %w", ops.Spec.NodeRef, err)
	}
	// The peers are of the node's cluster, so one reading serves them all.
	cluster, err := deviceclaim.ClusterOf(ctx, r.Client, node)
	if err != nil {
		return err
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(node.Namespace)); err != nil {
		return fmt.Errorf("list the nodes of worker %s: %w", node.Spec.WorkerNode, err)
	}
	for i := range nodes.Items {
		peer := &nodes.Items[i]
		if peer.Name != node.Name && (peer.Spec.ClusterRef != node.Spec.ClusterRef ||
			peer.Spec.WorkerNode != node.Spec.WorkerNode) {
			continue
		}
		before := peer.DeepCopy()
		if !listDevices(&peer.Spec.Config, cluster, devices) {
			continue
		}
		patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
		if err := r.Patch(ctx, peer, patch); err != nil {
			return fmt.Errorf("list the devices the restart of node %s adds on node %s: %w",
				node.Name, peer.Name, err)
		}
	}
	return nil
}

// listDevices adds devices to the node's list and reports whether that changed
// it. A node that lists no device takes every eligible device of its worker,
// the added ones among them, so its list stays unset: listing them would narrow
// it to them (and a node filtered by the deprecated model or size filters to
// them alone). That includes an empty list stored before the field told empty
// from unset, on a cluster whose nodes use local devices, which meant every
// device and still does. A node with only the deprecated allow list gets a
// list, which the render and the fold merge with the allow list. cluster is
// the node's, nil when it is gone.
func listDevices(
	config *simplyblockv1alpha2.StorageNodeConfig, cluster *simplyblockv1alpha2.StorageCluster, devices []string,
) bool {
	if len(devices) == 0 || config.SelectsEveryDevice(cluster) {
		return false
	}
	existing := config.Devices()
	merged := mergePCIAddresses(slices.Clone(existing), devices)
	if config.DeviceNames != nil && len(merged) == len(existing) {
		return false
	}
	config.SetDevices(merged)
	return true
}

// mergePCIAddresses adds the devices a migration bound (PCI addresses or device
// paths, whichever the cluster names its devices by) to the list the node
// already had, keeping the existing order and appending what is new. An address
// the list carries in either case is already there.
//
// Order is preserved rather than sorted because the list is a user's, and a field
// the operator rewrites should come back recognizable to whoever wrote it.
func mergePCIAddresses(existing, added []string) []string {
	if len(added) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing))
	for _, address := range existing {
		seen[deviceSpelling(address)] = struct{}{}
	}
	merged := existing
	for _, address := range added {
		if address == "" {
			continue
		}
		address = deviceSpelling(address)
		if _, ok := seen[address]; ok {
			continue
		}
		seen[address] = struct{}{}
		merged = append(merged, address)
	}
	return merged
}

// workerReady reports the Kubernetes Ready condition of a worker.
func workerReady(worker *corev1.Node) bool {
	for _, condition := range worker.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// ensurePtr keeps the atlas-lib pointer helper imported where the package uses it
// for the optional flags a restart carries.
var _ = ptr.To[bool]
