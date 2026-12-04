package cluster

// A cluster's event log is streamed while the cluster is, so the event bridge
// can record its entries on the cluster's objects
// (design-control-plane-event-bridge.md §5).

import (
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer"
)

func TestASyncedClusterStreamsItsEventLogUntilItGoes(t *testing.T) {
	scopes := cpinformer.NewScopeSetForTest()
	r := newClusterReconciler(t, &fakeControlPlane{}, &recorder{}, newTestCluster())
	r.EventLogScopes = scopes
	reporting(r, "active", false)

	reconcileCluster(t, r, 1)
	if scopes.Len() != 1 {
		t.Fatalf("%d event log scopes open, want the cluster's", scopes.Len())
	}

	r.closeStreams(testClusterUUID)
	if scopes.Len() != 0 {
		t.Errorf("%d event log scopes open after the cluster went", scopes.Len())
	}
}
