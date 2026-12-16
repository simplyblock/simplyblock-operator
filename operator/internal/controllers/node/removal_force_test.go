// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for a forced removal: spec.force reaches the control plane's two
// removal calls, prepare-removal and the DELETE, as force_remove.
//
// The control plane's removal admission (check_removal_admission) is applied
// by the shutdown, by prepare-removal, and by the DELETE alike. A Remove with
// spec.force that forced only the shutdown got past the node floor there and
// was refused one step later, on prepare-removal, by the same floor (the
// single-node seed ladder on K3s, 2026-12-16). force_remove accepts the floor
// loss on the control plane with a warning event, so a forced removal has to
// say so on every call the floor is checked on.

package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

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
