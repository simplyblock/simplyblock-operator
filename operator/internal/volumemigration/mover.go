// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// One volume's move, raised as a PersistentVolumeOps with action Migrate.
//
// Three controllers raise moves: the auto-rebalancer, a node drain, and the
// pinned-volume controller. The interface is the four things every caller
// does: start one, find its own again, read an outcome, and reap it. It stays
// an interface because the callers' tests substitute it, and because the
// callers have no business knowing how a move is represented. The registered
// VolumeMigration kind it once also raised is retired
// (design-persistentvolumeops.md §10).

package volumemigration

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// MovePhase is a move's progress, in a vocabulary of its own rather than the
// operation's phase enum.
type MovePhase string

const (
	// MovePending is a move nothing has started: admitted, holding no lock.
	MovePending MovePhase = "Pending"
	// MoveRunning is a move in flight, wherever in its own steps it is.
	MoveRunning MovePhase = "Running"
	// MoveSucceeded is a volume that moved.
	MoveSucceeded MovePhase = "Succeeded"
	// MoveFailed is one that did not.
	MoveFailed MovePhase = "Failed"
	// MoveAborted is one stopped on request, or stopped because its volume went
	// away.
	MoveAborted MovePhase = "Aborted"
)

// Terminal reports a phase the move never leaves.
func (p MovePhase) Terminal() bool {
	switch p {
	case MoveSucceeded, MoveFailed, MoveAborted:
		return true
	default:
		return false
	}
}

// Move is one volume's move.
type Move struct {
	Name string
	// Namespace is empty: the operation is cluster-scoped, and a caller reading
	// a move back carries that rather than assuming its own namespace.
	Namespace string
	PVName    string
	Phase     MovePhase
	// Message is why the phase is what it is, which a caller puts in the event
	// it raises about the move.
	Message string
	// Members is how many volumes the move carries, which is every volume of
	// the named one's NVMe-oF subsystem, because the control plane migrates a
	// subsystem as a whole. Zero means the move has not learned it yet.
	Members int
	// TargetNodeUUID is the backend identifier of the node the move is
	// headed for, which a caller that retries a failed move needs in order not
	// to send the retry to the same place.
	TargetNodeUUID string
	// Engaged says the control plane accepted the move's migration, so a
	// failure from there on happened with the target taking part rather than
	// before it was ever asked.
	Engaged bool
	// CreatorUID is the UID of the object that raised the move, empty when
	// the move records none. Moves are found by a label any later caller can
	// share, and the UID is what tells one creator's moves from another's.
	CreatorUID string
}

// MoveRequest is one volume's move, as a caller asks for it.
type MoveRequest struct {
	// Name is what the move is called. A caller picks a name derived from the
	// volume rather than a generated one, which is what makes starting the same
	// move twice idempotent.
	Name string

	// Namespace is where the target node is looked for. The operation itself
	// is cluster-scoped and has none.
	Namespace string

	PVName string

	// TargetNodeUUID is the backend identifier of the node to move to, which is
	// what every caller holds. The operation names the Kubernetes object
	// instead, and resolving the one to the other is this file's job.
	TargetNodeUUID string

	Labels map[string]string

	// Owner is the object that asked for the move, when there is one. The
	// operation records it in spec.creatorRef rather than as an owner
	// reference, because Kubernetes treats a namespaced owner of a
	// cluster-scoped object as unresolvable and garbage-collects the dependent.
	Owner client.Object
	// OwnerKind is the owner's kind, which the operation records in
	// spec.creatorRef and in the managed-by label.
	OwnerKind string
	// Scheme resolves the owner's group and version.
	Scheme *runtime.Scheme
}

// Mover raises and tracks volume moves.
type Mover interface {
	// Start raises one move. A move that already exists is the state being
	// asked for and is not an error.
	Start(ctx context.Context, request MoveRequest) error

	// List finds the moves carrying every one of the labels. The namespace is
	// ignored: the operation is cluster-scoped.
	List(ctx context.Context, namespace string, labels map[string]string) ([]Move, error)

	// Get reads one move back. It returns a wrapped NotFound when there is
	// none, which every caller treats as "stop tracking it."
	Get(ctx context.Context, name, namespace string) (Move, error)

	// Delete reaps one. A move that is already gone is not an error.
	Delete(ctx context.Context, move Move) error
}

// OperationMover raises the redesigned PersistentVolumeOps.
type OperationMover struct {
	client.Client
	Scheme *runtime.Scheme
}

// Start resolves the target node's backend UUID to the StorageNode object the
// kind names, and records the creator rather than owning the object.
//
// The creator reference is what replaces the owner reference a cluster-scoped
// object cannot have. It carries the UID, for the reason pv.spec.claimRef does:
// a creator deleted and recreated under the same name must not inherit a
// fan-out it did not issue.
func (m *OperationMover) Start(ctx context.Context, request MoveRequest) error {
	node, err := m.nodeReporting(ctx, request.Namespace, request.TargetNodeUUID)
	if err != nil {
		return err
	}

	labels := map[string]string{
		simplyblockv1alpha2.PersistentVolumeOpsTargetNodeLabel: request.TargetNodeUUID,
	}
	for key, value := range request.Labels {
		labels[key] = value
	}

	ops := &simplyblockv1alpha2.PersistentVolumeOps{
		ObjectMeta: metav1.ObjectMeta{Name: request.Name, Labels: labels},
		Spec: simplyblockv1alpha2.PersistentVolumeOpsSpec{
			PersistentVolumeName: request.PVName,
			Action:               simplyblockv1alpha2.PersistentVolumeOpsActionMigrate,
			Migrate: &simplyblockv1alpha2.MigrateVolumeSpec{
				TargetNodeRef: simplyblockv1alpha2.StorageNodeReference{
					Namespace: node.Namespace,
					Name:      node.Name,
				},
			},
		},
	}

	if request.Owner != nil {
		ops.Spec.CreatorRef = &simplyblockv1alpha2.CreatorReference{
			Kind:      request.OwnerKind,
			Namespace: request.Owner.GetNamespace(),
			Name:      request.Owner.GetName(),
			UID:       request.Owner.GetUID(),
		}
		// A reference cannot be selected on, so the kind travels as a label
		// too: the label finds the operations some creator raised, and the UID
		// says which one.
		labels[simplyblockv1alpha2.PersistentVolumeOpsManagedByLabel] = request.OwnerKind
	}

	if err := m.Create(ctx, ops); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the operation moving %s: %w", request.PVName, err)
	}
	return nil
}

// nodeReporting finds the StorageNode whose status reports this backend UUID.
//
// A UUID nothing reports is refused rather than guessed at. The kind names a
// Kubernetes object, so an operation written against a node that has none would
// be refused at admission with a worse message than this one. A UUID only a
// remote record reports is refused too: that node belongs to the other site of a
// stretched cluster, which this site does not place volumes on.
func (m *OperationMover) nodeReporting(
	ctx context.Context, namespace, uuid string,
) (*simplyblockv1alpha2.StorageNode, error) {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := m.Client.List(ctx, &nodes, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list the storage nodes of namespace %s: %w", namespace, err)
	}
	var remote *simplyblockv1alpha2.StorageNode
	for i := range nodes.Items {
		if nodes.Items[i].Status.UUID != uuid {
			continue
		}
		if nodes.Items[i].IsRemote() {
			remote = &nodes.Items[i]
			continue
		}
		return &nodes.Items[i], nil
	}
	if remote != nil {
		return nil, fmt.Errorf("node %s is StorageNode %s/%s on the peer site %q of a stretched cluster, "+
			"and a volume cannot move to the other site", uuid, namespace, remote.Name, remote.Spec.Config.Site)
	}
	return nil, fmt.Errorf("no StorageNode in namespace %s reports node %s", namespace, uuid)
}

func (m *OperationMover) List(
	ctx context.Context, _ string, labels map[string]string,
) ([]Move, error) {
	var operations simplyblockv1alpha2.PersistentVolumeOpsList
	var options []client.ListOption
	if len(labels) > 0 {
		options = append(options, client.MatchingLabels(labels))
	}
	if err := m.Client.List(ctx, &operations, options...); err != nil {
		return nil, fmt.Errorf("list the volume operations: %w", err)
	}
	moves := make([]Move, 0, len(operations.Items))
	for i := range operations.Items {
		moves = append(moves, operationMove(&operations.Items[i]))
	}
	return moves, nil
}

func (m *OperationMover) Get(ctx context.Context, name, _ string) (Move, error) {
	var ops simplyblockv1alpha2.PersistentVolumeOps
	if err := m.Client.Get(ctx, types.NamespacedName{Name: name}, &ops); err != nil {
		return Move{}, err
	}
	return operationMove(&ops), nil
}

func (m *OperationMover) Delete(ctx context.Context, move Move) error {
	ops := &simplyblockv1alpha2.PersistentVolumeOps{
		ObjectMeta: metav1.ObjectMeta{Name: move.Name},
	}
	if err := m.Client.Delete(ctx, ops); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete the operation %s: %w", move.Name, err)
	}
	return nil
}

func operationMove(ops *simplyblockv1alpha2.PersistentVolumeOps) Move {
	phase := MovePending
	switch ops.Status.Phase {
	case simplyblockv1alpha2.PersistentVolumeOpsPhaseSucceeded:
		phase = MoveSucceeded
	case simplyblockv1alpha2.PersistentVolumeOpsPhaseFailed:
		phase = MoveFailed
	case simplyblockv1alpha2.PersistentVolumeOpsPhaseAborted:
		phase = MoveAborted
	case simplyblockv1alpha2.PersistentVolumeOpsPhaseRunning:
		phase = MoveRunning
	}
	move := Move{
		Name:           ops.Name,
		PVName:         ops.Spec.PersistentVolumeName,
		Phase:          phase,
		Message:        ops.Status.Message,
		TargetNodeUUID: ops.Labels[simplyblockv1alpha2.PersistentVolumeOpsTargetNodeLabel],
	}
	if ops.Spec.CreatorRef != nil {
		move.CreatorUID = string(ops.Spec.CreatorRef.UID)
	}
	if recorded := ops.Status.Migration; recorded != nil {
		if recorded.MemberCount != nil {
			move.Members = int(*recorded.MemberCount)
		}
		if recorded.TargetNodeUUID != "" {
			move.TargetNodeUUID = recorded.TargetNodeUUID
		}
		move.Engaged = recorded.MigrationUUID != ""
	}
	return move
}

// NewMover builds the mover every caller raises moves through.
func NewMover(c client.Client, scheme *runtime.Scheme) Mover {
	return &OperationMover{Client: c, Scheme: scheme}
}
