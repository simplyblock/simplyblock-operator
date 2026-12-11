// The rolling restart's shutdown tells the control plane that the node is
// coming back. The control plane then judges it without the resource floors,
// which keep a cluster from being shrunk below n+2k: a three-node 1+1 cluster
// sits exactly at its node floor, and every plain shutdown of it is refused.

package cluster

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// Regression: RollingRestart on a three-node 1+1 cluster held at its first
// node, because the control plane refused the shutdown on the node floor
// (EKS, 2026-12-10).
func TestTheRollingRestartShutdownSaysTheNodeIsRestarted(t *testing.T) {
	var method, path, restart, force string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		restart, force = r.URL.Query().Get("restart"), r.URL.Query().Get("force")
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)
	api := NewControlPlane(func(context.Context) string { return srv.URL }, nil)

	if err := api.ShutdownNode(context.Background(),
		"4f0c0000-0000-4000-8000-00000000000a", "4f0c0000-0000-4000-8000-00000000000b"); err != nil {
		t.Fatalf("ShutdownNode: %v", err)
	}

	want := "/api/v2/clusters/4f0c0000-0000-4000-8000-00000000000a/storage-nodes/4f0c0000-0000-4000-8000-00000000000b/shutdown"
	if method != http.MethodPost || path != want {
		t.Errorf("request = %s %s, want POST %s", method, path, want)
	}
	if ok, _ := strconv.ParseBool(restart); !ok {
		t.Errorf("restart = %q, want true: the node is started again by the next step", restart)
	}
	if force != "" {
		t.Errorf("force = %q, want unset: every guard but the floors still applies", force)
	}
}
