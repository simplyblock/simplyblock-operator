package controlplane

import (
	"context"
	"testing"
	"time"

	"github.com/simplyblock/atlas/statemachine"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The literal is deliberate, as for the stamp: it is what an administrator
// reads on the Deployment.
const stampHeldSince = "storage.simplyblock.io/cluster-file-stamp-held-since"

// restartDrivers are the workloads a storage node's restart runs in.
var restartDrivers = []string{ComponentWebAPI, ComponentTasks}

func storageNodeReporting(status string) *simplyblockv1alpha2.StorageNode {
	return &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: theNode, Namespace: testNamespace},
		Status: simplyblockv1alpha2.StorageNodeStatus{
			Phase:  simplyblockv1alpha2.StorageNodePhaseOnline,
			UUID:   "3bb3e902-01a4-4c24-a1d3-3d5a4385bd19",
			Status: status,
		},
	}
}

func setReported(t *testing.T, c client.Client, status string) {
	t.Helper()
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: testNamespace, Name: theNode}
	if err := c.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("read %s: %v", theNode, err)
	}
	node.Status.Status = status
	if err := c.Update(context.Background(), &node); err != nil {
		t.Fatalf("report %s as %s: %v", theNode, status, err)
	}
}

func heldSince(t *testing.T, c client.Client, name string) string {
	t.Helper()
	var d appsv1.Deployment
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, &d); err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return d.Annotations[stampHeldSince]
}

// Regression: 2026-12-01-restart-orphaned-by-roll — a MachineConfig rollout
// rebooted a worker that hosts FoundationDB, the coordinators moved, and the
// management API was rolled seconds into the restart of that worker's storage
// node. The pod driving the restart went with the roll, and the node stayed
// in_restart, with its failure domain down, until a watchdog found it twenty
// minutes later.
func TestACoordinatorMoveDuringANodeRestartDoesNotRollWhatDrivesIt(t *testing.T) {
	for _, status := range []string{"in_restart", "in_shutdown"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			cp := localControlPlane()
			c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"), storageNodeReporting("online"))
			r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
			if err := onePass(ctx, r, cp); err != nil {
				t.Fatalf("first apply: %v", err)
			}
			before := stampOf(t, c, ComponentWebAPI)

			setReported(t, c, status)
			moveCoordinators(t, c, "sb:def@10.0.0.2:4500")
			if err := onePass(ctx, r, cp); err != nil {
				t.Fatalf("apply during the restart: %v", err)
			}
			for _, name := range restartDrivers {
				if got := stampOf(t, c, name); got != before {
					t.Errorf("%s was restamped %s -> %s while a storage node was %s, which replaces the pod "+
						"driving that node and leaves it where it was", name, before, got, status)
				}
			}
			if got := stampOf(t, c, ComponentMonitoring); got == before {
				t.Error("the monitoring workload kept its stamp across a coordinator move; " +
					"it drives no restart and has no reason to wait")
			}

			// The node is back, and what drives restarts catches up with the file.
			setReported(t, c, "online")
			if err := onePass(ctx, r, cp); err != nil {
				t.Fatalf("apply after the restart: %v", err)
			}
			want := stampOf(t, c, ComponentMonitoring)
			for _, name := range restartDrivers {
				if got := stampOf(t, c, name); got != want {
					t.Errorf("%s carries %s after the restart and the monitoring workload %s; a held stamp "+
						"that is never applied leaves it on a file that is gone", name, got, want)
				}
				if since := heldSince(t, c, name); since != "" {
					t.Errorf("%s still says its stamp is held since %s", name, since)
				}
			}
		})
	}
}

// A node the control plane never takes out of in_restart must not keep the
// management API on a cluster file whose coordinators are gone.
func TestAStampHeldForARestartIsAppliedAfterItsLimit(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 17, 51, 0, 0, time.UTC)
	cp := localControlPlane()
	c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"), storageNodeReporting("in_restart"))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Now: func() time.Time { return now }}
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	before := stampOf(t, c, ComponentWebAPI)
	if before == "" {
		t.Fatal("a first install during a restart carries no stamp; there is no stamp to keep then")
	}
	if since := heldSince(t, c, ComponentWebAPI); since != "" {
		t.Fatalf("nothing is held on a file that has not changed, and the Deployment says since %s", since)
	}

	moveCoordinators(t, c, "sb:def@10.0.0.2:4500")
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply at the move: %v", err)
	}
	if got := heldSince(t, c, ComponentWebAPI); got != "2026-12-01T17:51:00Z" {
		t.Fatalf("the stamp is held since %q, want the time of the first pass that held it", got)
	}

	now = now.Add(stampHoldLimit - time.Minute)
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply within the limit: %v", err)
	}
	if got := stampOf(t, c, ComponentWebAPI); got != before {
		t.Errorf("the management API was restamped within the limit: %s -> %s", before, got)
	}
	if got := heldSince(t, c, ComponentWebAPI); got != "2026-12-01T17:51:00Z" {
		t.Errorf("within the limit the hold began at %q; a hold that starts again on every pass has no limit", got)
	}

	now = now.Add(2 * time.Minute)
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply past the limit: %v", err)
	}
	want := stampOf(t, c, ComponentMonitoring)
	for _, name := range restartDrivers {
		if got := stampOf(t, c, name); got != want {
			t.Errorf("past the limit %s still carries %s, and the file's hash is %s", name, got, want)
		}
		if since := heldSince(t, c, name); since != "" {
			t.Errorf("%s still says its stamp is held since %s after it was applied", name, since)
		}
	}
}

func TestACoordinatorMoveWithNoRestartInFlightRollsAtOnce(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"), storageNodeReporting("online"))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	before := stampOf(t, c, ComponentWebAPI)

	moveCoordinators(t, c, "sb:ghi@10.0.0.3:4500")
	if err := onePass(ctx, r, cp); err != nil {
		t.Fatalf("apply at the move: %v", err)
	}
	for _, name := range restartDrivers {
		if got := stampOf(t, c, name); got == before {
			t.Errorf("%s kept its stamp across a coordinator move with every storage node online", name)
		}
		if since := heldSince(t, c, name); since != "" {
			t.Errorf("%s says its stamp is held since %s with no restart in flight", name, since)
		}
	}
}

// A node being deleted reports the last status it had, and nothing restarts it.
func TestANodeBeingDeletedIsNotARestartInFlight(t *testing.T) {
	node := storageNodeReporting("in_restart")
	if !node.RestartInFlight() {
		t.Fatal("a node the control plane reports in_restart is not a restart in flight")
	}
	deleting := metav1.NewTime(time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC))
	node.DeletionTimestamp = &deleting
	if node.RestartInFlight() {
		t.Error("a node being deleted counts as a restart in flight, and holds the stamp for its limit")
	}
	for _, status := range []string{"online", "offline", "unreachable", "", "in_creation"} {
		if storageNodeReporting(status).RestartInFlight() {
			t.Errorf("a node reporting %q counts as a restart in flight", status)
		}
	}
}

func TestANodeEnteringOrLeavingARestartReconcilesTheControlPlane(t *testing.T) {
	p := nodeHoldChanged()
	online, offline := storageNodeReporting("online"), storageNodeReporting("offline")
	shutdown, restart := storageNodeReporting("in_shutdown"), storageNodeReporting("in_restart")

	for _, tc := range []struct {
		name     string
		old, new *simplyblockv1alpha2.StorageNode
		want     bool
	}{
		{"is shut down", online, shutdown, true},
		{"goes from shutdown to restart", shutdown, restart, false},
		{"a status write inside the restart", restart, restart, false},
		{"comes back", restart, online, true},
		{"fails its restart", restart, offline, true},
		{"goes offline by itself", online, offline, false},
	} {
		if got := p.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
			t.Errorf("%s: reconciles = %v, want %v", tc.name, got, tc.want)
		}
	}
	// What the add's own predicate passed is still passed.
	slot := storageNodeIn(simplyblockv1alpha2.StorageNodeStepAwaitingSlot)
	posting := storageNodeIn(simplyblockv1alpha2.StorageNodeStepPosting)
	if !p.Update(event.UpdateEvent{ObjectOld: slot, ObjectNew: posting}) {
		t.Error("a node taking its slot no longer reconciles the control plane")
	}
}

func hostMaintenanceIn(phase simplyblockv1alpha2.StorageNodeOpsPhase, step simplyblockv1alpha2.StorageNodeOpsStep,
) *simplyblockv1alpha2.StorageNodeOps {
	return &simplyblockv1alpha2.StorageNodeOps{
		ObjectMeta: metav1.ObjectMeta{Name: theNode + "-maintenance", Namespace: testNamespace},
		Spec: simplyblockv1alpha2.StorageNodeOpsSpec{
			NodeRef: theNode,
			Action:  simplyblockv1alpha2.StorageNodeOpsActionHostMaintenance,
		},
		Status: simplyblockv1alpha2.StorageNodeOpsStatus{
			Phase: phase,
			Step:  statemachine.KubeSnapshot{State: string(step)},
		},
	}
}

// Regression: 2026-12-01-restart-orphaned-by-roll, as it went on a cluster
// running the hold on in_restart alone. The coordinators move when the worker
// is back, and so does the restart of its storage node, a few seconds later:
// the file changed with the node still offline, the management API was rolled,
// and the restart began under the roll (19:50:00 and 19:50:05). A node whose
// maintenance is waiting for its host is a node about to be restarted.
func TestACoordinatorMoveWhileAHostIsAwaitedDoesNotRollTheAPI(t *testing.T) {
	for _, step := range []simplyblockv1alpha2.StorageNodeOpsStep{
		simplyblockv1alpha2.StorageNodeOpsStepAwaitingHost, simplyblockv1alpha2.StorageNodeOpsStepRestarting,
	} {
		t.Run(string(step), func(t *testing.T) {
			ctx := context.Background()
			cp := localControlPlane()
			c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"), storageNodeReporting("offline"),
				hostMaintenanceIn(simplyblockv1alpha2.StorageNodeOpsPhaseRunning, step))
			r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
			if err := onePass(ctx, r, cp); err != nil {
				t.Fatalf("first apply: %v", err)
			}
			before := stampOf(t, c, ComponentWebAPI)

			moveCoordinators(t, c, "sb:def@10.0.0.2:4500")
			if err := onePass(ctx, r, cp); err != nil {
				t.Fatalf("apply at the move: %v", err)
			}
			for _, name := range restartDrivers {
				if got := stampOf(t, c, name); got != before {
					t.Errorf("%s was restamped %s -> %s with a host maintenance in %s; the node's restart "+
						"begins under the roll", name, before, got, step)
				}
			}
		})
	}
}

func TestAMaintenanceNotAboutToRestartItsNodeHoldsNoStamp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		phase simplyblockv1alpha2.StorageNodeOpsPhase
		step  simplyblockv1alpha2.StorageNodeOpsStep
	}{
		{"finished, with the step it ended in", simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded,
			simplyblockv1alpha2.StorageNodeOpsStepAwaitingHost},
		{"failed while it waited", simplyblockv1alpha2.StorageNodeOpsPhaseFailed,
			simplyblockv1alpha2.StorageNodeOpsStepAwaitingHost},
		{"not admitted yet", simplyblockv1alpha2.StorageNodeOpsPhasePending, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cp := localControlPlane()
			c := newClient(t, cp, clusterFileConfigMap("sb:abc@10.0.0.1:4500"), storageNodeReporting("offline"),
				hostMaintenanceIn(tc.phase, tc.step))
			r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
			if err := onePass(ctx, r, cp); err != nil {
				t.Fatalf("first apply: %v", err)
			}
			before := stampOf(t, c, ComponentWebAPI)

			moveCoordinators(t, c, "sb:def@10.0.0.2:4500")
			if err := onePass(ctx, r, cp); err != nil {
				t.Fatalf("apply at the move: %v", err)
			}
			if got := stampOf(t, c, ComponentWebAPI); got == before {
				t.Error("the management API kept its stamp for a maintenance that restarts nothing")
			}
		})
	}
}
