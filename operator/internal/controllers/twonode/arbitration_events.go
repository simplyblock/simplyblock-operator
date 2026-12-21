package twonode

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The arbitration status messages the events key on.
const (
	msgNeedsTwoNodes    = "two-node arbitration needs exactly two storage nodes"
	msgRecordUnreadable = "cannot read the arbitration record: "
	msgNoRecord         = "the control plane holds no arbitration record yet"
)

// The operations the arbitration events report.
const (
	actionFence           = "Fence"
	actionReadArbitration = "ReadArbitration"
)

// announce records on the cluster what changed between the arbitration status
// it had and the one just written: a node fenced or let go, the record turning
// unreadable or readable, the cluster losing its second node. It runs only
// after a status write, so an unchanged pass records nothing.
func (r *ArbitrationReconciler) announce(
	cluster *simplyblockv1alpha2.StorageCluster, prev, next *simplyblockv1alpha2.ArbitrationStatus,
	nodes []simplyblockv1alpha2.StorageNode,
) {
	if r.Recorder == nil {
		return
	}
	if prev == nil {
		prev = &simplyblockv1alpha2.ArbitrationStatus{}
	}
	if next == nil {
		next = &simplyblockv1alpha2.ArbitrationStatus{}
	}
	byWorker := map[string]*simplyblockv1alpha2.StorageNode{}
	for i := range nodes {
		byWorker[nodes[i].Spec.WorkerNode] = &nodes[i]
	}
	describe := func(worker string) (string, runtime.Object) {
		sn := byWorker[worker]
		if sn == nil {
			return "on worker " + worker, nil
		}
		return fmt.Sprintf("%s (%s) on worker %s", sn.Name, sn.Status.UUID, worker), sn
	}

	for _, w := range next.FencedNodes {
		if slices.Contains(prev.FencedNodes, w) {
			continue
		}
		subject, related := describe(w)
		r.Recorder.Eventf(cluster, related, corev1.EventTypeWarning, EventNodeFenced, actionFence,
			"the two-node arbiter fenced storage node %s at epoch %d (arbitration state %s); "+
				"the storage-fenced taint keeps workloads off it until the cluster is steady again",
			subject, next.Epoch, next.State)
	}
	for _, w := range prev.FencedNodes {
		if slices.Contains(next.FencedNodes, w) {
			continue
		}
		subject, related := describe(w)
		r.Recorder.Eventf(cluster, related, corev1.EventTypeNormal, EventNodeUnfenced, actionFence,
			"the two-node arbiter let storage node %s go (arbitration state %s); its storage-fenced taint is removed",
			subject, next.State)
	}

	wasUnreadable := strings.HasPrefix(prev.Message, msgRecordUnreadable)
	isUnreadable := strings.HasPrefix(next.Message, msgRecordUnreadable)
	switch {
	case isUnreadable && !wasUnreadable:
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, EventArbitrationRecordUnreadable,
			actionReadArbitration, "%s; fencing taints are left unchanged until it reads again", next.Message)
	// The needs-two-nodes status keeps the last state it had, but that pass
	// read nothing.
	case wasUnreadable && !isUnreadable && next.State != "" && next.Message != msgNeedsTwoNodes:
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, EventArbitrationRecordReadable,
			actionReadArbitration, "the arbitration record reads again (state %s, epoch %d)", next.State, next.Epoch)
	}
	// The status keeps the last verdict beside the message, so the message
	// itself is what changes, and what is announced.
	if next.Message == msgNeedsTwoNodes && prev.Message != msgNeedsTwoNodes {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, EventArbitrationNeedsTwoNodes, actionFence,
			"%s, and the cluster has %d; nothing is fenced until it has two", msgNeedsTwoNodes, len(nodes))
	}
}
