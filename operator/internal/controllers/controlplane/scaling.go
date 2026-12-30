// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A change to the coordinator count on a running control plane: whether this
// pass hands it to the FoundationDB operator or holds it, and what the status
// says about either.
//
// The FoundationDB operator carries the change out, in an order of its own
// that is the safe one. Going up it recruits the processes before it raises
// the redundancy mode and elects the extra coordinators. Going down it lowers
// the redundancy mode, marks the excess processes, excludes them, re-elects
// the coordinators off them in the same pass, and removes a process only once
// its data has moved and it holds no coordinator. The operator here decides
// only whether to hand the change over at all. It does not while a
// HostMaintenance window or another operation holds the database, while the
// database is not whole or still on an earlier change, and, going up, while
// fewer workers may run the database than coordinators are asked for: the
// FoundationDB operator elects one coordinator per worker and never two, so
// such a grow would leave it electing forever. A held change is applied at the
// count the database already runs, so the FoundationDB operator never sees it.
//
// design-controlplane.md §4.5 is the specification.

package controlplane

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// fdbScale is what one steady-state pass decided about the database's size.
type fdbScale struct {
	// desired is the coordinator count the spec asks for, and live the one the
	// FoundationDBCluster carries, zero when it does not exist yet.
	desired, live int64

	// apply is the count this pass writes: desired, or live while held.
	apply int64

	// held is a change refused this pass, with the reason and the message the
	// FoundationDBScaled condition carries. changed is a change handed over
	// this pass.
	held, changed   bool
	reason, message string

	// settled is the database running apply with the FoundationDB operator
	// finished with it, which is FoundationDBScaled True.
	settled bool

	// health is the database as read for the decision.
	health fdbHealth
}

// decideFDBScale reads the database and decides the count this pass applies.
func (r *ControlPlaneReconciler) decideFDBScale(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (fdbScale, error) {
	health, err := readFoundationDB(ctx, r.Client, cp.Namespace)
	if err != nil {
		return fdbScale{}, err
	}
	desired := coordinatorCount(foundationDBSpecOf(cp))
	scale := fdbScale{desired: desired, live: health.processes, apply: desired, health: health}

	// A cluster that is not there, or carries no count, is the install's: it
	// is written as the spec asks. One already at the count has nothing to
	// change, and is settled or not by the FoundationDB operator's own report.
	if !health.found || health.processes == 0 || health.processes == desired {
		scale.settled = health.found && health.settled()
		if !scale.settled {
			scale.reason = simplyblockv1alpha2.ControlPlaneReasonScaling
			scale.message = fmt.Sprintf(
				"the FoundationDB operator is carrying out the change to %d coordinators: %d of %d "+
					"process groups reconciled, %s",
				desired, health.reconciled, health.desired, replicationOf(health))
		}
		return scale, nil
	}

	move := fmt.Sprintf("the %s from %d to %d coordinators", direction(health.processes, desired),
		health.processes, desired)
	hold := func(reason, message string) {
		scale.held = true
		scale.apply = health.processes
		scale.reason = reason
		scale.message = fmt.Sprintf("%s is held: %s", move, message)
	}

	window, err := r.openWindow(ctx, cp)
	if err != nil {
		return fdbScale{}, err
	}
	switch {
	case window != "":
		hold(simplyblockv1alpha2.ControlPlaneReasonHostMaintenanceActive, fmt.Sprintf(
			"HostMaintenance window %s has the coordinators moved off its worker and the worker's "+
				"zone in maintenance mode, and a count change would re-elect them onto it", window))
	case cp.Status.ActiveOpsRef != "":
		hold(simplyblockv1alpha2.ControlPlaneReasonOperationActive, fmt.Sprintf(
			"operation %s holds the control plane", cp.Status.ActiveOpsRef))
	case !health.settled():
		hold(simplyblockv1alpha2.ControlPlaneReasonDatabaseNotSettled, unsettledBecause(health))
	case desired > health.processes:
		nodes, err := eligibleFDBWorkers(ctx, r.Client, cp)
		if err != nil {
			return fdbScale{}, err
		}
		eligible := len(nodes)
		if int64(eligible) < desired {
			hold(simplyblockv1alpha2.ControlPlaneReasonNotEnoughWorkers, fmt.Sprintf(
				"it needs %d workers the database may run on, one per coordinator, and %d %s",
				desired, eligible, plural(eligible, "is eligible", "are eligible")))
		} else if label, err := liveFDBFaultDomainLabel(ctx, r.Client, cp.Namespace); err != nil {
			return fdbScale{}, err
		} else if label != "" {
			// One coordinator per failure domain, where the domain is the
			// database's zone: a count the domains cannot hold is one the
			// FoundationDB operator never finishes electing.
			if domains, _ := fdbDomains(nodes, label); int64(len(domains)) < desired {
				hold(simplyblockv1alpha2.ControlPlaneReasonNotEnoughWorkers, fmt.Sprintf(
					"it needs %d failure domains (%s) among the workers the database may run on, one per "+
						"coordinator, and there %s", desired, label,
					plural(len(domains), "is 1", fmt.Sprintf("are %d", len(domains)))))
			}
		}
	}
	if scale.held {
		return scale, nil
	}

	scale.changed = true
	scale.reason = simplyblockv1alpha2.ControlPlaneReasonScaling
	scale.message = fmt.Sprintf("%s is handed to the FoundationDB operator, which %s", move,
		sequenceOf(health.processes, desired))
	return scale, nil
}

// openWindow is the name of a HostMaintenance window of this control plane
// that has not finished, empty when there is none. A window still Holding has
// done nothing to the database yet, and is counted anyway: it is about to.
func (r *ControlPlaneReconciler) openWindow(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (string, error) {
	var list simplyblockv1alpha2.ControlPlaneOpsList
	if err := r.List(ctx, &list, client.InNamespace(cp.Namespace)); err != nil {
		return "", fmt.Errorf("list the operations in %s: %w", cp.Namespace, err)
	}
	for i := range list.Items {
		w := &list.Items[i]
		if w.Spec.Action == simplyblockv1alpha2.ControlPlaneOpsActionHostMaintenance &&
			w.Spec.ControlPlaneRef == cp.Name && !terminalOps(w.Status.Phase) {
			return w.Name, nil
		}
	}
	return "", nil
}

// unsettledBecause is why a database is not one to hand a change to, in the
// database's own terms.
func unsettledBecause(health fdbHealth) string {
	if waiting := health.waitingOn(); waiting != "" {
		return waiting + "; a shrink now would remove copies the data still needs, and a grow " +
			"would be configured on a database that cannot accept it"
	}
	return fmt.Sprintf("the FoundationDB operator is still carrying out an earlier change "+
		"(generation %d reconciled of %d)", health.reconciledGeneration, health.generation)
}

// replicationOf is the one word the condition message ends on while a change
// is under way.
func replicationOf(health fdbHealth) string {
	switch {
	case !health.available:
		return "not available"
	case !health.fullReplication:
		return "not yet fully replicated"
	default:
		return "fully replicated"
	}
}

// sequenceOf is what the FoundationDB operator does with the change, in the
// order it does it, so the condition says what to expect.
func sequenceOf(from, to int64) string {
	if to > from {
		return fmt.Sprintf("recruits %d processes per class, then configures %s redundancy, "+
			"then elects the coordinators", to-from, redundancyMode(to))
	}
	return fmt.Sprintf("configures %s redundancy, then excludes %d processes per class and "+
		"elects the coordinators off them, then removes each once its data has moved",
		redundancyMode(to), from-to)
}

func direction(from, to int64) string {
	if to > from {
		return "grow"
	}
	return "shrink"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// scaleConditions is what the pass writes: FoundationDBScaled from the
// decision, and FaultTolerant from what runs. A held or moving database is
// judged by the count it runs, not the one asked for: a control plane held at
// one coordinator is still one worker from an outage. What runs is what the
// FoundationDB operator reports, not the count this operator last wrote: on
// the pass after a grow is handed over the cluster's spec already carries the
// new count while the database still runs one copy and one coordinator.
func scaleConditions(cp *simplyblockv1alpha2.ControlPlane, scale fdbScale) []metav1.Condition {
	scaled := metav1.Condition{
		Type:   simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled,
		Status: metav1.ConditionFalse,
		Reason: scale.reason,
	}
	if scale.settled {
		scaled.Status = metav1.ConditionTrue
		scaled.Reason = simplyblockv1alpha2.ControlPlaneReasonReconciled
		scaled.Message = fmt.Sprintf("%d coordinators, %s redundancy", scale.apply, scale.health.mode)
	} else {
		scaled.Message = scale.message
	}
	written := scale.apply
	if scale.live > 0 {
		written = min(scale.live, scale.apply)
	}
	health := scale.health
	replicated := !health.found || (health.available && health.fullReplication)
	return []metav1.Condition{scaled, faultToleranceCondition(
		runningCoordinators(health, written), replicated, apiReplicas(cp.Spec.Source.Local))}
}

// runningCoordinators is the coordinator count the database runs, as the
// FoundationDB operator reports it: the lower of the count its redundancy mode
// stands for and the coordinators its connection string names. The two move at
// different steps of a change (a grow configures the mode before it elects the
// coordinators, a shrink the other way round), and the database is only as
// redundant as the lower. written, the lower of the counts this operator wrote
// before and this pass, stands in while the operator has reported neither.
func runningCoordinators(health fdbHealth, written int64) int64 {
	var running int64
	for _, n := range []int64{coordinatorsOfMode(health.runningMode), health.coordinators} {
		if n > 0 && (running == 0 || n < running) {
			running = n
		}
	}
	if running == 0 {
		return written
	}
	return running
}

// coordinatorsOfMode is the coordinator count a redundancy mode goes with,
// the inverse of redundancyMode; zero for a mode this operator does not write.
func coordinatorsOfMode(mode string) int64 {
	switch mode {
	case "single":
		return 1
	case "double":
		return 3
	case "triple":
		return 5
	default:
		return 0
	}
}

// faultToleranceCondition is what the control plane survives, from the
// coordinator count the database runs, whether its data has every copy its
// redundancy mode keeps, and the management API replicas.
func faultToleranceCondition(coordinators int64, replicated bool, apiReplicas int32) metav1.Condition {
	const (
		coordinator = "one coordinator with single redundancy: the data has one copy, and the loss " +
			"of its worker stops the control plane until the worker is back"
		api = "one management API replica: every restart of it is an outage of every controller " +
			"in the operator"
	)
	cond := metav1.Condition{
		Type:   simplyblockv1alpha2.ControlPlaneConditionFaultTolerant,
		Status: metav1.ConditionFalse,
	}
	switch {
	case coordinators < 3 && apiReplicas < 2:
		cond.Reason = simplyblockv1alpha2.ControlPlaneReasonNoRedundancy
		cond.Message = coordinator + "; " + api
	case coordinators < 3:
		cond.Reason = simplyblockv1alpha2.ControlPlaneReasonSingleCoordinator
		cond.Message = coordinator
	case !replicated:
		cond.Reason = simplyblockv1alpha2.ControlPlaneReasonNotFullyReplicated
		cond.Message = fmt.Sprintf("the database is not fully replicated: until it has copied its data "+
			"to the copies %s redundancy keeps, some of it has one copy, and the loss of the worker "+
			"holding it stops the control plane", redundancyMode(coordinators))
		if apiReplicas < 2 {
			cond.Message += "; " + api
		}
	case apiReplicas < 2:
		cond.Reason = simplyblockv1alpha2.ControlPlaneReasonSingleAPIReplica
		cond.Message = api
	default:
		cond.Status = metav1.ConditionTrue
		cond.Reason = simplyblockv1alpha2.ControlPlaneReasonRedundant
		cond.Message = fmt.Sprintf("%d coordinators keep %s redundancy, and %d management API replicas serve",
			coordinators, redundancyMode(coordinators), apiReplicas)
	}
	return cond
}

// announceScale emits what the decision changed: a change handed over, one
// held for a reason not yet said, and one finished. Steady state emits nothing.
func (r *ControlPlaneReconciler) announceScale(cp *simplyblockv1alpha2.ControlPlane, scale fdbScale) {
	previous := meta.FindStatusCondition(cp.Status.Conditions,
		simplyblockv1alpha2.ControlPlaneConditionFoundationDBScaled)
	switch {
	case scale.changed:
		r.emit(cp, corev1.EventTypeNormal, ScalingStarted, scale.message)
	case scale.held:
		if previous == nil || previous.Reason != scale.reason || previous.Message != scale.message {
			r.emit(cp, corev1.EventTypeWarning, ScalingHeld, scale.message)
		}
	case scale.settled:
		if previous != nil && previous.Status == metav1.ConditionFalse {
			r.emit(cp, corev1.EventTypeNormal, ScalingComplete, fmt.Sprintf(
				"the database runs %d coordinators with %s redundancy", scale.apply, scale.health.mode))
		}
	}
}
