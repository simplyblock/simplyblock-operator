// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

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

// StorageNodeStatusRemoved is the lifecycle the control plane reports for a node
// it has removed.
const StorageNodeStatusRemoved = "removed"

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

// AddUnfinished reports whether this node's worker is still on its way into the
// storage plane: the node's add has not finished, whether or not anything is
// working on it right now, and the node is not being deleted.
//
// It is wider than AddInFlight on purpose. A node queued for its slot, one
// whose worker is away, and one that failed part of the way through all leave
// a worker whose joining the storage plane (on OpenShift, its storage
// MachineConfigPool, and the drain and reboot that come with it) can still be
// under way. A node being deleted is leaving the plane instead.
func (n *StorageNode) AddUnfinished() bool {
	return n.DeletionTimestamp.IsZero() && !n.AddFinished()
}

// HoldsWorker reports whether this node still holds its place: the worker it
// names, the slot on it, the devices it lists, and its share of the cluster's
// footprint.
//
// A removed node holds none of them. Its object stays, with the worker, slot,
// devices, failure domain, and UUID it had, and the worker is free for the
// node that replaces it. Every reader that asks what a worker, a slot, or a
// cluster has asks this first, so the rule is written once: a loop over
// StorageNodes that compares the phase itself is a loop that can leave the
// rule out (TestTheRemovedPhaseIsComparedOnlyWhereListed).
//
// A node that is being removed or deleted still holds its place, because its
// backend node is on the worker until the control plane is through with it.
//
// The phase is written from the control plane's status. The status is asked as
// well, because an object converted from v1alpha1 has no phase before its first
// sync.
func (n *StorageNode) HoldsWorker() bool {
	return n.Status.Phase != StorageNodePhaseRemoved && n.Status.Status != StorageNodeStatusRemoved
}
