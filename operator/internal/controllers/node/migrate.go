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
// The node does not have to be online. The node of a host that died is offline,
// and the relocation restarts it on the target as it does a node still serving.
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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/blockdev"
	atlaskube "github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/pci"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/deviceclaim"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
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
		return r.migrateAwaitNode(ctx, ops, node, target, clusterID, nodeID)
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
	// Asked first, before the target is read, written, or labeled: a node whose
	// disks cannot be named on the target cannot be moved there however ready
	// the target is. The webhook asks the same on create, and this covers an
	// operation it never saw, one created before it asked or while it was not
	// serving.
	cluster, err := deviceclaim.ClusterOf(ctx, r.claimReader(), node)
	if err != nil {
		return false, err
	}
	if refusal := RelocationRefusal(node, cluster, target, addedDevices(ops)); refusal != "" {
		return false, fatalf("%s. %s", refusal, stopsBeforeTheMove(target))
	}

	var worker corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: target}, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fatalf("target worker %s is not a node of this Kubernetes cluster", target)
		}
		return false, fmt.Errorf("read target worker %s: %w", target, err)
	}

	workers, err := r.clusterWorkers(ctx, node)
	if err != nil {
		return false, err
	}
	// Where the node landed is read from the host name the control plane
	// reports, when its management address is not one Kubernetes lists
	// (onWorker), and that name is the first label of the worker's. A target
	// sharing it with a worker of the cluster, the one the node leaves among
	// them, is one this operation cannot tell from that worker: a node that
	// came back on the other one would be promoted and re-pointed onto the
	// target. The name is also the one the worker's storage node API is
	// published under, so the control plane could not reach the right agent
	// either.
	if other := workerSharingAHostname(target, workers); other != "" {
		return false, fatalf("target worker %s and worker %s of this cluster share the first "+
			"label of their names, which is the name the control plane knows a host by: give the "+
			"Kubernetes nodes names that differ before the first dot", target, other)
	}

	// Asked here, where nothing has been asked of the control plane: its
	// restart call refuses a target with no free group of cores too, and what
	// becomes of the node then is the control plane's to decide
	// (simplyblock-operator#1320). Like the devices below, it is asked on every
	// pass, so a refusal can come after an earlier pass labeled the target, and
	// it says so.
	slot, err := r.slotHolders(ctx, ops, node, target)
	if err != nil {
		return false, err
	}
	if len(slot.taken) > 0 {
		return false, fatalf("%s. %s", slotTaken(node, target, slot.taken, slot.leaving), stopsBeforeTheMove(target))
	}
	// A blocked step like any other: the step's deadline runs on and is not
	// moved, so the wait is bounded by it. A relocation whose first uses up the
	// whole of its own Preparing therefore fails on its deadline, and the
	// message says so. It waits whether or not an earlier pass has labeled the
	// target, which it can have when the read of that pass did not show the
	// first relocation yet, and the message says what the worker keeps then.
	if len(slot.awaited) > 0 {
		return false, blockedf(TargetSlotHeld, "slot %d of target worker %s (cluster %s) is being prepared "+
			"for %s, which started first. This migration waits inside the deadline of its own Preparing "+
			"step: it goes on if that one ends before it moves its node, and fails if it moves it or if the "+
			"deadline passes first, after which it has to be created again. If an earlier pass of this "+
			"migration already set worker %s up, the worker keeps the storage-plane label and the "+
			"configuration entry that pass gave it while this migration waits",
			slotOf(node), target, node.Spec.ClusterRef, strings.Join(slot.awaited, " and for "), target)
	}

	if !workerReady(&worker) {
		// A target this operation has put into the storage plane is one that
		// is being made ready, and on OpenShift that takes it through a reboot.
		// Not being Ready there is the preparation, and it is waited on. A
		// worker that already hosts a node of the cluster carries the label as
		// well, and it is not being prepared: it is down.
		if hosted := workers[target]; len(hosted) > 0 {
			return false, fatalf("target worker %s is not Ready, and it already hosts node(s) %s "+
				"of this cluster", target, strings.Join(hosted, ", "))
		}
		if worker.Labels[atlaskube.LabelStorageNodeSet] != node.Spec.ClusterRef {
			return false, fatalf("target worker %s is not Ready", target)
		}
		return false, blockedf(TargetNotPrepared, "target worker %s is not Ready yet", target)
	}

	// The devices the migration brings onto the target are asked about again,
	// here, where the migration can still stop: past Promoting it has no abort
	// edge. Preparing is re-entered until the target's pod is ready, so from the
	// second pass on this runs after CloneWorkerConfig and LabelWorker below. A
	// refusal then does not undo them, and the message says so. The devices are
	// the ones the target is handed (RelocationClaim), so a disk that stays
	// behind is not asked about.
	claim := RelocationClaim(node, cluster, addedDevices(ops))
	if err := r.refuseClaimedDevices(ctx, node, target, claim,
		"migrating node "+node.Name+" brings devices", stopsBeforeTheMove(target)); err != nil {
		return false, err
	}

	// The target's per-node configuration is written before it is labeled, so the
	// entry exists by the time the pod's init container sources it. Any drives
	// spec.migrate.newSsdPcie names are merged into the cloned lists, so the
	// target host binds them on start and they survive a later rebuild (§3.2),
	// and they take the place of the disks the node names by identity
	// (RelocatedDevices), which are on the worker it leaves.
	err = r.Workload.CloneWorkerConfig(ctx, node.Namespace, node.Spec.ClusterRef,
		node.Spec.WorkerNode, target, addedDevices(ops))
	if err != nil {
		return false, fmt.Errorf("clone the node's configuration onto worker %s: %w", target, err)
	}

	// Said on the operation before the label is written, so that an operation
	// that ends here knows the label is its own to take off again. A worker
	// that carried one already is in the storage plane for a reason this
	// operation does not know: a node an earlier relocation left on it, or an
	// administrator's preparation of it.
	if worker.Labels[atlaskube.LabelStorageNodeSet] == "" {
		if err := r.markLabeledTarget(ctx, ops, target); err != nil {
			return false, err
		}
	}
	if err := r.Workload.LabelWorker(ctx, node.Namespace, node.Spec.ClusterRef, target); err != nil {
		return false, fmt.Errorf("label worker %s into the storage plane: %w", target, err)
	}

	// The restart is aimed at a host that can run the node, and a target that
	// has only just been labeled is not one yet: on OpenShift the label moves
	// the worker into the storage nodes' machine-config pool, which rolls its
	// configuration onto it and reboots it. The agent pod is Ready and in DNS
	// well before that reboot, and a restart sent then finds no isolated cores,
	// fails, and leaves the control plane to bring the node back on the host it
	// was on (GCP, 2026-12-15, three relocations at once).
	if worker.Spec.Unschedulable {
		return false, blockedf(TargetNotPrepared, "target worker %s is cordoned", target)
	}
	configured, err := r.targetConfigured(ctx, node, &worker)
	if err != nil {
		return false, err
	}
	if !configured {
		return false, blockedf(TargetNotPrepared,
			"target worker %s has not taken the machine configuration of the cluster's storage workers yet", target)
	}

	ready, err := r.Workload.PodReady(ctx, node.Namespace, node.Spec.ClusterRef, target)
	if err != nil {
		return false, err
	}
	if !ready {
		why, err := r.Workload.PodNotReadyBecause(ctx, node.Namespace, node.Spec.ClusterRef, target)
		if err != nil {
			return false, err
		}
		return false, blockedf(TargetNotPrepared,
			"the storage node API pod on target worker %s is not Ready: %s", target, why)
	}

	// The EndpointSlice is read through an uncached reader. A stale informer cache
	// can miss a freshly published endpoint, and the consequence is a migration
	// that waits on DNS forever while the name has in fact resolved for minutes
	// (§5.4).
	return r.Workload.PublishedInDNS(ctx, node.Namespace, node.Spec.ClusterRef, target)
}

// migrateRelocate issues the restart pointed at the target and completes when
// that restart has been issued and the node is not online, which is the
// observation that the restart has actually started.
//
// Both halves are needed. A node that is not online has not necessarily been
// restarted by this operation: the node of a host that died is offline before the
// relocation begins, and it is the node a relocation is most needed for. Read as
// a restart already under way, it was never restarted onto the target, and the
// operation waited until its deadline for a node nothing was bringing back. The
// claim the call takes is the record that it was made (relocationIssued).
//
// A node somebody else is taking through a shutdown or a restart is waited on
// and not restarted: the control plane refuses a second driver without saying
// so, and that restart ends on the host the node was on.
//
// The restart is forced by default. A migration may relocate a node that is still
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
	if reading.Status != nodeStatusOnline && relocationIssued(ops) {
		return true, nil
	}
	if reading.Status == nodeStatusInRestart || reading.Status == nodeStatusInShutdown {
		return false, nil
	}
	// A node already online on the target is one whose restart came and went
	// between two readings, and restarting it again would take it down for
	// nothing.
	//
	// So is one that was there before this operation asked for anything: the
	// control plane relocated it and the object was never re-pointed (a Migrate
	// that timed out after its restart landed). Restarting it took a healthy
	// node down, and the reading taken before that restart began, online and on
	// the target, carried the operation through AwaitingNode into a promote of a
	// node on its way down (GCP, 2026-12-15). What is left to do for it is the
	// promote and the re-point, which is where this sends it.
	if reading.Status == nodeStatusOnline {
		if arrived, err := r.relocated(ctx, reading, target); err != nil || arrived {
			return arrived, err
		}
	}
	if err := refusedFor(reading, ops, target); err != nil {
		return false, err
	}

	return false, r.issueRelocation(ctx, ops, node, target, clusterID, nodeID)
}

// issueRelocation makes the restart aimed at the target, once per lease of the
// step's claim.
//
// While the node stays offline, AwaitingNode comes back here once a lease (a
// minute), and the restart is sent again, new_ssd_pcie included. That is safe
// only because the control plane takes it as the same relocation: a retried
// restart finds the journal it chose on the target and loads it rather than
// choosing again, a drive is given its place in the cluster map once, under the
// cluster's add lock, and a second promote is refused while one runs
// (simplyblock/sbcli#1875). A control plane without those fixes must not be
// sent a restart again.
func (r *StorageNodeOpsReconciler) issueRelocation(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	node *simplyblockv1alpha2.StorageNode,
	target, clusterID, nodeID string,
) error {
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
	_, err := r.once(ctx, ops, func() error {
		if err := r.API.RestartNode(ctx, clusterID, nodeID, params); err != nil {
			return fmt.Errorf("relocate node %s onto worker %s: %w",
				ops.Spec.NodeRef, target, err)
		}
		return nil
	})
	return err
}

// The annotations the OpenShift machine-config daemon keeps on a Node: the
// rendered configuration the node runs, the one it is meant to run, and
// whether it has finished getting there.
const (
	machineConfigCurrent = "machineconfiguration.openshift.io/currentConfig"
	machineConfigDesired = "machineconfiguration.openshift.io/desiredConfig"
	machineConfigState   = "machineconfiguration.openshift.io/state"
	machineConfigDone    = "Done"
)

// targetConfigured reports whether the target worker runs the machine
// configuration the cluster's other storage workers run, and has finished
// taking it.
//
// It is read from the Node objects and from nothing else, so that it needs no
// name for the pool and no access to it. A worker with no such annotations is
// not on OpenShift, and there is nothing to wait for. Settled is not enough by
// itself: in the seconds after the label, the target is still settled on the
// configuration it had, which is why it is compared with the workers that
// already host a node of the cluster. With none of those to compare with, a
// settled target is taken at its word.
func (r *StorageNodeOpsReconciler) targetConfigured(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, target *corev1.Node,
) (bool, error) {
	current := target.Annotations[machineConfigCurrent]
	desired := target.Annotations[machineConfigDesired]
	if current == "" && desired == "" {
		return true, nil
	}
	if current != desired || target.Annotations[machineConfigState] != machineConfigDone {
		return false, nil
	}

	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(node.Namespace)); err != nil {
		return false, fmt.Errorf("list the cluster's nodes: %w", err)
	}
	compared := false
	seen := map[string]struct{}{target.Name: {}}
	for i := range nodes.Items {
		peer := &nodes.Items[i]
		if peer.Spec.ClusterRef != node.Spec.ClusterRef {
			continue
		}
		if _, done := seen[peer.Spec.WorkerNode]; done {
			continue
		}
		seen[peer.Spec.WorkerNode] = struct{}{}

		var worker corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: peer.Spec.WorkerNode}, &worker); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, fmt.Errorf("read worker %s: %w", peer.Spec.WorkerNode, err)
		}
		config := worker.Annotations[machineConfigCurrent]
		if config == "" {
			continue
		}
		if config == current {
			return true, nil
		}
		compared = true
	}
	return !compared, nil
}

// onWorker reports whether the control plane's reading of a node places it on
// the given worker.
//
// The control plane records the worker's address as the node's management
// address and the worker's name, with the node's port after it, as its
// hostname. Either one naming the worker is taken, because a storage plane on
// a network of its own reports an address Kubernetes does not list, and a
// worker whose Kubernetes name is fully qualified reports the short one.
func onWorker(reading NodeReading, worker *corev1.Node) bool {
	if reading.ManagementIP != "" {
		for _, address := range worker.Status.Addresses {
			if address.Address == reading.ManagementIP {
				return true
			}
		}
	}
	host := reading.Hostname
	if cut := strings.LastIndex(host, "_"); cut > 0 {
		host = host[:cut]
	}
	if host == "" {
		return false
	}
	short := func(name string) string { return strings.SplitN(name, ".", 2)[0] }
	for _, name := range []string{worker.Name, worker.Labels[corev1.LabelHostname]} {
		if name != "" && strings.EqualFold(short(name), short(host)) {
			return true
		}
	}
	return false
}

// clusterWorkers maps each worker a node of the cluster is on, the node being
// moved included, to the names of the nodes on it.
func (r *StorageNodeOpsReconciler) clusterWorkers(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode,
) (map[string][]string, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(node.Namespace)); err != nil {
		return nil, fmt.Errorf("list the cluster's nodes: %w", err)
	}
	workers := map[string][]string{}
	for i := range nodes.Items {
		peer := &nodes.Items[i]
		if peer.Spec.ClusterRef != node.Spec.ClusterRef || peer.Spec.WorkerNode == "" ||
			peer.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
			continue
		}
		workers[peer.Spec.WorkerNode] = append(workers[peer.Spec.WorkerNode], peer.Name)
	}
	return workers, nil
}

// slotOf is the slot a node fills on its worker, the first when it names none.
func slotOf(node *simplyblockv1alpha2.StorageNode) int32 {
	if node.Spec.Slot == nil {
		return 0
	}
	return *node.Spec.Slot
}

// inTheSlotOf reports whether peer is a node that can hold the slot moved keeps:
// another node of its cluster, in the same slot, that is not removed.
//
// A removed node keeps its object and the worker it names, and runs nothing
// there, so it fills no slot. A node that is being deleted still does: it runs
// under its finalizer until its removal has succeeded.
func inTheSlotOf(peer, moved *simplyblockv1alpha2.StorageNode) bool {
	return peer.Namespace == moved.Namespace && peer.Spec.ClusterRef == moved.Spec.ClusterRef &&
		peer.Name != moved.Name &&
		peer.Status.Phase != simplyblockv1alpha2.StorageNodePhaseRemoved &&
		slotOf(peer) == slotOf(moved)
}

// slotTaken is the refusal of a target on which the moved node's slot is held,
// by what holders names. leaving says one of them is on its way off the worker,
// and the advice then has a second half: the slot comes free, and the migration
// can be created again.
func slotTaken(moved *simplyblockv1alpha2.StorageNode, target string, holders []string, leaving bool) string {
	advice := "migrate to a worker on which that slot is free"
	if leaving {
		advice += ", or create the migration again once that node has left"
	}
	return fmt.Sprintf("slot %d of target worker %s (cluster %s) is taken by %s. A migrated node "+
		"keeps its slot: %s",
		slotOf(moved), target, moved.Spec.ClusterRef, strings.Join(holders, ", and by "), advice)
}

// SlotRefusal is why a node cannot be migrated onto target for the nodes that
// are there to stay, or empty when none of nodes is. It reads the nodes alone,
// which is what the admission webhook has: the operations moving nodes there
// and away are the controller's to read (slotHolders), and its answer is the
// one that counts.
//
// It is asked when the operation is created, and the controller asks when the
// operation starts, which is after it has waited for its node's lock. So a
// node that may have left by then refuses nothing here (mayLeave): a Migrate
// created to run once the slot's node has been removed or moved away is
// admitted, and judged in Preparing. Admission is no promise: a node that is
// still on the target then refuses the Migrate there, leaving or not.
func SlotRefusal(
	nodes []simplyblockv1alpha2.StorageNode, moved *simplyblockv1alpha2.StorageNode, target string,
) string {
	var holders []string
	for i := range nodes {
		peer := &nodes[i]
		if inTheSlotOf(peer, moved) && peer.Spec.WorkerNode == target && !mayLeave(peer) {
			holders = append(holders, "node "+peer.Name)
		}
	}
	if len(holders) == 0 {
		return ""
	}
	slices.Sort(holders)
	return slotTaken(moved, target, holders, false)
}

// mayLeave reports whether a node may be on its way off its worker, by what the
// node says of itself: it is being deleted or removed, or an operation holds
// it. The node does not say which operation, and a Remove or a Migrate away is
// among them, so any operation counts.
func mayLeave(node *simplyblockv1alpha2.StorageNode) bool {
	return !node.DeletionTimestamp.IsZero() ||
		node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoving ||
		node.Status.ActiveOpsRef != ""
}

// underWay reports whether an operation has taken its node's lock and not
// ended. The start is what says so, and not the step: the two are written by
// two status writes, the start first (acquireLock, enterInitialStep), and an
// operation read between them is under way with no step yet. A step with no
// start is still taken as one, for an object written before the start was
// recorded.
func underWay(ops *simplyblockv1alpha2.StorageNodeOps) bool {
	return (ops.Status.StartedAt != nil || ops.Status.Step.State != "") && !terminalOps(ops.Status.Phase)
}

// slotReading is what holds the moved node's slot on a worker, by what the
// relocation does about each.
type slotReading struct {
	// taken refuses the relocation: the nodes that are there, and the nodes
	// another Migrate past Preparing is bringing there.
	taken []string
	// leaving says one of taken is a node on its way off the worker.
	leaving bool
	// awaited is waited for: the nodes another Migrate that started before
	// this one is still preparing to bring there.
	awaited []string
}

// slotHolders names what holds the moved node's slot on a worker (slotReading).
//
// It is the slot and not a count of the worker's nodes, because a relocation
// re-points the worker and leaves the slot as it was (repointTopology): a
// worker with a free slot of another number has no room for this node.
//
// A node on its way is counted because it is re-pointed only when it has
// arrived, so two relocations aimed at one free slot would each find it free.
// For the same reason a node that is there and that another Migrate is taking
// away holds the slot until it has arrived where it is going, and one that is
// being removed holds it until it is removed. Those refuse like any node that
// is there, and are named as leaving, with what is taking them off, so that
// the refusal says the slot comes free. They are not waited for: whether and
// when the node leaves is another operation's to decide, and nothing here
// records that the slot is then this relocation's.
//
// Of two that are both preparing, the one that started first keeps the slot
// (startedBefore): the question is asked on every pass of Preparing, and asked
// both ways it failed the relocation that was waiting there for one created
// after it, or failed both. The later one waits and is not failed, because the
// first may end in Preparing for a reason of its own, a target that is not
// Ready or a device refused, and the slot is then free. An operation that has
// started and has no step yet is preparing (underWay). One past Preparing has
// had its restart asked of the control plane and counts whenever it started.
//
// What is read is what the objects say, from a cache. A node the control plane
// runs on a worker its object does not name, after a Migrate that timed out
// with its restart landed, is not seen here, and neither is a node of another
// cluster on the same worker, nor a start the cache does not show yet. The
// control plane's own refusal still stands behind all three.
func (r *StorageNodeOpsReconciler) slotHolders(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	moved *simplyblockv1alpha2.StorageNode,
	worker string,
) (slotReading, error) {
	var slot slotReading
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(moved.Namespace)); err != nil {
		return slot, fmt.Errorf("list the cluster's nodes: %w", err)
	}
	var operations simplyblockv1alpha2.StorageNodeOpsList
	if err := r.List(ctx, &operations, client.InNamespace(moved.Namespace)); err != nil {
		return slot, fmt.Errorf("list the operations: %w", err)
	}
	// The operations under way that move a node onto the worker or take one
	// off it, by the node. A node has one at most: an operation is started by
	// taking its node's lock.
	arriving := map[string]*simplyblockv1alpha2.StorageNodeOps{}
	departing := map[string]*simplyblockv1alpha2.StorageNodeOps{}
	for i := range operations.Items {
		other := &operations.Items[i]
		if other.Name == ops.Name || !underWay(other) {
			continue
		}
		switch other.Spec.Action {
		case simplyblockv1alpha2.StorageNodeOpsActionRemove:
			departing[other.Spec.NodeRef] = other
		case simplyblockv1alpha2.StorageNodeOpsActionMigrate:
			switch aim := other.Spec.MigrateParams().TargetWorkerNode; aim {
			case worker:
				arriving[other.Spec.NodeRef] = other
			case "":
			default:
				departing[other.Spec.NodeRef] = other
			}
		}
	}

	for i := range nodes.Items {
		peer := &nodes.Items[i]
		if !inTheSlotOf(peer, moved) {
			continue
		}
		if peer.Spec.WorkerNode == worker {
			holder, leaving := "node "+peer.Name, true
			switch taker, taken := departing[peer.Name]; {
			case taken && taker.Spec.Action == simplyblockv1alpha2.StorageNodeOpsActionRemove:
				holder += ", which operation " + taker.Name + " is removing and which holds the slot until it is removed"
			case taken:
				holder += ", which operation " + taker.Name + " is moving to worker " +
					taker.Spec.MigrateParams().TargetWorkerNode + " and which holds the slot until it has arrived there"
			case !peer.DeletionTimestamp.IsZero() ||
				peer.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoving:
				holder += ", which is being removed and which holds the slot until it is removed"
			default:
				leaving = false
			}
			slot.taken = append(slot.taken, holder)
			slot.leaving = slot.leaving || leaving
			continue
		}
		migration, onItsWay := arriving[peer.Name]
		if !onItsWay {
			continue
		}
		if preparing(migration) {
			if startedBefore(migration, ops) {
				slot.awaited = append(slot.awaited, "node "+peer.Name+" by operation "+migration.Name)
			}
			continue
		}
		slot.taken = append(slot.taken, "node "+peer.Name+", which operation "+migration.Name+" is moving there")
	}
	slices.Sort(slot.taken)
	slices.Sort(slot.awaited)
	return slot, nil
}

// preparing reports whether a Migrate that has started has not yet had its
// restart asked of the control plane: it is in Preparing, or it holds its
// node's lock and its first step, which is Preparing, is not written yet.
func preparing(migration *simplyblockv1alpha2.StorageNodeOps) bool {
	at := step(migration.Status.Step.State)
	return at == "" || at == stepPreparing
}

// startedBefore orders two operations by when each began, so that of two that
// stand in each other's way exactly one gives way. The start is the one the
// status records when the operation takes its node's lock, and the object's
// creation for one that carries none. Both are kept to the second, so
// operations created together can carry the same one, and the names decide.
func startedBefore(a, b *simplyblockv1alpha2.StorageNodeOps) bool {
	if first, second := startOf(a), startOf(b); !first.Equal(second) {
		return first.Before(second)
	}
	return a.Name < b.Name
}

// startOf is when an operation began: the start its status records, and the
// object's creation until it has one.
func startOf(ops *simplyblockv1alpha2.StorageNodeOps) time.Time {
	if started := ops.Status.StartedAt; started != nil {
		return started.Time
	}
	return ops.CreationTimestamp.Time
}

// workerSharingAHostname names a worker of workers, other than target, whose
// name has target's first DNS label, or is empty when there is none.
func workerSharingAHostname(target string, workers map[string][]string) string {
	label := utils.NodeHostnameLabel(target)
	others := make([]string, 0, len(workers))
	for worker := range workers {
		if worker != target && strings.EqualFold(utils.NodeHostnameLabel(worker), label) {
			others = append(others, worker)
		}
	}
	slices.Sort(others)
	if len(others) == 0 {
		return ""
	}
	return others[0]
}

// relocated reports whether the node is online on the target.
func (r *StorageNodeOpsReconciler) relocated(
	ctx context.Context, reading NodeReading, target string,
) (bool, error) {
	if reading.Status != nodeStatusOnline {
		return false, nil
	}
	var worker corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: target}, &worker); err != nil {
		return false, fmt.Errorf("read target worker %s: %w", target, err)
	}
	return onWorker(reading, &worker), nil
}

// relocationIssued reports whether this operation has made its relocation
// restart, which the claim on the step records: the claim is written before the
// call and kept for as long as the operation stays in the step (snapshotOf).
func relocationIssued(ops *simplyblockv1alpha2.StorageNodeOps) bool {
	claim := ops.Status.Step.Claim
	return claim != nil && claim.State == ops.Status.Step.State
}

// migrateAwaitNode waits for the node to be online again, on the host it was
// relocated onto. The restart is running and this step is the
// half of the pair that observes it finish.
//
// Online is not the whole of it. A relocation restart that fails leaves the
// node offline, and the control plane's own restart of an offline node brings
// it back where its record says it is, which is the host it was on. Read as
// the relocation finishing, that node was promoted and re-pointed to a worker
// it was never on, and the worker it was running on lost its storage-plane
// labels and its agent with them (GCP, 2026-12-15). The step completes when
// the control plane places the node on the target (onWorker).
//
// A node that is offline, or online anywhere else, is one the relocation has
// not moved, and the restart is made again, once per lease of the step's
// claim. A node in any other status is on its way somewhere and is waited on.
func (r *StorageNodeOpsReconciler) migrateAwaitNode(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageNodeOps,
	node *simplyblockv1alpha2.StorageNode,
	target, clusterID, nodeID string,
) (bool, error) {
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil {
		return false, err
	}
	arrived, err := r.relocated(ctx, reading, target)
	if err != nil || arrived {
		return arrived, err
	}
	if reading.Status != nodeStatusOnline && reading.Status != nodeStatusOffline {
		return false, nil
	}
	if err := refusedFor(reading, ops, target); err != nil {
		return false, err
	}
	if err := r.issueRelocation(ctx, ops, node, target, clusterID, nodeID); err != nil {
		return false, err
	}
	earlier := ""
	if reading.RestartRefused != "" {
		earlier = fmt.Sprintf("; an earlier restart of it was refused: %s", reading.RestartRefused)
	}
	return false, blockedf(RelocationNotLanded,
		"node %s is %s and not on worker %s (the control plane places it at %s, %s); "+
			"the relocation restart is made again%s",
		ops.Spec.NodeRef, reading.Status, target, reading.ManagementIP, reading.Hostname, earlier)
}

// refusedFor ends a relocation whose restart the control plane refused for
// good. The target cannot run the node, and making the restart again is
// refused again: once a lease until the step's deadline, 45 minutes later,
// with nothing to say why. An offline node was parked by it (k3s lab,
// 2026-12-20); a serving one was handed back online every minute for 30
// minutes, the refusal visible nowhere (2026-12-21).
//
// The refusal is the operation's own when it was made after the operation
// began: nothing but a caller restarts a parked node, and a serving node is
// restarted by this relocation alone while the operation holds its lock. An
// older one is not an answer to this relocation, and neither is one the
// control plane does not date. A `not now` answer is no refusal: the control
// plane says to call again, and the relocation restart is made again as it
// was before refusals were reported.
func refusedFor(reading NodeReading, ops *simplyblockv1alpha2.StorageNodeOps, target string) error {
	refusal := reading.refusalForGood()
	at := reading.LastRestartRefusalAt
	if refusal == "" || at == nil || ops.Status.StartedAt == nil ||
		at.Before(ops.Status.StartedAt.Time) {
		return nil
	}
	left := "offline until it is restarted where it was"
	if reading.Status == nodeStatusOnline {
		left = "online where it was"
	}
	return fatalf(
		"the control plane refused to restart node %s on worker %s: %s; the node stays %s, "+
			"or can be migrated to a worker that can run it",
		ops.Spec.NodeRef, target, refusal, left)
}

// relocationStopped reports a Migrate waiting on a node that is offline with
// no relocation restart on its way, which is an AwaitingNode an abort can stop.
//
// AwaitingNode declares no abort because the restart it watches is carried out
// whether or not this operation is. A node that reads offline a lease after the
// last restart was made has none being carried out: the control plane takes
// the restart's claim, and the node reads in_restart, as it starts. Left
// unabortable, such an operation could only run into its deadline, holding
// the node's lock for 45 minutes after the person who started it had given
// up on it (k3s lab, 2026-12-20). A restart made within the lease may still
// be on its way, and the abort is refused, as before; the next pass asks again
// before the restart is made again.
func (r *StorageNodeOpsReconciler) relocationStopped(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, current step,
) (bool, error) {
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionMigrate || current != stepAwaitingNode {
		return false, nil
	}
	last, known := lastRelocationRestart(ops)
	if !known || time.Since(last) < claimLease {
		return false, nil
	}
	clusterID, nodeID, err := r.target(ctx, ops)
	if err != nil {
		return false, err
	}
	reading, err := r.nodeReading(ctx, clusterID, nodeID)
	if err != nil {
		return false, err
	}
	return reading.Status == nodeStatusOffline, nil
}

// lastRelocationRestart is when AwaitingNode last made the relocation restart:
// its claim's, once the step has made one, and otherwise the step's entry,
// which follows Relocating's. The entry is read off the step's deadline.
func lastRelocationRestart(ops *simplyblockv1alpha2.StorageNodeOps) (time.Time, bool) {
	stored := ops.Status.Step
	if claim := stored.Claim; claim != nil && claim.State == stored.State {
		return claim.LeaseUntil.Add(-claimLease), true
	}
	if stored.Deadline == nil {
		return time.Time{}, false
	}
	return stored.Deadline.Add(-nodeRestartDeadline), true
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
	// Nor is a node promoted on a host it was not relocated to: the promote
	// retires the devices the restart did not find, and the re-point after it
	// hands the worker the node is really on to the release.
	if node.Spec.WorkerNode != target {
		arrived, err := r.relocated(ctx, reading, target)
		if err != nil {
			return false, err
		}
		if !arrived {
			return false, blockedf(RelocationNotLanded,
				"node %s is online and not on worker %s (the control plane places it at %s, %s); it is not promoted",
				ops.Spec.NodeRef, target, reading.ManagementIP, reading.Hostname)
		}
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
// The device-list rewrite is why spec.config.deviceNames is guarded by the
// webhook rather than by an immutability marker: this is the one legitimate
// writer of it, and the addresses have to survive a later rebuild of the node
// (§3.2). The list becomes the one the target was handed (RelocatedDevices),
// because the next ordinary pass renders the target's entry from it.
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
	relocateDevices(&node.Spec.Config, cluster, newSsdPcie)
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
	return stateDevices(config, mergePCIAddresses(slices.Clone(config.Devices()), devices))
}

// relocateDevices rewrites the node's list to the one a migration naming named
// handed the target (RelocatedDevices). A node that lists no device keeps its
// list unset, for the reason listDevices gives.
func relocateDevices(
	config *simplyblockv1alpha2.StorageNodeConfig, cluster *simplyblockv1alpha2.StorageCluster, named []string,
) {
	if len(named) == 0 || config.SelectsEveryDevice(cluster) {
		return
	}
	relocated, _ := RelocatedDevices(config.Devices(), named)
	stateDevices(config, relocated)
}

// stateDevices states devices as the node's list and reports whether that
// changed it.
func stateDevices(config *simplyblockv1alpha2.StorageNodeConfig, devices []string) bool {
	if config.DeviceNames != nil && slices.Equal(devices, config.Devices()) {
		return false
	}
	config.SetDevices(devices)
	return true
}

// RelocatedDevices is the device list a node listing listed is handed on the
// worker a migration naming named moves it to, and the entries of listed that
// stay with the worker it leaves.
//
// What stays behind is every entry that names a disk by its identity, a
// /dev/disk link other than by-path (blockdev.IdentityLink), that the migration
// does not name again. Such a link answers on the host the disk is attached to,
// and on another only where a disk of that host carries the same name. The
// configure on the target refuses a selection naming a disk it does not have,
// so carrying it over unasked stops the node's pod there from starting at all.
// Naming it again is how a migration says the disk moved with the node, or that
// the target's own disk carries the name. A by-path link names a slot and a
// kernel name a position, which
// every host of the same build has, and an address is a slot as well, so those
// are carried as they always were. The devices the migration names follow the
// carried ones, as listDevices merges them.
//
// A migration that names nothing leaves the list as it is: that is a migration
// RelocationRefusal refuses when anything would stay behind, and the list a
// refused one would leave is not one that could be handed over either.
func RelocatedDevices(listed, named []string) (devices, leftBehind []string) {
	again := make(map[string]struct{}, len(named))
	for _, device := range named {
		again[deviceSpelling(device)] = struct{}{}
	}
	carried := make([]string, 0, len(listed))
	for _, device := range listed {
		if _, namedAgain := again[deviceSpelling(device)]; namedAgain || !blockdev.IdentityLink(device) {
			carried = append(carried, device)
			continue
		}
		leftBehind = append(leftBehind, device)
	}
	if len(named) == 0 {
		return listed, leftBehind
	}
	return mergePCIAddresses(carried, named), leftBehind
}

// RelocationRefusal says why a migration of node, a node of cluster, onto worker
// target and naming the devices named there cannot be run, or is empty when it
// can.
//
// It cannot when the node is one of a logical block cluster, names disks by
// their identity, and the migration names no device that reaches the target's
// BLK_NAMES: the target is handed none of the node's disks, and the node nothing
// to run on there (RelocatedDevices). A PCI address names nothing on such a
// cluster's list. A node of an NVMe cluster lists addresses, which are slots, and
// a node whose cluster keeps its journals on LUNs of an array hands no device
// over, so neither has anything that could stay behind. A migration onto the
// worker the node is on moves nothing, and the controller finishes it as a
// re-run of one that already ran (performMigrateStep).
//
// The StorageNodeOps webhook asks on create and Preparing asks again before it
// writes anything, with the same words.
func RelocationRefusal(
	node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster,
	target string, named []string,
) string {
	if target == node.Spec.WorkerNode || cluster == nil ||
		cluster.Spec.DeviceClass != simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock ||
		cluster.Spec.MultiAttach.JournalOnLUN() {
		return ""
	}
	if _, names := splitDeviceNames(named); len(names) > 0 {
		return ""
	}
	_, leftBehind := RelocatedDevices(node.Spec.Config.Devices(), nil)
	if len(leftBehind) == 0 {
		return ""
	}
	return fmt.Sprintf("StorageNode %s names its disks %s by links built from what each disk carries. "+
		"They answer on worker %s, where the disks are, and on worker %s only if a disk there carries "+
		"the same name. Name the devices the node is to use on worker %s in spec.migrate.newSsdPcie "+
		"(ls -l /dev/disk/by-id on that worker), or these same names if the disks were moved there with "+
		"the node or the worker's own disks carry them. A device named by its slot (/dev/disk/by-path) "+
		"is carried over as it is. On a node whose journal is a single disk rather than a journal RAID, "+
		"the control plane still refuses the relocation unless that disk is on worker %s under the "+
		"name it was recorded by",
		node.Name, strings.Join(leftBehind, ", "), node.Spec.WorkerNode, target, target, target)
}

// RelocationClaim is what node, a node of cluster, claims on the worker a
// migration naming named moves it to: the devices RelocatedDevices hands the
// target, or every device when the node lists none.
//
// A disk that stays behind is no claim on the target. Its name can still match
// a name a node of another cluster there lists for a disk of its own, where a VM
// template or a cloud gives every host's disks the same names, and refusing the
// migration over it would refuse it over a disk it does not bring.
func RelocationClaim(
	node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster, named []string,
) deviceclaim.Claim {
	claim := deviceclaim.Of(&node.Spec.Config, cluster)
	if claim.Every {
		return claim
	}
	devices, _ := RelocatedDevices(claim.Devices, named)
	return deviceclaim.Listing(devices)
}

// stopsBeforeTheMove is what a refusal in Preparing leaves behind on target.
// Preparing is re-entered until the target's pod is ready, so a refusal can come
// after an earlier pass of the same migration wrote the target's entry and
// labeled it. The label is taken off again when the operation ends
// (releasePreparedTarget), and the entry stays.
func stopsBeforeTheMove(target string) string {
	return "The migration stops before the node moves. If an earlier pass of this migration " +
		"already set worker " + target + " up, the worker keeps the configuration entry that " +
		"pass gave it, and leaves the storage plane if this migration put it there and no node of the cluster is on it"
}

// AnnotationLabeledTarget is on a Migrate that put its target into the storage
// plane, and names that worker. It is what lets the operation take the label
// off again if it ends before the move, and only the label it wrote.
const AnnotationLabeledTarget = "storage.simplyblock.io/migrate-labeled-target"

// markLabeledTarget records on an operation that the label on target is its
// own to take off: on the one about to write it, and on the one it is handed
// to when the operation that wrote it ends first (releaseTarget).
func (r *StorageNodeOpsReconciler) markLabeledTarget(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, target string,
) error {
	if ops.Annotations[AnnotationLabeledTarget] == target {
		return nil
	}
	base := ops.DeepCopy()
	if ops.Annotations == nil {
		ops.Annotations = map[string]string{}
	}
	ops.Annotations[AnnotationLabeledTarget] = target
	if err := r.Patch(ctx, ops, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("record that worker %s is labeled by this migration: %w", target, err)
	}
	return nil
}

// releasePreparedTarget takes the target of a Migrate that ended in Preparing
// out of the storage plane again, when this operation put it there.
//
// Preparing labels the target, and the label is what starts the agent pod
// there. Nothing else takes it off a worker no node was ever on: ReleaseWorker
// runs when a node has moved, and this operation ends before one did. A target
// that cannot run a node, one with no devices, was left with the label and an
// agent pod failing its init container for good (simplyblock-operator#1321).
//
// Only Preparing. From Relocating on a restart aimed at the target may be on
// its way, and the agent it is aimed at must stay.
//
// Only a label this operation wrote (AnnotationLabeledTarget). A worker that
// was in the storage plane before is there for a reason of its own, and on
// OpenShift taking it out reboots it.
//
// The worker keeps the label while any node of the cluster names it, a removed
// one included, and while another Migrate that has started and not ended is
// aimed at it, which waits on the same agent. One still queued is not waited
// for: it labels the worker itself when it starts, and if it never starts
// nothing would take this label off.
//
// A label kept for another Migrate is handed to it: that operation found the
// worker labeled and recorded nothing, so the mark is written on it here, and
// the label goes when the last of them ends in Preparing. Left with this
// operation, the mark ended with it, and the worker kept the label and its
// agent pod for good (review of simplyblock-operator#1323). Of several, the one
// that started first is told (inheritsBefore), and it hands the mark on in
// turn.
//
// It is best effort. The operation is ending for a reason of its own, and a
// label that could not be removed is said in an event and not allowed to hold
// the operation or the node's lock.
func (r *StorageNodeOpsReconciler) releasePreparedTarget(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps,
) {
	if ops.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionMigrate ||
		step(ops.Status.Step.State) != stepPreparing || r.Workload == nil {
		return
	}
	target := ops.Spec.MigrateParams().TargetWorkerNode
	if target == "" || ops.Annotations[AnnotationLabeledTarget] != target {
		return
	}
	if err := r.releaseTarget(ctx, ops, target); err != nil {
		r.emit(ctx, ops, corev1.EventTypeWarning, TargetNotReleased, fmt.Sprintf(
			"Worker %s may keep the storage-plane label this migration gave it: %v", target, err))
	}
}

func (r *StorageNodeOpsReconciler) releaseTarget(
	ctx context.Context, ops *simplyblockv1alpha2.StorageNodeOps, target string,
) error {
	node, err := r.node(ctx, ops)
	if err != nil {
		return err
	}
	if node.Spec.WorkerNode == target {
		return nil
	}

	var operations simplyblockv1alpha2.StorageNodeOpsList
	if err := r.List(ctx, &operations, client.InNamespace(ops.Namespace)); err != nil {
		return fmt.Errorf("list the operations: %w", err)
	}
	var heir *simplyblockv1alpha2.StorageNodeOps
	for i := range operations.Items {
		other := &operations.Items[i]
		// One being deleted is ending too: it may have run its own release
		// already, found no mark, and would never act on one handed to it now.
		if other.Name == ops.Name || other.Status.Step.State == "" || terminalOps(other.Status.Phase) ||
			!other.DeletionTimestamp.IsZero() ||
			other.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionMigrate ||
			other.Spec.MigrateParams().TargetWorkerNode != target {
			continue
		}
		if heir == nil || inheritsBefore(other, heir) {
			heir = other
		}
	}
	if heir != nil {
		if err := r.markLabeledTarget(ctx, heir, target); err != nil {
			return fmt.Errorf("hand the label to migration %s, which is aimed at the worker too: %w", heir.Name, err)
		}
		return nil
	}
	return r.Workload.ReleaseUnusedWorker(ctx, node.Namespace, node.Spec.ClusterRef, target)
}

// inheritsBefore orders the Migrates a label can be handed to, so that every
// pass picks the same one: the one that started first, which is the start its
// status records and the object's creation where it records none, and by name
// among those that started in the same second.
func inheritsBefore(a, b *simplyblockv1alpha2.StorageNodeOps) bool {
	began := func(ops *simplyblockv1alpha2.StorageNodeOps) time.Time {
		if started := ops.Status.StartedAt; started != nil {
			return started.Time
		}
		return ops.CreationTimestamp.Time
	}
	if first, second := began(a), began(b); !first.Equal(second) {
		return first.Before(second)
	}
	return a.Name < b.Name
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
