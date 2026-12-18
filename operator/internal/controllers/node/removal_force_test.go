// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for a forced removal: spec.force reaches the control plane's three
// removal calls, the drain's shutdown, prepare-removal, and the DELETE.
//
// The control plane checks its resource floors on each of them
// (_check_ftt_allows_node_removal on the shutdown, check_removal_admission on
// the other two). A Remove with spec.force that forced only some of them got
// past the floor on those and was held or refused by the same floor on the
// rest (the single-node seed ladder on K3s, 2026-12-16; review of #1224 for
// the shutdown). force_remove accepts the floor loss on the control plane with
// a warning event, so a forced removal has to say so on every call the floor
// is checked on.
//
// A single-node seed below its third node is the exception force does not
// cover: a member that hosts volumes cannot be drained once it is down, and
// the drain refuses it before the shutdown.

package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// removalRequests sends prepare-removal and the DELETE through the HTTP client
// with force, and returns the query string each request carried. It goes
// through the wire for the reason shutdownRequests does: the control plane
// reads force_remove from the query.
func removalRequests(t *testing.T, force bool) (prepare, remove string) {
	t.Helper()
	var mu sync.Mutex
	nodePath := "/api/v2/clusters/" + opsClusterID + "/storage-nodes/" + opsNodeID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == nodePath+"/prepare-removal":
			prepare = req.URL.RawQuery
			w.WriteHeader(http.StatusAccepted)
		case req.Method == http.MethodDelete && req.URL.Path == nodePath:
			remove = req.URL.RawQuery
			_ = json.NewEncoder(w).Encode(true)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)

	api := &httpControlPlane{client: webapi.NewClient(server.URL)}
	if err := api.PrepareRemoval(context.Background(), opsClusterID, opsNodeID, force); err != nil {
		t.Fatalf("prepare-removal: %v", err)
	}
	if err := api.RemoveNode(context.Background(), opsClusterID, opsNodeID, force); err != nil {
		t.Fatalf("delete: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return prepare, remove
}

// A forced removal reaches the control plane forced on prepare-removal and on
// the DELETE, which is what lets both past the resource floors, and an unforced
// one says so on both.
func TestARemovalCarriesForceOnBothCalls(t *testing.T) {
	for _, c := range []struct {
		name  string
		force bool
		want  string
	}{
		{"forced", true, "force_remove=true"},
		{"not forced", false, "force_remove=false"},
	} {
		t.Run(c.name, func(t *testing.T) {
			prepare, remove := removalRequests(t, c.force)
			if prepare != c.want {
				t.Errorf("prepare-removal carried query %q, want %q", prepare, c.want)
			}
			if remove != c.want {
				t.Errorf("the DELETE carried query %q, want %q", remove, c.want)
			}
		})
	}
}

// spec.force on a Remove is what prepare-removal and the DELETE are sent with;
// a Remove that does not set it sends neither forced.
func TestARemovalForcesItsCallsWhenTheSpecSetsIt(t *testing.T) {
	for _, c := range []struct {
		name  string
		force *bool
		want  bool
	}{
		{"forced", ptr.To(true), true},
		{"not forced", ptr.To(false), false},
		{"force absent", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The drain is stored forced before the step runs, since the step
			// reads the stored operation rather than the one it is handed.
			drain := func() *simplyblockv1alpha2.StorageNodeOps {
				ops := aDrain()
				ops.Spec.Force = c.force
				return ops
			}

			api := aControlPlane().reporting(nodeStatusOffline)
			api.progress = RemovalProgress{Total: 2, NodeStatus: nodeStatusOffline}
			r, _ := anOpsWorld(t, api, drain())
			r.Mover = &scriptedMover{}
			if _, err := performing(t, r, drain(), stepMigratingDevices); err != nil {
				t.Fatalf("migrating devices: %v", err)
			}
			if asked := api.asked("PrepareRemoval"); asked != 1 {
				t.Fatalf("PrepareRemoval was issued %d time(s), want once", asked)
			}
			if got := api.forced["PrepareRemoval"]; got != c.want {
				t.Errorf("prepare-removal was forced = %v, want %v", got, c.want)
			}

			api = aControlPlane().reporting(nodeStatusPendingRemoval)
			r, _ = anOpsWorld(t, api, drain())
			r.Mover = &scriptedMover{}
			if _, err := performing(t, r, drain(), stepRemoving); err != nil {
				t.Fatalf("removing: %v", err)
			}
			if asked := api.asked("RemoveNode"); asked != 1 {
				t.Fatalf("RemoveNode was issued %d time(s), want once", asked)
			}
			if got := api.forced["RemoveNode"]; got != c.want {
				t.Errorf("the DELETE was forced = %v, want %v", got, c.want)
			}
		})
	}
}

// belowTheFloor is the control plane's answer to an unforced shutdown or
// prepare-removal that would take the cluster below a resource floor
// (_check_ftt_allows_node_removal): a 409, which force gets past.
func belowTheFloor() error {
	return &ControlPlaneError{Status: http.StatusConflict,
		Body: `{"detail":"removing the node leaves 2 nodes < floor 3 (n+2k)"}`}
}

// aForcedDrain is the drain with spec.force as given.
func aForcedDrain(force *bool) func() *simplyblockv1alpha2.StorageNodeOps {
	return func() *simplyblockv1alpha2.StorageNodeOps {
		ops := aDrain()
		ops.Spec.Force = force
		return ops
	}
}

// A forced removal of a running node goes through the shutdown: the shutdown
// accepts the floor loss, so the floor that refuses an unforced one does not
// hold the step, and the forced prepare-removal is reached once the node is
// down. An unforced removal is held at the shutdown by the same floor, as
// before. Neither is sent forced: force skips the control plane's other
// checks too (TestAForcedRemovalWaitsForTheRebalancing).
//
// Regression: review of #1224. The drain's shutdown was always sent unforced,
// so a forced Remove below a floor was held at ShuttingDown until its deadline
// and never reached the forced prepare-removal or DELETE.
func TestAForcedRemovalShutsARunningNodeDownPastTheFloor(t *testing.T) {
	for _, c := range []struct {
		name   string
		force  *bool
		passes bool
	}{
		{"forced", ptr.To(true), true},
		{"not forced", ptr.To(false), false},
		{"force absent", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			drain := aForcedDrain(c.force)
			api := aControlPlane().reporting(nodeStatusOnline).withPeer(opsPeerID, nodeStatusOnline).
				refusingUnforced("ShutdownNode", belowTheFloor()).
				refusingUnforced("PrepareRemoval", belowTheFloor())
			api.progress = RemovalProgress{Total: 2, NodeStatus: nodeStatusOffline}
			r, _ := anOpsWorld(t, api, drain())
			r.Mover = &scriptedMover{}

			if done, err := performing(t, r, drain(), stepValidating); err != nil || !done {
				t.Fatalf("validating: done = %v, err = %v", done, err)
			}
			done, err := performing(t, r, drain(), stepShuttingDown)
			if asked := api.asked("ShutdownNode"); asked != 1 {
				t.Fatalf("ShutdownNode was issued %d time(s), want once", asked)
			}
			if api.forced["ShutdownNode"] {
				t.Error("the shutdown was sent forced, which skips every check, not only the floors")
			}
			if got := api.floorLossAccepted["ShutdownNode"]; got != c.passes {
				t.Errorf("the shutdown accepted the floor loss = %v, want %v", got, c.passes)
			}
			if !c.passes {
				var blocked *blockedStepError
				if done || !errors.As(err, &blocked) || blocked.reason != RemovalDeferred {
					t.Errorf("done, err = %v, %v; want the unforced shutdown held as %s",
						done, err, RemovalDeferred)
				}
				return
			}
			if err != nil || !done {
				t.Fatalf("shutting down: done = %v, err = %v; want the forced shutdown accepted", done, err)
			}

			api.reporting(nodeStatusOffline)
			r, _ = anOpsWorld(t, api, drain())
			r.Mover = &scriptedMover{}
			if _, err := performing(t, r, drain(), stepMigratingDevices); err != nil {
				t.Fatalf("migrating devices: %v", err)
			}
			if asked := api.asked("PrepareRemoval"); asked != 1 {
				t.Fatalf("PrepareRemoval was issued %d time(s), want once", asked)
			}
			if !api.forced["PrepareRemoval"] {
				t.Error("prepare-removal was sent unforced after a forced shutdown")
			}
		})
	}
}

// A forced removal accepts the floor loss and nothing else: a shutdown the
// control plane refuses for another reason, here a rebalancing still running,
// holds the step as for an unforced removal, until the refusal clears.
//
// Regression: the 1+1 seed ladder on K3s, 2026-12-18. The shutdown was sent
// with force, which skips every check, and it took the second of two nodes
// down while the rebalancing after the previous shrink still had stripes with
// both chunks on it. Those were lost.
func TestAForcedRemovalWaitsForTheRebalancing(t *testing.T) {
	drain := aForcedDrain(ptr.To(true))
	api := aControlPlane().reporting(nodeStatusOnline).withPeer(opsPeerID, nodeStatusOnline).
		refusing("ShutdownNode", &ControlPlaneError{Status: http.StatusConflict,
			Body: `{"detail":"shutting down node n1 is refused: the cluster is rebalancing after an outage"}`})
	r, _ := anOpsWorld(t, api, drain())
	r.Mover = &scriptedMover{}

	if done, err := performing(t, r, drain(), stepValidating); err != nil || !done {
		t.Fatalf("validating: done = %v, err = %v", done, err)
	}
	done, err := performing(t, r, drain(), stepShuttingDown)
	var blocked *blockedStepError
	if done || !errors.As(err, &blocked) || blocked.reason != RemovalDeferred {
		t.Fatalf("done, err = %v, %v; want the shutdown held as %s while rebalancing",
			done, err, RemovalDeferred)
	}
	if api.forced["ShutdownNode"] {
		t.Error("the shutdown was sent forced past the rebalancing")
	}
	if !api.floorLossAccepted["ShutdownNode"] {
		t.Error("the shutdown of a forced removal did not accept the floor loss")
	}
}

// The removal shutdown reaches the control plane as accept_floor_loss in the
// query, never as force, and with nothing when the floor loss is not accepted.
func TestTheRemovalShutdownSendsAcceptFloorLoss(t *testing.T) {
	for _, accept := range []bool{true, false} {
		var query string
		nodePath := "/api/v2/clusters/" + opsClusterID + "/storage-nodes/" + opsNodeID
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodPost && req.URL.Path == nodePath+"/shutdown" {
				query = req.URL.RawQuery
				w.WriteHeader(http.StatusAccepted)
				return
			}
			http.NotFound(w, req)
		}))
		api := &httpControlPlane{client: webapi.NewClient(server.URL)}
		if err := api.ShutdownNodeForRemoval(context.Background(), opsClusterID, opsNodeID, accept); err != nil {
			t.Fatalf("accept=%v: %v", accept, err)
		}
		server.Close()
		want := ""
		if accept {
			want = "accept_floor_loss=true"
		}
		if query != want || strings.Contains(query, "force") {
			t.Errorf("accept=%v: query %q, want %q", accept, query, want)
		}
	}
}

// aSeedWorld is the drain's world on a single-node seed whose node under
// removal holds one movable volume, with the given peers beside it.
func aSeedWorld(
	t *testing.T, force *bool, holding bool, peers ...string,
) (*StorageNodeOpsReconciler, *scriptedControlPlane) {
	t.Helper()
	drain := aForcedDrain(force)
	api := aControlPlane()
	for _, peer := range peers {
		api.withPeer(peer, nodeStatusOnline)
	}
	var objects []client.Object
	if holding {
		api.holding(onNode("volume-1", "pvc-abc"))
		objects = append(objects, aPersistentVolume("pv-1", "volume-1"), aClaim("pv-1", false))
	}
	r, apiClient := anOpsWorld(t, api, append(objects, drain())...)
	r.Mover = &scriptedMover{}

	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Name: opsCluster, Namespace: opsNamespace}
	if err := apiClient.Get(context.Background(), key, &cluster); err != nil {
		t.Fatalf("read the cluster: %v", err)
	}
	cluster.Spec.SingleNodeSeed = ptr.To(true)
	if err := apiClient.Update(context.Background(), &cluster); err != nil {
		t.Fatalf("make the cluster a seed: %v", err)
	}
	return r, api
}

// A seed below its third node has no secondary: every volume of a member has
// its one path on that member, and the control plane refuses to remove a
// member that hosts any, forced or not (check_removal_admission). A forced
// shutdown would already have taken those volumes offline, so the removal
// fails at Validating, before anything touches the node, and says what to do.
func TestASeedMemberHostingVolumesIsNotShutDownForItsRemoval(t *testing.T) {
	for _, c := range []struct {
		name  string
		force *bool
	}{
		{"forced", ptr.To(true)},
		{"not forced", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, api := aSeedWorld(t, c.force, true, opsPeerID)

			_, err := performing(t, r, aForcedDrain(c.force)(), stepValidating)

			var fatal *terminalStepError
			if !errors.As(err, &fatal) {
				t.Fatalf("err = %v, want the removal failed before the shutdown", err)
			}
			for _, want := range []string{"single-node seed", "1 volume", "only path"} {
				if !strings.Contains(fatal.Error(), want) {
					t.Errorf("message = %q, want it to say %q", fatal.Error(), want)
				}
			}
			if asked := api.asked("ShutdownNode") + api.asked("PrepareRemoval"); asked != 0 {
				t.Errorf("the node was acted on %d time(s) for a removal the control plane refuses", asked)
			}
		})
	}
}

// The seed rule is about volumes on their only path. A seed member that hosts
// none may leave (forced, the control plane admits it), and a seed that has
// grown to three nodes gives every volume a secondary, so its members are
// drained like any other.
func TestASeedMemberWithoutSinglePathVolumesIsDrained(t *testing.T) {
	for _, c := range []struct {
		name    string
		holding bool
		peers   []string
	}{
		{"no volume, two members", false, []string{opsPeerID}},
		{"a volume, three members", true, []string{opsPeerID, "node-3333"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, api := aSeedWorld(t, ptr.To(true), c.holding, c.peers...)

			done, err := performing(t, r, aForcedDrain(ptr.To(true))(), stepValidating)
			if err != nil || !done {
				t.Fatalf("validating: done = %v, err = %v; want the drain admitted", done, err)
			}
			if asked := api.asked("ShutdownNode"); asked != 0 {
				t.Errorf("ShutdownNode was issued %d time(s) from Validating", asked)
			}
		})
	}
}
