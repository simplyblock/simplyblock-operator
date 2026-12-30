// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The state graph of every StorageNodeOps action, and of the StorageNode's own
// provisioning path, both declared as data.
//
// One status.step field serves all seven operations, so nothing in the API type
// prevents a Remove from reporting Promoting. The per-action graph makes that an
// IllegalTransitionError at the point of the write rather than an accepted status
// (design-crd-model.md §3.1), which is the whole reason the steps are declared
// here instead of switched on in the reconciler.
//
// MultiConfig validates every declared graph whenever a machine is built for any
// of them, so a bad edge in HostMaintenance — the action that only runs during an
// OS upgrade and is the most expensive to exercise — is caught by any test that
// builds a machine at all.
//
// The entity's graph is a Config rather than a MultiConfig, because a StorageNode
// has no spec.action to key one on: there is one provisioning path and adoption
// is a branch within it.
//
// design-storagenode.md §4.2, §6.3, §8.2, §9, and §10 are the specification.

package node

import (
	"context"
	"time"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// step is the operation's step type, aliased so the graph literals below read as
// the graphs rather than as a wall of package qualifiers.
type step = simplyblockv1alpha2.StorageNodeOpsStep

const (
	stepRequesting       = simplyblockv1alpha2.StorageNodeOpsStepRequesting
	stepDeparting        = simplyblockv1alpha2.StorageNodeOpsStepDeparting
	stepAwaiting         = simplyblockv1alpha2.StorageNodeOpsStepAwaiting
	stepValidating       = simplyblockv1alpha2.StorageNodeOpsStepValidating
	stepMigratingDevices = simplyblockv1alpha2.StorageNodeOpsStepMigratingDevices
	stepMigratingVolumes = simplyblockv1alpha2.StorageNodeOpsStepMigratingVolumes
	stepVerifying        = simplyblockv1alpha2.StorageNodeOpsStepVerifying
	stepRemoving         = simplyblockv1alpha2.StorageNodeOpsStepRemoving
	stepAwaitingRemoval  = simplyblockv1alpha2.StorageNodeOpsStepAwaitingRemoval
	stepPreparing        = simplyblockv1alpha2.StorageNodeOpsStepPreparing
	stepRelocating       = simplyblockv1alpha2.StorageNodeOpsStepRelocating
	stepAwaitingNode     = simplyblockv1alpha2.StorageNodeOpsStepAwaitingNode
	stepPromoting        = simplyblockv1alpha2.StorageNodeOpsStepPromoting
	stepHolding          = simplyblockv1alpha2.StorageNodeOpsStepHolding
	stepShuttingDown     = simplyblockv1alpha2.StorageNodeOpsStepShuttingDown
	stepReleasing        = simplyblockv1alpha2.StorageNodeOpsStepReleasing
	stepAwaitingHost     = simplyblockv1alpha2.StorageNodeOpsStepAwaitingHost
	stepRestarting       = simplyblockv1alpha2.StorageNodeOpsStepRestarting
	stepCleanup          = simplyblockv1alpha2.StorageNodeOpsStepCleanup
)

// nodeStep is the entity's step type, aliased for the same reason.
type nodeStep = simplyblockv1alpha2.StorageNodeStep

const (
	stepCheckingHost    = simplyblockv1alpha2.StorageNodeStepCheckingHost
	stepCheckingConfig  = simplyblockv1alpha2.StorageNodeStepCheckingConfig
	stepCheckingNetwork = simplyblockv1alpha2.StorageNodeStepCheckingNetwork
	stepAwaitingSlot    = simplyblockv1alpha2.StorageNodeStepAwaitingSlot
	stepPosting         = simplyblockv1alpha2.StorageNodeStepPosting
	stepResolving       = simplyblockv1alpha2.StorageNodeStepResolving
	stepAdopting        = simplyblockv1alpha2.StorageNodeStepAdopting

	stepAwaitingWorker = simplyblockv1alpha2.StorageNodeStepAwaitingWorker
)

// How long each operation step may take before it is reported as stuck.
//
// They differ by what the step is waiting on rather than by preference. A request
// is one HTTP call. A node coming back from a restart is a data-plane operation
// across every device it owns. Two are deliberately generous and finite, and §16
// records that neither number is known to be right: Validating holds on a human
// removing a pin, and MigratingVolumes holds on a node's worth of volumes moving,
// which on a hundred large volumes is hours. What a deadline separates there is a
// drain waiting by design from one waiting because of a bug, and without one the
// two look identical.
const (
	requestingDeadline = 2 * time.Minute
	awaitingDeadline   = 30 * time.Minute

	// departingDeadline bounds the wait for a restarted node to leave online.
	// The control plane flips the node to in_restart within seconds of accepting
	// the call, so a node still online minutes later is one whose restart the
	// control plane dropped, and this is the budget that turns an invisible
	// refusal into a failed operation with a reason.
	departingDeadline  = 5 * time.Minute
	validatingDeadline = 24 * time.Hour
	migratingDeadline  = 12 * time.Hour
	verifyingDeadline  = 30 * time.Minute

	// removingDeadline bounds the node DELETE, including a DELETE the control
	// plane defers because the cluster is still settling (RemovalDeferred). A
	// drain ends with the cluster rebalancing after its own migrations, and the
	// data realignment the operator triggers after them has been measured
	// blocking the cluster for 15 to 42 minutes, so the budget leaves room for
	// one of those twice over.
	removingDeadline = 2 * time.Hour

	// awaitingRemovalDeadline bounds the control plane's own removal, which
	// rebuilds the node's devices onto its peers and migrates its volumes and
	// takes as long as that data takes to move. It is a budget without progress
	// rather than a total: every change of the node's status or of a device's
	// moves it a whole budget out again (recordRemovalProgress). The control
	// plane gives up on a removal after six hours and reports removed_failed,
	// which this operation reads as its failure, so a budget past that is the
	// backstop for a control plane that stopped reporting.
	awaitingRemovalDeadline = 7 * time.Hour

	// shuttingDownDeadline bounds a node being taken down: by the host
	// maintenance's own shutdown, or by the removal's prepare-removal, which
	// shuts the node down before it answers.
	shuttingDownDeadline = 15 * time.Minute

	// migratingDevicesDeadline bounds the control plane's rebuild of a departing
	// node's devices onto its peers. Like awaitingRemovalDeadline it is a budget
	// without progress: every change of the node's status or of a device's
	// moves it a whole budget out again (recordRemovalProgress), so a rebuild
	// that keeps moving is waited on for as long as it moves.
	migratingDevicesDeadline = 7 * time.Hour

	preparingDeadline   = 15 * time.Minute
	relocatingDeadline  = 15 * time.Minute
	nodeRestartDeadline = 45 * time.Minute
	promotingDeadline   = 30 * time.Minute
	holdingDeadline     = 6 * time.Hour
	releasingDeadline   = 15 * time.Minute

	// awaitingHostDeadline is the step nobody controls the length of: an OS
	// upgrade and a reboot take as long as they take, and a firmware update is
	// the case that sets the number. An expiry fails the operation and leaves the
	// node offline, needing a Restart to recover, so this is a detection
	// mechanism rather than a recovery one (§10).
	awaitingHostDeadline = 4 * time.Hour

	cleanupDeadline = 5 * time.Minute
)

// How long each step of the entity's provisioning path may take.
//
// Resolving is the one that matters most: a node add the control plane accepted
// and then failed to complete leaves the object polling for a UUID that never
// arrives, which is the failure mode status.status: timeout names today with no
// bound behind it (§4.2).
const (
	checkingHostDeadline   = 30 * time.Minute
	checkingConfigDeadline = 24 * time.Hour
	// checkingNetworkDeadline is as long as the configuration gate's, because a
	// definition the administrator has not created yet holds the node the same way.
	checkingNetworkDeadline = 24 * time.Hour
	awaitingSlotDeadline    = 4 * time.Hour
	postingDeadline         = 10 * time.Minute
	resolvingDeadline       = 45 * time.Minute
	adoptingDeadline        = 10 * time.Minute

	// A worker comes back from a MachineConfig reboot in minutes: the cordon,
	// the drain, the reboot itself and the uncordon took eleven of them on the
	// cluster this was written for. The budget is the one that says a machine is
	// not coming back rather than the one that says it is slow, so it is an hour.
	awaitingWorkerDeadline = time.Hour
)

// deadline is the entry hook every state here carries: it sets the step's budget
// and performs nothing. The side effect of a step is performed on the pass that
// follows, against the step the entry's patch persisted, which is where the
// write-ahead record is needed and what it records.
func deadline[S comparable](d time.Duration) statemachine.TransitionFunc[S] {
	return func(context.Context, S, S) (time.Duration, error) { return d, nil }
}

// graphs declares one state graph per operation action over one step type.
func graphs() statemachine.MultiConfig[step] {
	// requestAndWait is the two-step line three of the single-step actions
	// share: post the action, then wait for the completion condition. It is a
	// function rather than a shared value because MultiConfig copies the graph
	// when a machine is built and a shared map would be one graph under several
	// keys.
	//
	// Both steps are abortable. At Awaiting the call has been made, and the
	// control plane carries it out whether or not the operation is still there.
	// An abort stops the watching and not the call. What the operation owes once
	// the action lands is done by the abort when the node has landed already
	// (abort), and said when it has not (leftToTheControlPlane). Refusing the
	// abort stopped nothing and kept the node's lock until the step's deadline,
	// with every operation queued on the node waiting behind it.
	requestAndWait := func() statemachine.Config[step] {
		return statemachine.Config[step]{
			Initial: stepRequesting,
			States: map[step]statemachine.StateDef[step]{
				stepRequesting: {
					To:        []step{stepAwaiting},
					Abortable: true,
					OnEnter:   deadline[step](requestingDeadline),
				},
				stepAwaiting: {
					Abortable: true,
					OnEnter:   deadline[step](awaitingDeadline),
				},
			},
		}
	}

	// A restart waits twice, because its completion state is the state it
	// started in. The control plane accepts the call and performs it on a
	// thread, so a node keeps reporting online for a moment after the request,
	// and a wait for online alone completes before the restart began. Departing
	// is the observation that it has: the node has left online.
	//
	// Both waits are abortable, for the reason Awaiting is in requestAndWait.
	// The one thing a Restart owes on landing is to list the devices it added,
	// and an abort or a delete does that when the node is back already, and says
	// the devices are unlisted when it is not.
	restart := statemachine.Config[step]{
		Initial: stepRequesting,
		States: map[step]statemachine.StateDef[step]{
			stepRequesting: {
				To:        []step{stepDeparting},
				Abortable: true,
				OnEnter:   deadline[step](requestingDeadline),
			},
			stepDeparting: {
				To:        []step{stepAwaiting},
				Abortable: true,
				OnEnter:   deadline[step](departingDeadline),
			},
			stepAwaiting: {
				Abortable: true,
				OnEnter:   deadline[step](awaitingDeadline),
			},
		},
	}

	return statemachine.MultiConfig[step]{
		action(simplyblockv1alpha2.StorageNodeOpsActionShutdown): requestAndWait(),
		action(simplyblockv1alpha2.StorageNodeOpsActionRestart):  restart,
		action(simplyblockv1alpha2.StorageNodeOpsActionSuspend):  requestAndWait(),
		action(simplyblockv1alpha2.StorageNodeOpsActionResume):   requestAndWait(),

		// Validation runs before prepare-removal, and that ordering is the
		// design: from prepare-removal on there is no way back, so a drain that
		// cannot complete is held while the node is still fully operational,
		// and somebody decides what to do about the blocker (§8.2).
		action(simplyblockv1alpha2.StorageNodeOpsActionRemove): {
			Initial: stepValidating,
			States: map[step]statemachine.StateDef[step]{
				// Validating performs no side effect at all, which is what makes
				// an abort there an Aborted directly. It is the only abortable
				// step: ShuttingDown takes the node down, after which the
				// removal takes it out of the cluster and nothing puts it back.
				stepValidating: {
					To:        []step{stepShuttingDown},
					Abortable: true,
					OnEnter:   deadline[step](validatingDeadline),
				},
				stepShuttingDown: {
					To:      []step{stepMigratingDevices},
					OnEnter: deadline[step](shuttingDownDeadline),
				},
				stepMigratingDevices: {
					To:      []step{stepMigratingVolumes},
					OnEnter: deadline[step](migratingDevicesDeadline),
				},
				stepMigratingVolumes: {
					To:      []step{stepVerifying},
					OnEnter: deadline[step](migratingDeadline),
				},
				stepVerifying: {
					To:      []step{stepRemoving},
					OnEnter: deadline[step](verifyingDeadline),
				},
				stepRemoving: {
					To:      []step{stepAwaitingRemoval},
					OnEnter: deadline[step](removingDeadline),
				},
				stepAwaitingRemoval: {OnEnter: deadline[step](awaitingRemovalDeadline)},
			},
		},

		// Relocating and AwaitingNode are two steps because one would race. The
		// restart is asynchronous, so a node still reporting online immediately
		// after the call may be reporting the state from before it: Relocating
		// completes when the node has left online, and AwaitingNode when it is
		// back. Collapsing them means /promote can be issued while the restart's
		// own node writes are in flight, which leaves the relocated devices stuck
		// in `new` (§9).
		action(simplyblockv1alpha2.StorageNodeOpsActionMigrate): {
			Initial: stepPreparing,
			States: map[step]statemachine.StateDef[step]{
				// Preparing has labeled a target host and nothing more.
				// Everything after it is refused: the node is mid-restart with
				// this operation the only thing watching it back, and the
				// promote has re-homed the logical volumes, so there is nothing
				// to unwind and the operation is what finishes the relocation.
				stepPreparing: {
					To:        []step{stepRelocating},
					Abortable: true,
					OnEnter:   deadline[step](preparingDeadline),
				},
				stepRelocating: {
					To:      []step{stepAwaitingNode},
					OnEnter: deadline[step](relocatingDeadline),
				},
				stepAwaitingNode: {
					To:      []step{stepPromoting},
					OnEnter: deadline[step](nodeRestartDeadline),
				},
				stepPromoting: {OnEnter: deadline[step](promotingDeadline)},
			},
		},

		action(simplyblockv1alpha2.StorageNodeOpsActionHostMaintenance): {
			Initial: stepHolding,
			States: map[step]statemachine.StateDef[step]{
				// Holding is the window before the node is taken down, and the
				// last point at which calling the maintenance off costs
				// nothing. From ShuttingDown onward the node is being taken
				// down for a reboot nothing else will bring it back from.
				stepHolding: {
					To:        []step{stepShuttingDown},
					Abortable: true,
					OnEnter:   deadline[step](holdingDeadline),
				},
				stepShuttingDown: {
					To:      []step{stepReleasing},
					OnEnter: deadline[step](shuttingDownDeadline),
				},
				stepReleasing: {
					To:      []step{stepAwaitingHost},
					OnEnter: deadline[step](releasingDeadline),
				},
				stepAwaitingHost: {
					To:      []step{stepRestarting},
					OnEnter: deadline[step](awaitingHostDeadline),
				},
				stepRestarting: {
					To:      []step{stepCleanup},
					OnEnter: deadline[step](nodeRestartDeadline),
				},
				stepCleanup: {OnEnter: deadline[step](cleanupDeadline)},
			},
		},
	}
}

// provisioningGraph is the entity's own machine (§4.2).
//
// CheckingHost declares three successors because adoption diverts from it: an
// upgrade Secret or a backend node already at the worker's address sends the node
// to Adopting, and everything else continues to the configuration gate. Adopting
// and Resolving are both terminal, because both end with a UUID on the object and
// the node in steady state.
func provisioningGraph() statemachine.Config[nodeStep] {
	return statemachine.Config[nodeStep]{
		Initial: stepCheckingHost,
		States: map[nodeStep]statemachine.StateDef[nodeStep]{
			stepCheckingHost: {
				To:      []nodeStep{stepCheckingConfig, stepAdopting},
				OnEnter: deadline[nodeStep](checkingHostDeadline),
			},
			stepCheckingConfig: {
				To:      []nodeStep{stepCheckingNetwork, stepAwaitingSlot, stepAdopting},
				OnEnter: deadline[nodeStep](checkingConfigDeadline),
			},
			stepCheckingNetwork: {
				// Adopting is an exit for the reason AwaitingSlot has it: a backend
				// node can appear while the probe holds the node.
				To:      []nodeStep{stepAwaitingSlot, stepAdopting},
				OnEnter: deadline[nodeStep](checkingNetworkDeadline),
			},
			stepAwaitingSlot: {
				// Adopting is an exit because the backend node a queuing node
				// would have added can appear while it queues, and a node that
				// has one to take over must not ask for a second.
				To:      []nodeStep{stepPosting, stepResolving, stepAdopting},
				OnEnter: deadline[nodeStep](awaitingSlotDeadline),
			},
			stepPosting: {
				To:      []nodeStep{stepResolving, stepAwaitingWorker},
				OnEnter: deadline[nodeStep](postingDeadline),
			},
			stepResolving: {
				// Posting is an exit because an add that left the control
				// plane's task window without producing a node is one to ask for
				// again, and asking is re-entering the step that posts. Without
				// the edge the transition is refused and the retry the step
				// exists for never happens.
				//
				// AwaitingSlot is an exit for the node that waited here on the add
				// of another node of its worker and got none from it: the add it
				// needs is its own, and it holds no slot for one.
				To:      []nodeStep{stepPosting, stepAwaitingSlot, stepAwaitingWorker},
				OnEnter: deadline[nodeStep](resolvingDeadline),
			},
			stepAwaitingWorker: {
				To:      []nodeStep{stepCheckingHost},
				OnEnter: deadline[nodeStep](awaitingWorkerDeadline),
			},
			stepAdopting: {OnEnter: deadline[nodeStep](adoptingDeadline)},
		},
	}
}

// initialDeadlines are the budgets of the step each action's machine is born in.
// A machine is already in its initial state when it is built, so that state's
// OnEnter never runs and the graph's deadline for it is never set. Setting it
// explicitly is what stops the first step of every operation from being the one
// step that cannot time out.
var initialDeadlines = map[statemachine.Action]time.Duration{
	action(simplyblockv1alpha2.StorageNodeOpsActionShutdown):        requestingDeadline,
	action(simplyblockv1alpha2.StorageNodeOpsActionRestart):         requestingDeadline,
	action(simplyblockv1alpha2.StorageNodeOpsActionSuspend):         requestingDeadline,
	action(simplyblockv1alpha2.StorageNodeOpsActionResume):          requestingDeadline,
	action(simplyblockv1alpha2.StorageNodeOpsActionRemove):          validatingDeadline,
	action(simplyblockv1alpha2.StorageNodeOpsActionMigrate):         preparingDeadline,
	action(simplyblockv1alpha2.StorageNodeOpsActionHostMaintenance): holdingDeadline,
}

// stepBudgets is what each step's deadline was set from, which is the other half
// of the arithmetic that measures how long a step took. It is derived from the
// graph's deadlines rather than restated, so a budget changed in one place moves
// both.
var stepBudgets = map[step]time.Duration{
	stepRequesting:       requestingDeadline,
	stepDeparting:        departingDeadline,
	stepAwaiting:         awaitingDeadline,
	stepValidating:       validatingDeadline,
	stepMigratingDevices: migratingDevicesDeadline,
	stepMigratingVolumes: migratingDeadline,
	stepVerifying:        verifyingDeadline,
	stepRemoving:         removingDeadline,
	stepAwaitingRemoval:  awaitingRemovalDeadline,
	stepPreparing:        preparingDeadline,
	stepRelocating:       relocatingDeadline,
	stepAwaitingNode:     nodeRestartDeadline,
	stepPromoting:        promotingDeadline,
	stepHolding:          holdingDeadline,
	stepShuttingDown:     shuttingDownDeadline,
	stepReleasing:        releasingDeadline,
	stepAwaitingHost:     awaitingHostDeadline,
	stepRestarting:       nodeRestartDeadline,
	stepCleanup:          cleanupDeadline,
}

// Which steps an abort stops cleanly is declared on the states above, because
// the line it draws is a property of the step rather than of this kind: whether
// the operation has work under way that stopping would leave half-done. A step
// that waits for the control plane to finish a call is abortable: the abort ends
// the watching, does what the operation owes on landing if the node has landed,
// and says what is left undone if it has not. Promoting is the clearest refusal.
// The promote has activated the target host's devices, failed and migrated the
// origin's, started a rebalance, and re-homed the logical volumes, so there is
// nothing to unwind and the operation is what finishes the relocation (§9).
//
// It is a property of the state rather than an edge to a terminal one, because a
// terminal Aborted step would be an eighteenth value in the API and the phase
// already carries that meaning.

// UnabortableSteps are the declared steps an abort cannot be honored from,
// sorted.
//
// It is exported for the DELETE guard on this kind, which asks the same question
// this package's unwind asks: a deletion may not express something spec.abort
// could not, so both channels read one graph (design-crd-model.md §3.1). The
// guard has a step out of a status and no machine, which is the whole reason
// this reads the graphs rather than the machine the reconciler holds.
func UnabortableSteps() []step {
	return statemachine.UnabortableMultiStates(graphs())
}

// action converts the API's action enum into the MultiConfig's key. The
// conversion exists because statemachine.Action is a concrete string type rather
// than a second type parameter, and doing it in one place keeps the graph literal
// readable.
func action(a simplyblockv1alpha2.StorageNodeOpsAction) statemachine.Action {
	return statemachine.Action(a)
}
