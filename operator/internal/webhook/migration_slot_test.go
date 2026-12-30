// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A migration onto a worker where a node of the cluster already holds the
// moved node's slot is refused when it is created.
//
// The operation's controller refuses it in Preparing as well, and that answer
// is the one that counts: it also reads the migrations under way, which
// admission does not. This is the case a reader of `kubectl get storagenodes`
// could have seen, refused before an operation object exists.

package webhook

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// slotDevice and peerDevice are the devices sn-1 and the other nodes list, so
// that no test here is decided by a device two nodes share.
const (
	slotDevice = "0000:5e:00.0"
	peerDevice = "0000:5f:00.0"
)

// Regression: review of simplyblock-operator#1322. A migration onto a worker
// whose slot a node of the cluster holds was admitted, and failed in Preparing
// with an operation object left behind for what the node list already showed.
func TestAMigrationOntoAWorkerWhoseSlotIsTakenIsRefused(t *testing.T) {
	validator := opsValidatorFor(t, nodeTestCluster(nil), listing(slotDevice),
		aSlotNode("sn-2", migrationTarget, peerDevice))

	response := validator.Handle(context.Background(), migrationOf(t))
	if response.Allowed {
		t.Fatalf("a migration was admitted onto %s, where sn-2 holds the node's slot", migrationTarget)
	}
	for _, want := range []string{
		"slot 0 of target worker " + migrationTarget + " (cluster production) is taken by node sn-2.",
		"migrate to a worker on which that slot is free",
	} {
		if !strings.Contains(response.Result.Message, want) {
			t.Errorf("the refusal does not say %q: %s", want, response.Result.Message)
		}
	}
}

// What does not hold the slot: a node in another slot of the target, a removed
// node, which keeps its object and runs nothing, and a node of another cluster,
// whose cores are not the cluster's. A migration onto the node's own worker
// moves nothing, whatever else names that worker.
func TestAMigrationOntoAWorkerWhoseSlotIsFreeIsAdmitted(t *testing.T) {
	inAnotherSlot := aSlotNode("sn-2", migrationTarget, peerDevice)
	inAnotherSlot.Spec.Slot = ptr.To(int32(1))
	removed := aSlotNode("sn-2", migrationTarget, peerDevice)
	removed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved

	for _, tc := range []struct {
		name   string
		target string
		peer   *simplyblockv1alpha2.StorageNode
	}{
		{"a node in another slot", migrationTarget, inAnotherSlot},
		{"a removed node", migrationTarget, removed},
		{"a node of another cluster", migrationTarget, anotherNode("sn-7", migrationTarget, peerDevice)},
		{"a node in the slot of another worker", migrationTarget, aSlotNode("sn-2", "worker-4", peerDevice)},
		{"the node's own worker", "worker-2", aSlotNode("sn-2", "worker-2", peerDevice)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validator := opsValidatorFor(t, nodeTestCluster(nil), listing(slotDevice), tc.peer)

			response := validator.Handle(context.Background(), migrationOnto(t, tc.target))
			if !response.Allowed {
				t.Errorf("a migration onto a worker with the node's slot free was refused: %s",
					response.Result.Message)
			}
		})
	}
}

// Regression: review of simplyblock-operator#1322. The controller asks about
// the slot when the operation starts, after it has taken its node's lock, and
// admission asked when the operation was created. A migration created to run
// after the node in the slot had been removed or moved away was admitted
// before, waited its turn, and found the slot free. Admission refused it over a
// node that would be gone by then. A holder that may be on its way out is left
// to the controller: one that is being deleted or removed, and one that an
// operation holds, which the node alone does not say is not a removal or a
// migration away.
func TestAMigrationOntoASlotWhoseHolderMayLeaveIsAdmitted(t *testing.T) {
	beingDeleted := aSlotNode("sn-2", migrationTarget, peerDevice)
	beingDeleted.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	beingDeleted.Finalizers = []string{"storage.simplyblock.io/a-finalizer"}
	removing := aSlotNode("sn-2", migrationTarget, peerDevice)
	removing.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoving
	held := aSlotNode("sn-2", migrationTarget, peerDevice)
	held.Status.ActiveOpsRef = "move-sn-2"

	for name, holder := range map[string]*simplyblockv1alpha2.StorageNode{
		"a node being deleted":      beingDeleted,
		"a node being removed":      removing,
		"a node an operation holds": held,
	} {
		t.Run(name, func(t *testing.T) {
			validator := opsValidatorFor(t, nodeTestCluster(nil), listing(slotDevice), holder)

			response := validator.Handle(context.Background(), migrationOf(t))
			if !response.Allowed {
				t.Errorf("a migration that can run once the slot's node has left was refused: %s",
					response.Result.Message)
			}
		})
	}
}
