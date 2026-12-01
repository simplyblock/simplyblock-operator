// What a StorageNode's status says about its add, for the controllers that
// have to agree on it. The node controller holds a provisioning slot until the
// add has finished, and the control-plane controller holds the task runner while
// the add is in flight. Both read the same add off the same fields, so the
// reading lives here, on the type, where neither can drift from the other and
// where a package that may not import the node controller can still reach it.

package v1alpha2

// StorageNodeStatusInCreation is the lifecycle the control plane reports for a
// node it has recorded and is still creating. It is the control plane's
// spelling and not an API enum: status.status carries its vocabulary through.
const StorageNodeStatusInCreation = "in_creation"

// AddFinished reports whether the add of this node is over.
//
// A node with no UUID has not been created at all, and one the control plane
// still reports as in_creation is being created now. Every other status is a
// node the control plane has finished with, whatever it then thinks of it: a
// node that came up and went unreachable has still had its add.
func (n *StorageNode) AddFinished() bool {
	return n.Status.UUID != "" && n.Status.Status != StorageNodeStatusInCreation
}

// AddInFlight reports whether the control plane is working on this node's add
// right now: the add has been asked for and has not finished.
//
// The add starts when the node takes its claim (Posting) and is not over when
// the node gets its UUID. The control plane records the node part of the way
// through add_node, with status in_creation, and finishes minutes later, so a
// node with a UUID that is still in_creation is in the second half of the same
// add.
//
// Three nodes that look like they are being added are not. A failed node keeps
// the step it failed in, and nothing is working on it. A node whose worker is
// away has left for AwaitingWorker, and what it waits for is the worker's
// drain and reboot. A node being deleted has no add left to finish.
func (n *StorageNode) AddInFlight() bool {
	if !n.DeletionTimestamp.IsZero() || n.Status.Phase == StorageNodePhaseFailed {
		return false
	}
	switch StorageNodeStep(n.Status.Step.State) {
	case StorageNodeStepPosting, StorageNodeStepResolving:
		return true
	case StorageNodeStepAwaitingWorker:
		return false
	}
	return n.Status.UUID != "" && !n.AddFinished()
}

// RestartInFlight reports whether the control plane is in the middle of taking
// this storage node down or bringing it back: status.status is in_shutdown or
// in_restart. Either is one call that a pod of the control plane drives from
// start to end, and a pod replaced in the middle of it leaves the node in that
// status with nothing working on it.
//
// A node being deleted reports the last status it had, and nothing restarts it.
func (n *StorageNode) RestartInFlight() bool {
	if !n.DeletionTimestamp.IsZero() {
		return false
	}
	return n.Status.Status == "in_restart" || n.Status.Status == "in_shutdown"
}
