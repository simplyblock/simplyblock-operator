package node

// What a StorageNode tells about the state the control plane reports for it:
// every change of its phase is one event, a Warning when the node can carry
// less than before and a Normal when it is back, naming the node, its worker
// and the control plane's own word for the state. A pass that changes nothing
// tells nothing.

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// phaseEvents empties the reconciler's fake recorder.
func phaseEvents(r *StorageNodeReconciler) []string {
	rec := r.Recorder.(*events.FakeRecorder)
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// onlineNode is a reconciler whose node has been synced Online once, its
// events drained.
func onlineNode(t *testing.T) (*StorageNodeReconciler, *scriptedControlPlane) {
	t.Helper()
	api := aControlPlane()
	r, apiClient := aSteadyNode(t, api)
	settle(t, r)
	if phase := nodeRead(t, apiClient).Status.Phase; phase != simplyblockv1alpha2.StorageNodePhaseOnline {
		t.Fatalf("phase %q, want Online to start from", phase)
	}
	phaseEvents(r)
	return r, api
}

// oneEvent is the single event a pass recorded, failing on any other count.
func oneEvent(t *testing.T, r *StorageNodeReconciler) string {
	t.Helper()
	got := phaseEvents(r)
	if len(got) != 1 {
		t.Fatalf("events %q, want exactly one", got)
	}
	return got[0]
}

func expectEvent(t *testing.T, got, prefix string, words ...string) {
	t.Helper()
	if !strings.HasPrefix(got, prefix+" ") {
		t.Errorf("event %q, want %s", got, prefix)
	}
	for _, w := range words {
		if !strings.Contains(got, w) {
			t.Errorf("event %q does not mention %q", got, w)
		}
	}
}

func TestANodeGoingOfflineIsAWarningOnce(t *testing.T) {
	r, api := onlineNode(t)
	api.reporting(nodeStatusOffline)

	settle(t, r)
	expectEvent(t, oneEvent(t, r), "Warning "+NodeOffline, opsNodeID, opsWorker, `"offline"`, "was Online")

	settle(t, r)
	if got := phaseEvents(r); len(got) != 0 {
		t.Errorf("events %q on a pass that changed nothing, want none", got)
	}
}

func TestANodeLosingADeviceIsDegraded(t *testing.T) {
	r, api := onlineNode(t)
	reading := api.nodes[opsNodeID]
	reading.DevicesCount, reading.OnlineDevicesCount = 4, 3
	api.nodes[opsNodeID] = reading

	settle(t, r)

	expectEvent(t, oneEvent(t, r), "Warning "+NodeDegraded, opsNodeID, "3 of 4 devices online")
}

func TestANodeTheControlPlaneCannotReachHasFailed(t *testing.T) {
	r, api := onlineNode(t)
	api.reporting("unreachable")

	settle(t, r)

	expectEvent(t, oneEvent(t, r), "Warning "+NodeFailed, opsNodeID, `"unreachable"`)
}

func TestANodeComingBackSaysWhereItWas(t *testing.T) {
	r, api := onlineNode(t)
	api.reporting(nodeStatusOffline)
	settle(t, r)
	phaseEvents(r)
	api.reporting(nodeStatusOnline)

	settle(t, r)

	expectEvent(t, oneEvent(t, r), "Normal "+NodeOnline, opsNodeID, "was Offline")
}

func TestARestartAndARemovalAreProgressNotWarnings(t *testing.T) {
	for status, reason := range map[string]string{
		nodeStatusInRestart:      NodeRestarting,
		nodeStatusPendingRemoval: NodeRemoving,
		nodeStatusRemoved:        NodeRemoved,
	} {
		t.Run(status, func(t *testing.T) {
			r, api := onlineNode(t)
			api.reporting(status)

			settle(t, r)

			expectEvent(t, oneEvent(t, r), "Normal "+reason, opsNodeID)
		})
	}
}

func TestANodeTheControlPlaneForgotIsAWarning(t *testing.T) {
	r, api := onlineNode(t)
	delete(api.nodes, opsNodeID)

	settle(t, r)

	expectEvent(t, oneEvent(t, r), "Warning "+BackendNodeMissing, opsNodeID, opsClusterID)
}

// Provisioning is also a node held back for other reasons than a restart; only
// the control plane's restart is announced as one.
func TestOnlyARealRestartIsAnnouncedAsOne(t *testing.T) {
	r, api := onlineNode(t)
	api.reporting(nodeStatusInCreation)

	settle(t, r)

	for _, e := range phaseEvents(r) {
		if strings.Contains(e, NodeRestarting) {
			t.Errorf("event %q for a node the control plane is not restarting", e)
		}
	}
}

// A node back from a control-plane restart is a recovery, and says so: the
// restart passes through Provisioning, not Offline.
func TestANodeBackFromARestartSaysItRecovered(t *testing.T) {
	r, api := onlineNode(t)
	api.reporting(nodeStatusInRestart)
	settle(t, r)
	phaseEvents(r)
	api.reporting(nodeStatusOnline)

	settle(t, r)

	expectEvent(t, oneEvent(t, r), "Normal "+NodeOnline, opsNodeID, "online again after a restart")
}

// Provisioning a node for the first time is not a recovery.
func TestANewNodeComingOnlineIsNoRecovery(t *testing.T) {
	r, api := onlineNode(t)
	api.reporting(nodeStatusInCreation)
	settle(t, r)
	phaseEvents(r)
	api.reporting(nodeStatusOnline)

	settle(t, r)

	if got := oneEvent(t, r); strings.Contains(got, "again") {
		t.Errorf("event %q calls a first start a recovery", got)
	}
}

// podListingFails makes every SPDK pod lookup fail, which is how the network
// sync after the status write fails when the node's pod is going away.
func podListingFails(r *StorageNodeReconciler) {
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, pods := list.(*corev1.PodList); pods {
				return errors.New("listing pods: connection refused")
			}
			return c.List(ctx, list, opts...)
		},
	})
}

// The phase is written before the network is synced, so a sync that fails
// leaves the new phase stored: announcing it only after the sync lost the
// event for good, since the next pass finds nothing changed. Offline is when
// the SPDK pod is most likely gone and the sync most likely to fail.
func TestAPhaseChangeIsAnnouncedEvenWhenTheNetworkSyncFails(t *testing.T) {
	r, apiClient := onANetwork(t, onDefinition("storage-a"),
		anSPDKPodHolding(corev1.PodRunning, attachedAs("10.10.10.101")))
	settle(t, r)
	settle(t, r)
	if phase := nodeRead(t, apiClient).Status.Phase; phase == simplyblockv1alpha2.StorageNodePhaseOffline {
		t.Fatalf("phase %q to start from, want anything but Offline", phase)
	}
	phaseEvents(r)
	r.API.(*scriptedControlPlane).reporting(nodeStatusOffline)
	podListingFails(r)

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName},
	}); err == nil {
		t.Fatal("the pass succeeded, want the network sync to fail")
	}

	if phase := nodeRead(t, apiClient).Status.Phase; phase != simplyblockv1alpha2.StorageNodePhaseOffline {
		t.Fatalf("phase %q, want Offline written before the sync", phase)
	}
	expectEvent(t, oneEvent(t, r), "Warning "+NodeOffline, opsNodeID, `"offline"`)
}
