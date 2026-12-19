// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controller

// Tests of spec.targetPoolUUID: a pair whose copies land in one pool of the
// target cluster. Two pairs toward the same cluster with different pools have
// a backend target each.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

const (
	poolGuest1 = "6f1c2b8e-0d4a-4c1e-9a2b-3c4d5e6f7a81"
	poolGuest2 = "7a2d3c9f-1e5b-4d2f-8b3c-4d5e6f7a8b92"
)

// targetServer is a control plane that lists existing and records the
// create-target body it gets.
func targetServer(t *testing.T, existing []map[string]any, posted *map[string]any) {
	t.Helper()
	srv := newAPIServer(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet {
			resp, _ := json.Marshal(existing)
			_, _ = w.Write(resp)
			return
		}
		*posted = map[string]any{}
		_ = json.NewDecoder(req.Body).Decode(posted)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + tgtBackendUUID + `"}`))
	})
	t.Setenv("SIMPLYBLOCK_WEBAPI_BASE_URL", srv.URL)
}

func TestSitePair_TargetPoolIsSentWithTheTarget(t *testing.T) {
	var posted map[string]any
	targetServer(t, nil, &posted)
	pair := newSitePair()
	pair.Spec.TargetPoolUUID = poolGuest1
	r, cl := newSitePairReconciler(t, testCluster("default", "cluster1", "src-uuid"),
		testCluster("default", "cluster2", "tgt-uuid"), pair)

	if _, err := r.Reconcile(context.Background(), sitePairRequest("pair1")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if posted["target_pool_id"] != poolGuest1 {
		t.Fatalf("create-target body %v, want target_pool_id %s", posted, poolGuest1)
	}
	if posted["target_name"] == "simplyblock-repl-cluster2" {
		t.Errorf("a pool's target took the name of the cluster's target without a pool: %v", posted["target_name"])
	}
	if got := getSitePair(t, cl); got.Status.BackendTargetID != tgtBackendUUID {
		t.Errorf("BackendTargetID = %q", got.Status.BackendTargetID)
	}
}

func TestSitePair_ATargetIntoAnotherPoolIsNotReused(t *testing.T) {
	var posted map[string]any
	targetServer(t, []map[string]any{
		{"id": "tgt-no-pool", "target_cluster_id": "tgt-uuid", "target_pool_uuid": nil},
		{"id": "tgt-guest2", "target_cluster_id": "tgt-uuid", "target_pool_uuid": poolGuest2},
	}, &posted)
	pair := newSitePair()
	pair.Spec.TargetPoolUUID = poolGuest1
	r, cl := newSitePairReconciler(t, testCluster("default", "cluster1", "src-uuid"),
		testCluster("default", "cluster2", "tgt-uuid"), pair)

	if _, err := r.Reconcile(context.Background(), sitePairRequest("pair1")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if posted == nil {
		t.Fatal("no target was created; the pair reused a target into another pool")
	}
	if got := getSitePair(t, cl); got.Status.BackendTargetID != tgtBackendUUID {
		t.Errorf("BackendTargetID = %q, want the created %s", got.Status.BackendTargetID, tgtBackendUUID)
	}
}

func TestSitePair_ATargetIntoTheSamePoolIsReused(t *testing.T) {
	var posted map[string]any
	targetServer(t, []map[string]any{
		{"id": "tgt-guest2", "target_cluster_id": "tgt-uuid", "target_pool_uuid": poolGuest2},
		{"id": "tgt-guest1", "target_cluster_id": "tgt-uuid", "target_pool_uuid": poolGuest1},
	}, &posted)
	pair := newSitePair()
	pair.Spec.TargetPoolUUID = poolGuest1
	r, cl := newSitePairReconciler(t, testCluster("default", "cluster1", "src-uuid"),
		testCluster("default", "cluster2", "tgt-uuid"), pair)

	if _, err := r.Reconcile(context.Background(), sitePairRequest("pair1")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if posted != nil {
		t.Errorf("a target was created: %v", posted)
	}
	if got := getSitePair(t, cl); got.Status.BackendTargetID != "tgt-guest1" {
		t.Errorf("BackendTargetID = %q, want tgt-guest1", got.Status.BackendTargetID)
	}
}

func TestSitePair_WithoutAPoolReusesOnlyATargetWithoutOne(t *testing.T) {
	var posted map[string]any
	targetServer(t, []map[string]any{
		{"id": "tgt-guest1", "target_cluster_id": "tgt-uuid", "target_pool_uuid": poolGuest1},
		{"id": "tgt-no-pool", "target_cluster_id": "tgt-uuid", "target_pool_uuid": nil},
	}, &posted)
	r, cl := newSitePairReconciler(t, testCluster("default", "cluster1", "src-uuid"),
		testCluster("default", "cluster2", "tgt-uuid"), newSitePair())

	if _, err := r.Reconcile(context.Background(), sitePairRequest("pair1")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if posted != nil {
		t.Errorf("a target was created: %v", posted)
	}
	if got := getSitePair(t, cl); got.Status.BackendTargetID != "tgt-no-pool" {
		t.Errorf("BackendTargetID = %q, want tgt-no-pool", got.Status.BackendTargetID)
	}
}
