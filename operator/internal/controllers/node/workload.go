// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The storage-node workload, as the two reconcilers in this package touch it.
//
// A backend storage node is an SPDK process on a worker, and something has to put
// it there: a DaemonSet, a headless Service, an EndpointSlice per pod, a serving
// certificate, a ServiceAccount with its role, and a ConfigMap the init container
// reads its per-node configuration out of. The retired StorageNodeSet owned all of
// them, which is why deleting one tore the storage plane down and why the kind
// could not be retired until the ownership moved. They are children of the
// StorageCluster now, established by controller reference at the point each is
// created (§5.1).
//
// What is here is the surface the node's own reconcile and its operations ask of
// that workload: label a worker into the storage plane, take one out, ask whether
// a pod is ready, whether its per-pod DNS name is published, whether the worker's
// storage-node API answers, and hold or release an eviction. The objects
// themselves are reconciled in workload_objects.go, by the cluster that owns them.
//
// One key deliberately does not move. Every other annotation and label key in this
// product is migrating to the storage.simplyblock.io prefix (design-crd-model.md
// §7.3), and the per-slot storage-node-uuid label on a worker Node is the
// exception: the CSI controller reads it under that spelling, and the upgrade
// tool's key rewrite is what moves it, in step with the driver. Until then this
// writes the spelling the driver knows.
//
// The key is scoped by cluster UUID and slot ordinal, both fixed for the slot,
// and the storage node filling the slot is the value. That is what lets one
// worker host nodes of two simplyblock clusters without one cluster's slot
// colliding with the other's.
//
// design-storagenode.md §5 is the specification.

package node

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	atlaskube "github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// Workload is the storage-node workload of one cluster, reachable from a
// reconciler that has a client.
//
// It carries an uncached reader beside the ordinary client for one read. A stale
// informer cache can miss a freshly published EndpointSlice, and the consequence
// is a migration that waits on DNS forever while the name has in fact resolved for
// minutes (§5.4). Every other read here is served from the cache.
type Workload struct {
	client.Client

	// Uncached reads straight from the API server. It may be nil, in which case
	// the cached client answers: a unit test with a fake client has one reader and
	// no cache to be stale.
	Uncached client.Reader

	// TLS decides how the worker's storage-node API is probed, because a
	// deployment serving TLS refuses a plaintext request and a refused request is
	// not the same answer as an unreachable host. Nil is plaintext.
	TLS controlplane.TLSResolver

	// ManagerNode is the Kubernetes node the operator itself runs on, which the
	// chart sets from spec.nodeName. It decides one question and no other:
	// whether the worker a maintenance window is draining is the manager's own,
	// in which case the manager holds its own eviction while it arranges the
	// window (selfbudget.go). Empty when nothing set it, and then it holds
	// nothing.
	ManagerNode string

	// Probe replaces the storage-node API probe in unit tests; nil means the real one.
	Probe func(ctx context.Context, worker, namespace string, names atlaskube.WorkloadNames, tls, mutualTLS bool) error
}

// NodeAddress is what the control plane is given as node_address when a node
// is added or restarted.
//
// A local control plane resolves the per-pod DNS name itself, which is the
// existing precondition for both: a restart issued against a name that does
// not yet resolve fails name resolution inside the control plane, and the
// control plane's response to that is to reset the node to offline (§5.4).
//
// A managed control plane runs on a different Kubernetes cluster and can
// never resolve this cluster's own Service DNS, so it is given the worker's
// real, routable address instead -- one the storage-node-api pod answers on
// through its hostPort 5000 (BuildStorageNodeDaemonSet).
// Reading the worker Node's own reported address is what keeps this additive:
// a deployment with no managed control plane takes exactly the path it always
// did.
func (w *Workload) NodeAddress(ctx context.Context, namespace, cluster, worker string) string {
	if address, ok := w.managedNodeAddress(ctx, worker, namespace); ok {
		return address
	}
	return utils.StorageNodeSetAPIAddress(worker, namespace, w.workloadNames(ctx, namespace, cluster))
}

// workloadNames are the named cluster's recorded workload names. A cluster that
// cannot be read, or has none recorded, is reached by the constant names, which
// is what every cluster was reached by before the names were recorded.
func (w *Workload) workloadNames(ctx context.Context, namespace, cluster string) atlaskube.WorkloadNames {
	var object simplyblockv1alpha2.StorageCluster
	if err := w.Get(ctx, client.ObjectKey{Namespace: namespace, Name: cluster}, &object); err != nil {
		return atlaskube.ConstantWorkloadNames()
	}
	names, _ := utils.WorkloadNamesOf(&object)
	return names
}

// managedNodeAddress answers the worker's real address when the singleton
// ControlPlane names a managed control plane, and false otherwise -- including
// when the singleton or the worker Node cannot be read, since an operator that
// cannot tell falls back to the address that has always worked for a control
// plane this cluster hosts.
func (w *Workload) managedNodeAddress(ctx context.Context, worker, namespace string) (string, bool) {
	cp, err := utils.FindControlPlane(ctx, w.Client, namespace)
	if err != nil || cp.Spec.Source.Managed == nil {
		return "", false
	}

	var node corev1.Node
	if err := w.Get(ctx, client.ObjectKey{Name: worker}, &node); err != nil {
		return "", false
	}
	for _, addr := range node.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP && addr.Address != "" {
			return fmt.Sprintf("%s:5000", addr.Address), true
		}
	}
	return "", false
}

// LabelWorker puts one worker into a cluster's storage plane and rewrites the
// per-slot labels of every node on it.
//
// Rebuilding the label set from a failed List is the failure mode that matters: an
// empty result read as "no slots are desired" would delete every storage-node-uuid
// label from every worker and break CSI topology across the cluster. The reconcile
// aborts on a List error rather than proceeding with a partial view (§5.2).
func (w *Workload) LabelWorker(ctx context.Context, namespace, cluster, worker string) error {
	desired, err := w.desiredSlotLabels(ctx, namespace, cluster, worker)
	if err != nil {
		return err
	}
	return w.applyWorkerLabels(ctx, namespace, cluster, worker, desired, false)
}

// AnnotationPreparedByMigrate is on a worker a Migrate put into a cluster's
// storage plane ahead of the node it moves there, and names that cluster as
// namespace/name. It is what lets the label be taken off again when no node
// came (ReleasePreparedWorkers), and only a label a Migrate wrote: a worker
// labeled by anything else does not carry it.
//
// It is on the worker and not on the operation. Whether a worker still needs
// the label is a question about the cluster, and an operation that answers it
// when it ends answers it beside every other operation ending then: two
// Migrates aimed at one worker each handed the label to the other, or one
// handed it to an operation that had already looked, and the worker kept it
// (review of simplyblock-operator#1323).
const AnnotationPreparedByMigrate = "storage.simplyblock.io/prepared-by-migrate"

// preparedFor is the value of AnnotationPreparedByMigrate for one cluster.
func preparedFor(namespace, cluster string) string {
	return namespace + "/" + cluster
}

// LabelTarget is LabelWorker for the target of a Migrate that no node has
// moved onto yet. Where this write is the one that puts the worker into the
// storage plane, it says so on the worker in the same write
// (AnnotationPreparedByMigrate), so the mark exists exactly when a Migrate
// wrote the label: a worker somebody labeled a moment before is not marked,
// and a write that fails leaves neither.
func (w *Workload) LabelTarget(ctx context.Context, namespace, cluster, worker string) error {
	desired, err := w.desiredSlotLabels(ctx, namespace, cluster, worker)
	if err != nil {
		return err
	}
	return w.applyWorkerLabels(ctx, namespace, cluster, worker, desired, true)
}

// TargetLabeled reports whether a worker carries the cluster's storage-plane
// label as the API server has it. Preparing asks before it is through: its own
// label write goes by the cache and writes nothing where the cache shows the
// label, and a release that removed the label a moment before is not in the
// cache yet. The pod Preparing found Ready is then one the DaemonSet is about
// to remove (second review of simplyblock-operator#1323).
func (w *Workload) TargetLabeled(ctx context.Context, cluster, worker string) (bool, error) {
	var node corev1.Node
	if err := w.fresh().Get(ctx, client.ObjectKey{Name: worker}, &node); err != nil {
		return false, fmt.Errorf("read worker %s: %w", worker, err)
	}
	return w.carriesStoragePlane(&node, cluster), nil
}

// fresh is the reader for a decision that must not go by a cache that is
// behind: the API server where there is a reader for it, the client otherwise.
func (w *Workload) fresh() client.Reader {
	if w.Uncached != nil {
		return w.Uncached
	}
	return w.Client
}

// KeepTarget takes the mark of a Migrate's preparation off a worker and leaves
// its label, and reports whether the worker is in the storage plane. Relocating
// calls it before it makes the restart aimed at the target: from there on the
// agent the restart is aimed at must stay, and the label is ReleaseWorker's to
// remove once a node has moved.
//
// Not at the end of Preparing. The step is Preparing until its advance is
// stored, and it runs again when that write is refused or the operator
// restarts. With the mark gone by then, the second run found the label and
// marked nothing, and a Migrate that then ended in Preparing left a label
// nothing would remove.
//
// The worker is read from the API server and written back at the version it
// was read at. Read from the cache, a mark that was not in it yet was left on
// the worker, and the release took the label from under a restart when the
// Migrate then failed; and a write that does not name the version can land
// after a release that removed the label, and say the worker was kept.
//
// A worker that is not in the storage plane is put back into it and reported
// as not kept: the release removed the label between the end of Preparing and
// here, and the caller waits a pass before it restarts a node onto a worker
// whose agent is starting again. The label is put back with the mark, as
// Preparing writes it. No restart has been made, so a Migrate that ends while
// it waits here has still only prepared the worker, and a label without the
// mark is one nothing removes (simplyblock-operator#1321). The next pass takes
// the mark off on its way to the restart. It is written onto the worker as it
// was read here, at that version, and not through LabelTarget: that one reads
// the cache, which may still show the label, and would write nothing. A worker
// no node of the cluster is on has no slot labels of the cluster to rewrite.
func (w *Workload) KeepTarget(ctx context.Context, namespace, cluster, worker string) (bool, error) {
	var node corev1.Node
	if err := w.fresh().Get(ctx, client.ObjectKey{Name: worker}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			// The restart reports a target that does not exist.
			return true, nil
		}
		return false, fmt.Errorf("read worker %s: %w", worker, err)
	}
	if !w.carriesStoragePlane(&node, cluster) {
		if node.Labels == nil {
			node.Labels = map[string]string{}
		}
		// As in applyWorkerLabels: only a worker that was in no storage plane
		// is marked.
		if node.Labels[atlaskube.LabelStorageNodeSet] == "" {
			if node.Annotations == nil {
				node.Annotations = map[string]string{}
			}
			node.Annotations[AnnotationPreparedByMigrate] = preparedFor(namespace, cluster)
		}
		node.Labels[atlaskube.LabelStorageNodeSet] = cluster
		if err := w.Update(ctx, &node); err != nil {
			return false, fmt.Errorf("label worker %s into the storage plane again: %w", worker, err)
		}
		return false, nil
	}
	return true, w.unmark(ctx, namespace, cluster, &node)
}

// PastPreparation takes the mark of a Migrate's preparation off a worker a
// node of the cluster was found running on, and changes nothing else about it.
//
// Relocating ends without a restart when the control plane already has the
// node online on the target. The node's object still names the worker it left
// until the operation re-points it, so the release does not count the target
// as a worker a node is on, and a Migrate that failed in between had the label
// taken from under the running node. Read and written like KeepTarget.
func (w *Workload) PastPreparation(ctx context.Context, namespace, cluster, worker string) error {
	var node corev1.Node
	if err := w.fresh().Get(ctx, client.ObjectKey{Name: worker}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read worker %s: %w", worker, err)
	}
	return w.unmark(ctx, namespace, cluster, &node)
}

// unmark removes the cluster's mark from a worker as it was just read, at the
// version it was read at, and writes nothing where the worker carries none.
func (w *Workload) unmark(ctx context.Context, namespace, cluster string, worker *corev1.Node) error {
	if worker.Annotations[AnnotationPreparedByMigrate] != preparedFor(namespace, cluster) {
		return nil
	}
	delete(worker.Annotations, AnnotationPreparedByMigrate)
	if err := w.Update(ctx, worker); err != nil {
		return fmt.Errorf("record that worker %s is past its preparation: %w", worker.Name, err)
	}
	return nil
}

// AwaitsEnrollment reports whether a worker that does not carry the cluster's
// storage-plane label yet is one a node of the cluster is on, as the API
// server has it and not as the informer cache does.
//
// Enrolling is decided from a list of the cluster's nodes, and that list comes
// from the cache. A relocation re-points a node and releases the worker it
// left within one pass; a workload pass that still holds the node as it was
// then puts the label straight back on the worker that was just released, and
// nothing takes it off again: the agent pod returned to a worker no node was on
// and stayed (lab, 2026-12-15, the first of three relocations at once). A
// worker already enrolled is not asked about: its release is ReleaseWorker's.
func (w *Workload) AwaitsEnrollment(
	ctx context.Context, namespace, cluster, worker string,
) (bool, error) {
	var node corev1.Node
	if err := w.Get(ctx, client.ObjectKey{Name: worker}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			// LabelWorker reports a worker that does not exist.
			return true, nil
		}
		return false, fmt.Errorf("read worker %s: %w", worker, err)
	}
	if w.carriesStoragePlane(&node, cluster) || w.Uncached == nil {
		return true, nil
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := w.Uncached.List(ctx, &nodes, client.InNamespace(namespace)); err != nil {
		return false, fmt.Errorf("list the cluster's nodes: %w", err)
	}
	for i := range nodes.Items {
		item := &nodes.Items[i]
		if item.Spec.ClusterRef == cluster && item.Spec.WorkerNode == worker && item.DeletionTimestamp.IsZero() {
			return true, nil
		}
	}
	return false, nil
}

// ReleaseWorker removes a cluster's storage-plane labels from the worker a node
// has just left, and only when no other node of that cluster remains on it.
//
// Removing them from a worker that still hosts a node would unschedule it, which
// is why the emptiness check is here rather than at the call site: a relocation
// off a two-socket host leaves the second socket behind.
func (w *Workload) ReleaseWorker(
	ctx context.Context, namespace, cluster string, moved *simplyblockv1alpha2.StorageNode,
) error {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := w.List(ctx, &nodes, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list the cluster's nodes: %w", err)
	}

	// The worker the node left is simply one that carries the cluster's label
	// and that no node of the cluster is on any more. Counting the occupied
	// workers and stripping the rest finds it without having to remember where
	// the node used to be.
	//
	// The moved node is taken from the caller, who has just re-pointed it, and
	// not from the list: the list answers from the informer cache, which may
	// still hold the node as it was before the re-point. Decided from that copy,
	// the release strips the worker the node went to, which unschedules the
	// agent pod the DaemonSet runs there, and leaves the worker it left labeled.
	// Talos lab, 2026-11-12: the target's agent pod was deleted and recreated at
	// every promote, and the node read unreachable for the ~50 s its init
	// containers took to bring the new pod up.
	occupied := map[string]struct{}{moved.Spec.WorkerNode: {}}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Spec.ClusterRef != cluster || node.Name == moved.Name {
			continue
		}
		occupied[node.Spec.WorkerNode] = struct{}{}
	}

	var workers corev1.NodeList
	if err := w.List(ctx, &workers); err != nil {
		return fmt.Errorf("list the Kubernetes workers: %w", err)
	}
	for i := range workers.Items {
		worker := &workers.Items[i]
		if _, still := occupied[worker.Name]; still {
			continue
		}
		if !w.carriesStoragePlane(worker, cluster) {
			continue
		}
		if err := w.stripStoragePlane(ctx, worker, cluster); err != nil {
			return err
		}
	}
	return nil
}

// ReleasePreparedWorkers takes out of a cluster's storage plane every worker a
// Migrate put there (AnnotationPreparedByMigrate) that nothing needs there any
// more, and reports how many such workers are still waited on.
//
// Preparing labels the target, and the label is what starts the agent pod
// there. Nothing else takes it off a worker no node was ever on: ReleaseWorker
// runs when a node has moved. A target that cannot run a node, one with no
// devices, was left with the label and an agent pod failing its init container
// for good (simplyblock-operator#1321).
//
// It is the workload pass that asks, for the whole cluster, and not the
// operation that ends. Passes of one cluster run one at a time, so the answer
// is given once where the operations gave one each.
//
// A marked worker keeps the label, and its mark, while a Migrate that has not
// ended is aimed at it: one that is preparing waits on the agent the label
// starts, and one still queued would only label the worker again. A deleted
// operation counts until its object is gone, since it is still being unwound.
//
// A marked worker a node of the cluster names keeps the label and loses the
// mark: the label is that node's now. A node that is being deleted counts
// here, where AwaitsEnrollment skips it. That one decides whether to start an
// agent for a node, and this one whether to take a running agent away, which
// the node's removal still talks to.
//
// A Migrate counts when its node is of this cluster. Another cluster's Migrate
// aimed at a worker of the same name holds that cluster's label and not this
// one's. One whose node is gone can be named for no cluster: it counts for
// each, until it has ended, which its reconciler sees to, and its end wakes
// the pass of every cluster of the namespace.
//
// The marked workers are taken from the cache. The pass runs on every change
// of a node, an operation, or a pod of the cluster, and most find no worker
// marked: asking the API server for the workers each time is a request per
// pass for nothing. A mark the cache does not show yet is not lost by that,
// because the mark arriving in the cache wakes this pass again (the worker
// watch of the workload controller, markedAsPreparedNow). A mark the cache
// still shows after it went costs the reads below and changes nothing: the
// worker is read from the API server before it is written.
//
// The nodes and the operations are read from the API server where that is
// possible. Both decide on something that happened a moment ago: the
// operation that ended is what woke this pass, and a node re-pointed onto the
// worker is the one case in which removing the label takes a running agent
// away.
//
// The worker is read there too, after the others, and written back with the
// version it was read at. A Migrate that starts between this pass's reading
// of the operations and its write labels the worker first, and if its label
// write changed nothing, the worker is labeled again by the next pass of that
// operation's Preparing, which labels on every pass.
//
// Only the selector label goes, with the mark. A worker no node of the cluster
// was on carries no slot key of that cluster, and the slot keys it does carry
// are another cluster's.
func (w *Workload) ReleasePreparedWorkers(ctx context.Context, namespace, cluster string) (int, error) {
	reader := w.fresh()
	var workers corev1.NodeList
	if err := w.List(ctx, &workers, client.MatchingLabels{atlaskube.LabelStorageNodeSet: cluster}); err != nil {
		return 0, fmt.Errorf("list the cluster's storage workers: %w", err)
	}
	var marked []string
	for i := range workers.Items {
		if workers.Items[i].Annotations[AnnotationPreparedByMigrate] == preparedFor(namespace, cluster) {
			marked = append(marked, workers.Items[i].Name)
		}
	}
	if len(marked) == 0 {
		return 0, nil
	}

	var nodes simplyblockv1alpha2.StorageNodeList
	if err := reader.List(ctx, &nodes, client.InNamespace(namespace)); err != nil {
		return 0, fmt.Errorf("list the cluster's nodes: %w", err)
	}
	hosts := map[string]bool{}
	clusterOf := make(map[string]string, len(nodes.Items))
	for i := range nodes.Items {
		clusterOf[nodes.Items[i].Name] = nodes.Items[i].Spec.ClusterRef
		if nodes.Items[i].Spec.ClusterRef == cluster {
			hosts[nodes.Items[i].Spec.WorkerNode] = true
		}
	}
	var operations simplyblockv1alpha2.StorageNodeOpsList
	if err := reader.List(ctx, &operations, client.InNamespace(namespace)); err != nil {
		return 0, fmt.Errorf("list the node operations: %w", err)
	}
	awaited := map[string]bool{}
	for i := range operations.Items {
		op := &operations.Items[i]
		if op.Spec.Action != simplyblockv1alpha2.StorageNodeOpsActionMigrate || terminalOps(op.Status.Phase) {
			continue
		}
		if of, known := clusterOf[op.Spec.NodeRef]; known && of != cluster {
			continue
		}
		awaited[op.Spec.MigrateParams().TargetWorkerNode] = true
	}

	waiting := 0
	for _, name := range marked {
		if awaited[name] && !hosts[name] {
			waiting++
			continue
		}
		var worker corev1.Node
		if err := reader.Get(ctx, client.ObjectKey{Name: name}, &worker); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return waiting, fmt.Errorf("read worker %s: %w", name, err)
		}
		if worker.Annotations[AnnotationPreparedByMigrate] != preparedFor(namespace, cluster) {
			continue
		}
		delete(worker.Annotations, AnnotationPreparedByMigrate)
		if !hosts[name] && w.carriesStoragePlane(&worker, cluster) {
			delete(worker.Labels, atlaskube.LabelStorageNodeSet)
		}
		if err := w.Update(ctx, &worker); err != nil {
			return waiting, fmt.Errorf("remove worker %s from cluster %s's storage plane: %w", name, cluster, err)
		}
	}
	return waiting, nil
}

// desiredSlotLabels is the per-slot label set one worker should carry for one
// cluster: a key per slot that has come online at least once, valued with the
// backend node filling it.
func (w *Workload) desiredSlotLabels(
	ctx context.Context, namespace, cluster, worker string,
) (map[string]string, error) {
	var clusterObject simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: namespace, Name: cluster}
	if err := w.Get(ctx, key, &clusterObject); err != nil {
		return nil, fmt.Errorf("read cluster %s: %w", cluster, err)
	}
	if clusterObject.Status.UUID == "" {
		// A cluster the control plane has not created has no UUID, so the keys its
		// nodes will carry are not derivable yet. The DaemonSet selector is still
		// applied, which is what gets a pod onto the worker in the first place.
		return map[string]string{}, nil
	}

	var nodes simplyblockv1alpha2.StorageNodeList
	if err := w.List(ctx, &nodes, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list the cluster's nodes: %w", err)
	}

	desired := map[string]string{}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Spec.ClusterRef != cluster || node.Spec.WorkerNode != worker {
			continue
		}
		// A removed node keeps its UUID and runs in no slot. The slot's label
		// is its replacement's to write.
		if node.Status.UUID == "" || node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
			continue
		}
		slot := int32(0)
		if node.Spec.Slot != nil {
			slot = *node.Spec.Slot
		}
		desired[fmt.Sprintf("%s.%d", clusterObject.Status.UUID, slot)] = node.Status.UUID
	}
	return desired, nil
}

// applyWorkerLabels writes the DaemonSet selector and the slot labels onto one
// worker, and removes the slot keys of this cluster that are no longer wanted.
//
// A slot key belonging to another simplyblock cluster is left alone: a worker may
// host nodes of more than one, and this pass owns only the cluster it was called
// for.
//
// prepared says the worker is the target of a Migrate that no node has moved
// onto yet (LabelTarget). The selector label such a call adds to a worker that
// carried none is marked as a Migrate's (AnnotationPreparedByMigrate) in the
// same write. Any other call is
// made for a node the worker hosts, and takes the mark off: the label is that
// node's from then on.
func (w *Workload) applyWorkerLabels(
	ctx context.Context, namespace, cluster, worker string, desired map[string]string, prepared bool,
) error {
	var node corev1.Node
	if err := w.Get(ctx, client.ObjectKey{Name: worker}, &node); err != nil {
		return fmt.Errorf("read worker %s: %w", worker, err)
	}
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}

	var clusterObject simplyblockv1alpha2.StorageCluster
	if err := w.Get(ctx, client.ObjectKey{Namespace: namespace, Name: cluster}, &clusterObject); err != nil {
		return fmt.Errorf("read cluster %s: %w", cluster, err)
	}

	changed := false
	if before := node.Labels[atlaskube.LabelStorageNodeSet]; before != cluster {
		node.Labels[atlaskube.LabelStorageNodeSet] = cluster
		changed = true
		// Only a worker that was in no storage plane. One that carried another
		// cluster's label is not this Migrate's to take out of every plane
		// again: released, it would be in neither.
		if prepared && before == "" {
			if node.Annotations == nil {
				node.Annotations = map[string]string{}
			}
			node.Annotations[AnnotationPreparedByMigrate] = preparedFor(namespace, cluster)
		}
	}
	if !prepared && node.Annotations[AnnotationPreparedByMigrate] == preparedFor(namespace, cluster) {
		delete(node.Annotations, AnnotationPreparedByMigrate)
		changed = true
	}

	if uuid := clusterObject.Status.UUID; uuid != "" {
		for key, value := range node.Labels {
			if !strings.HasPrefix(key, atlaskube.LabelStorageNodeUUIDPrefix) {
				continue
			}
			slot := strings.TrimPrefix(key, atlaskube.LabelStorageNodeUUIDPrefix)
			separator := strings.LastIndex(slot, ".")
			if separator < 0 || slot[:separator] != uuid {
				continue
			}
			if desired[slot] != value {
				delete(node.Labels, key)
				changed = true
			}
		}
		for slot, uuid := range desired {
			key := atlaskube.LabelStorageNodeUUIDPrefix + slot
			if node.Labels[key] != uuid {
				node.Labels[key] = uuid
				changed = true
			}
		}
	}

	if !changed {
		return nil
	}
	return w.Update(ctx, &node)
}

// carriesStoragePlane reports whether a worker is labeled into this cluster's
// storage plane.
func (w *Workload) carriesStoragePlane(worker *corev1.Node, cluster string) bool {
	return worker.Labels[atlaskube.LabelStorageNodeSet] == cluster
}

// stripStoragePlane takes a worker out of the storage plane, selector and slot
// keys together.
func (w *Workload) stripStoragePlane(
	ctx context.Context, worker *corev1.Node, cluster string,
) error {
	delete(worker.Labels, atlaskube.LabelStorageNodeSet)
	for key := range worker.Labels {
		if strings.HasPrefix(key, atlaskube.LabelStorageNodeUUIDPrefix) {
			delete(worker.Labels, key)
		}
	}
	if err := w.Update(ctx, worker); err != nil {
		return fmt.Errorf("remove worker %s from cluster %s's storage plane: %w",
			worker.Name, cluster, err)
	}
	return nil
}

// PodReady reports whether the node agent's pod on one worker is running and
// ready.
func (w *Workload) PodReady(
	ctx context.Context, namespace, cluster, worker string,
) (bool, error) {
	pod, found, err := w.agentPodOn(ctx, namespace, cluster, worker)
	if err != nil || !found {
		return false, err
	}
	if pod.Status.Phase != corev1.PodRunning {
		return false, nil
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue, nil
		}
	}
	return false, nil
}

// PodNotReadyBecause says what keeps the worker's storage node API pod from
// being Ready, for a wait on it to report: the container that is failing and
// the reason the kubelet gives. A Migrate whose target's agent could not start
// (its init container ended on a leftover device, lab 2026-12-15) said only
// that it was waiting on Preparing until it ran out of time; why was in the
// pod's init log alone.
func (w *Workload) PodNotReadyBecause(
	ctx context.Context, namespace, cluster, worker string,
) (string, error) {
	pod, found, err := w.agentPodOn(ctx, namespace, cluster, worker)
	if err != nil {
		return "", err
	}
	if !found {
		return "the worker has no storage node API pod yet", nil
	}
	statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...),
		pod.Status.ContainerStatuses...)
	for _, status := range statuses {
		switch {
		case status.State.Waiting != nil && status.State.Waiting.Reason != "" &&
			status.State.Waiting.Reason != "PodInitializing" && status.State.Waiting.Reason != "ContainerCreating":
			return fmt.Sprintf("container %s is waiting: %s (restarted %d times)",
				status.Name, status.State.Waiting.Reason, status.RestartCount), nil
		case status.State.Terminated != nil && status.State.Terminated.ExitCode != 0:
			return fmt.Sprintf("container %s ended with exit code %d (restarted %d times)",
				status.Name, status.State.Terminated.ExitCode, status.RestartCount), nil
		}
	}
	return fmt.Sprintf("pod %s is %s and not Ready", pod.Name, pod.Status.Phase), nil
}

// SpdkPodGone reports whether the SPDK pod has left the worker, which is what a
// maintenance window waits for once it has released the budget.
//
// It is the SPDK pod rather than the node agent's, and the distinction is the
// whole of §10's correctness. The agent runs in a DaemonSet, and a DaemonSet pod
// is one `kubectl drain --ignore-daemonsets` never evicts, the controller puts
// straight back on every labeled worker, and a rebooting host leaves Running in
// the API because DaemonSet pods tolerate unreachable forever. Waiting for it is
// waiting for something no drain, no reboot, and no window can bring about. The
// SPDK pod is the opposite: the control plane creates it and deletes it, its
// graceful shutdown ends in that deletion, and its absence is exactly what "the
// SPDK process is off this host" means.
//
// Regression: 2026-09-29-maintenance-waits-on-the-node-agent.
func (w *Workload) SpdkPodGone(
	ctx context.Context, namespace, worker string,
) (bool, error) {
	pods, err := w.podsMatching(ctx, namespace, worker,
		map[string]string{utils.LabelRole: utils.LabelSpdkProxyRole})
	return len(pods) == 0, err
}

// agentPodOn finds the node agent's pod scheduled onto one worker.
func (w *Workload) agentPodOn(
	ctx context.Context, namespace, cluster, worker string,
) (*corev1.Pod, bool, error) {
	pods, err := w.podsMatching(ctx, namespace, worker, map[string]string{
		atlaskube.LabelApp:            atlaskube.AppStorageNode,
		atlaskube.LabelStorageNodeSet: cluster,
	})
	if err != nil || len(pods) == 0 {
		return nil, false, err
	}
	return &pods[0], true, nil
}

// evictionTargets are the pods a maintenance window holds on the worker being
// drained, each named by the labels that select it.
//
// The SPDK pod is the one the window is about. The control plane's own two are
// here because a shutdown needs the control plane it is talking to: losing the
// management API or a FoundationDB process while the node is going down leaves
// the window with nothing to ask, which is what the operator saw on 2026-09-29
// when its shutdown took a connection refused from the webAPI mid-flight.
//
// The pNFS metadata server is here because every pNFS client in the cluster goes
// through it: evicting it stalls them all until a new one has booted and ended
// its grace period, which a drain must not cost while the control plane has not
// yet agreed to the maintenance.
//
// The node agent's DaemonSet pod is deliberately absent. A budget over it holds
// no drain, and the agent is what the window needs answering in AwaitingHost.
var evictionTargets = append([]labels.Selector{managementAPIPods}, waitingTargets...)

// waitingTargets are the pods a window holds from the moment its worker is
// cordoned, before it has been admitted: everything in evictionTargets but the
// management API pod.
//
// A pod a window holds is left out of the management API's own budget, which
// counts it toward the replicas all the same and so allows no eviction of the
// other replica while it is held. A shutdown is worth that, and a window that is
// waiting its turn has no shutdown. Held there too, one replica sat on a
// cordoned worker of a failure domain that was not admitted and the other on a
// worker of the domain that was: the admitted worker's drain waited for a
// replica that stayed held until that very drain had finished, and neither
// moved (OpenShift, 2026-12-01, a MachineConfigPool cordoning workers of two
// failure domains at once). While it waits, the pod is under the management
// API's budget like its sibling, and a drain moves one of them at a time.
var waitingTargets = []labels.Selector{
	labels.SelectorFromSet(labels.Set{utils.LabelRole: utils.LabelSpdkProxyRole}),
	labels.SelectorFromSet(labels.Set{utils.LabelFDBClusterName: controlplane.ComponentFDBCluster}),
	mdsPods,
}

// managementAPIPods selects the management API's pods.
var managementAPIPods = labels.SelectorFromSet(labels.Set{atlaskube.LabelApp: controlplane.ComponentWebAPI})

// mdsPods selects every pNFS metadata server pod, by the cluster label only they
// carry.
var mdsPods = func() labels.Selector {
	req, err := labels.NewRequirement(utils.LabelMDSClusterID, selection.Exists, nil)
	if err != nil {
		panic(err)
	}
	return labels.NewSelector().Add(*req)
}()

// podsMatching lists the pods on one worker that carry every given label,
// skipping any that is already on its way out.
func (w *Workload) podsMatching(
	ctx context.Context, namespace, worker string, set map[string]string,
) ([]corev1.Pod, error) {
	return w.podsSelected(ctx, namespace, worker, labels.SelectorFromSet(set))
}

// podsSelected lists the pods on one worker that the selector matches, skipping
// any that is already on its way out.
func (w *Workload) podsSelected(
	ctx context.Context, namespace, worker string, selector labels.Selector,
) ([]corev1.Pod, error) {
	var pods corev1.PodList
	err := w.List(ctx, &pods,
		client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: selector})
	if err != nil {
		return nil, fmt.Errorf("list the pods matching %v: %w", selector, err)
	}
	on := make([]corev1.Pod, 0, len(pods.Items))
	for i := range pods.Items {
		if pods.Items[i].Spec.NodeName == worker && pods.Items[i].DeletionTimestamp.IsZero() {
			on = append(on, pods.Items[i])
		}
	}
	return on, nil
}

// PublishedInDNS reports whether the worker's per-pod DNS name is in the headless
// Service's EndpointSlice, which is what the control plane resolves node_address
// through.
//
// The read is uncached for the reason the type's doc comment states.
func (w *Workload) PublishedInDNS(
	ctx context.Context, namespace, cluster, worker string,
) (bool, error) {
	reader := client.Reader(w.Client)
	if w.Uncached != nil {
		reader = w.Uncached
	}

	var slice discoveryv1.EndpointSlice
	key := client.ObjectKey{
		Namespace: namespace,
		Name:      atlaskube.StorageNodeSetAPIEndpointSliceName(cluster),
	}
	if err := reader.Get(ctx, key, &slice); err != nil {
		if apierrors.IsNotFound(err) {
			// The slice is written by the same reconcile that labels the worker,
			// so its absence is "not yet" rather than an error.
			return false, nil
		}
		return false, fmt.Errorf("read the storage-node API EndpointSlice: %w", err)
	}

	wanted := w.workloadNames(ctx, namespace, cluster).Hostname(worker)
	for i := range slice.Endpoints {
		endpoint := &slice.Endpoints[i]
		if endpoint.Hostname != nil && *endpoint.Hostname == wanted &&
			len(endpoint.Addresses) > 0 {
			return true, nil
		}
	}

	// Which of the two it is matters, and the two have different causes: a worker
	// absent from the slice means it has not been published, and one present
	// without an address means the pod has no IP yet.
	published := make([]string, 0, len(slice.Endpoints))
	for i := range slice.Endpoints {
		name := "<unnamed>"
		if slice.Endpoints[i].Hostname != nil {
			name = *slice.Endpoints[i].Hostname
		}
		published = append(published, fmt.Sprintf("%s=%v", name, slice.Endpoints[i].Addresses))
	}
	logf.FromContext(ctx).V(1).Info("the target worker is not published in the storage-node API EndpointSlice",
		"want", wanted, "resourceVersion", slice.ResourceVersion, "published", published)
	return false, nil
}

// HostAnswers reports whether the worker's storage-node API is reachable, which is
// the one read in this package with no streamed counterpart: it is a Kubernetes-
// side check against a pod rather than a control-plane object (§4.4).
func (w *Workload) HostAnswers(ctx context.Context, namespace, cluster, worker string) (bool, error) {
	probe := utils.StorageNodeAPIReachable
	if w.Probe != nil {
		probe = w.Probe
	}
	tls := w.TLS.Settings(ctx)
	if err := probe(
		ctx, worker, namespace, w.workloadNames(ctx, namespace, cluster), tls.Enabled, tls.Mutual,
	); err != nil {
		logf.FromContext(ctx).V(1).Info("the worker's storage-node API does not answer yet",
			"worker", worker, "err", err.Error())
		return false, nil
	}
	return true, nil
}

// BlockEviction labels every pod on the worker that a drain would evict and
// creates a budget that allows no disruption, so `kubectl drain` blocks on it
// while the backend node is being taken down gracefully (§10).
//
// Nothing to label is not an error: a window re-entering the step after the
// shutdown has already deleted the SPDK pod is further along than it thought,
// and the budget still goes up so a pod that comes back is covered.
//
// The budget goes up before the first label. The control plane's budgets over
// the FoundationDB and management API pods exclude the label, so that no pod is
// selected by two budgets, which the eviction API refuses outright. A labeled pod
// is therefore held by this budget or by none, and labeling first would hand it
// to the drain's next retry.
func (w *Workload) BlockEviction(
	ctx context.Context, namespace, cluster, worker string,
) error {
	return w.blockEvictionOf(ctx, namespace, cluster, worker, evictionTargets)
}

// BlockEvictionWhileWaiting is BlockEviction for a window that has not been
// admitted: the same budget over waitingTargets, which leaves the management
// API pod to its own budget until the window shuts its node down.
func (w *Workload) BlockEvictionWhileWaiting(
	ctx context.Context, namespace, cluster, worker string,
) error {
	return w.blockEvictionOf(ctx, namespace, cluster, worker, waitingTargets)
}

func (w *Workload) blockEvictionOf(
	ctx context.Context, namespace, cluster, worker string, targets []labels.Selector,
) error {
	if err := w.blockBudget(ctx, namespace, cluster, worker); err != nil {
		return err
	}
	for _, selector := range targets {
		pods, err := w.podsSelected(ctx, namespace, worker, selector)
		if err != nil {
			return err
		}
		for i := range pods {
			pod := &pods[i]
			if pod.Labels[maintenanceLabel] == worker {
				continue
			}
			patch := client.MergeFrom(pod.DeepCopy())
			if pod.Labels == nil {
				pod.Labels = map[string]string{}
			}
			pod.Labels[maintenanceLabel] = worker
			if err := w.Patch(ctx, pod, patch); err != nil {
				return fmt.Errorf("label pod %s on worker %s: %w", pod.Name, worker, err)
			}
		}
	}
	return nil
}

// AllowEviction removes the budget, which is what lets the drain the window was
// holding proceed.
//
// Removing rather than relaxing to one disruption, because the budget covers
// several pods and one of them has no replacement. A budget at maxUnavailable=1
// permits the first eviction and then reads zero allowed disruptions until the
// evicted pod is healthy again, and the SPDK pod is owned by nothing, so nothing
// reschedules it: the drain this step just released would block on the budget
// for the rest of the window.
//
// The labels come off first. A pod the control plane's budgets also cover goes
// back under them as its label goes, and only then does this budget go: in the
// other order the pod would be under neither for a moment, and on a converged
// worker the FoundationDB window may still be holding it.
func (w *Workload) AllowEviction(
	ctx context.Context, namespace, cluster, worker string,
) error {
	if err := w.unlabelHeld(ctx, namespace, worker); err != nil {
		return err
	}
	return w.deleteBudget(ctx, namespace, cluster, worker)
}

// ClearEvictionBudget removes the budget and the label the window put in place, so
// the worker is drainable by the ordinary rules again.
//
// A budget left behind by a crashed operator is what would make a worker
// undrainable forever, which is why this runs from the window's terminal step
// rather than only from its success.
//
// The labels come off before the budget goes, for the reason AllowEviction
// gives.
func (w *Workload) ClearEvictionBudget(
	ctx context.Context, namespace, cluster, worker string,
) error {
	if err := w.unlabelHeld(ctx, namespace, worker); err != nil {
		return err
	}
	return w.deleteBudget(ctx, namespace, cluster, worker)
}

// unlabelHeld removes the window's label from every pod carrying it for the
// worker.
//
// The pods are found by the label rather than by the selectors that put it
// there, so one rescheduled out from under a target selector is still
// unlabeled. A label nothing takes off is what a later window's budget would
// select by accident, and what the control plane's budgets would go on
// excluding.
func (w *Workload) unlabelHeld(ctx context.Context, namespace, worker string) error {
	return w.unlabelHeldAmong(ctx, namespace, worker, labels.Everything())
}

// LeaveManagementAPI removes the window's label from the management API pod on
// the worker and leaves every other pod held, which puts that one pod back
// under the management API's own budget. It is what a window does while it
// waits its turn (waitingTargets), for a pod something labeled before it.
func (w *Workload) LeaveManagementAPI(ctx context.Context, namespace, worker string) error {
	return w.unlabelHeldAmong(ctx, namespace, worker, managementAPIPods)
}

// unlabelHeldAmong is unlabelHeld for the pods the selector matches.
func (w *Workload) unlabelHeldAmong(
	ctx context.Context, namespace, worker string, among labels.Selector,
) error {
	held, _ := labels.SelectorFromSet(labels.Set{maintenanceLabel: worker}).Requirements()
	var pods corev1.PodList
	err := w.List(ctx, &pods, client.InNamespace(namespace),
		client.MatchingLabelsSelector{Selector: among.Add(held...)})
	if err != nil {
		return fmt.Errorf("list the pods held by worker %s's window: %w", worker, err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		patch := client.MergeFrom(pod.DeepCopy())
		delete(pod.Labels, maintenanceLabel)
		// A pod the drain evicted since the list has nothing left to unlabel.
		if err := w.Patch(ctx, pod, patch); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("unlabel pod %s on worker %s: %w", pod.Name, worker, err)
		}
	}
	return nil
}

// blockBudget creates or tightens the per-worker budget to allow no disruption.
func (w *Workload) blockBudget(
	ctx context.Context, namespace, cluster, worker string,
) error {
	desired := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maintenanceBudgetName(cluster, worker),
			Namespace: namespace,
			Labels: map[string]string{
				atlaskube.LabelApp:            atlaskube.AppStorageNode,
				atlaskube.LabelStorageNodeSet: cluster,
			},
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: &intstr.IntOrString{Type: intstr.Int, IntVal: 0},
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{maintenanceLabel: worker},
			},
		},
	}

	var existing policyv1.PodDisruptionBudget
	key := client.ObjectKeyFromObject(desired)
	err := w.Get(ctx, key, &existing)
	if apierrors.IsNotFound(err) {
		if err := w.Create(ctx, desired); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create the maintenance budget for worker %s: %w", worker, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the maintenance budget for worker %s: %w", worker, err)
	}

	if existing.Spec.MaxUnavailable != nil && existing.Spec.MaxUnavailable.IntVal == 0 {
		return nil
	}
	patch := client.MergeFrom(existing.DeepCopy())
	existing.Spec.MaxUnavailable = desired.Spec.MaxUnavailable
	existing.Spec.Selector = desired.Spec.Selector
	if err := w.Patch(ctx, &existing, patch); err != nil {
		return fmt.Errorf("tighten the maintenance budget for worker %s: %w", worker, err)
	}
	return nil
}

// deleteBudget removes the per-worker budget, and a budget that is not there is
// the state it is asked for.
func (w *Workload) deleteBudget(
	ctx context.Context, namespace, cluster, worker string,
) error {
	budget := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{
		Name:      maintenanceBudgetName(cluster, worker),
		Namespace: namespace,
	}}
	if err := w.Delete(ctx, budget); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete the maintenance budget for worker %s: %w", worker, err)
	}
	return nil
}

// maintenanceLabel marks the one pod a maintenance window's budget selects. It is
// the worker's own name rather than a fixed value, so two windows on two workers
// each hold their own pod and neither budget selects the other's.
const maintenanceLabel = utils.LabelMaintenanceWorker

// maintenanceBudgetName is the budget of one window. It is derived through
// atlas-lib's formula so that two long worker names cannot collide on one object
// name, which is what would make a window relax somebody else's budget.
var maintenanceBudgetFormula = atlaskube.Formula{Prefix: "sb-maintenance-"}

func maintenanceBudgetName(cluster, worker string) string {
	return maintenanceBudgetFormula.Derive(cluster, worker).Value
}
