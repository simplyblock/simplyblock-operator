package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// restartRequestBody runs the trigger step of a simple action and returns the
// body of the POST the control plane received for it.
func restartRequestBody(t *testing.T, ops *simplyblockv1alpha1.StorageNodeOps) map[string]any {
	t.Helper()
	var got map[string]any
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			path = r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Errorf("request body is not JSON: %v", err)
			}
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	sn := newTestStorageNode("sn-1", opsTestNS, "sns", opsTestWorker, opsTestNodeUUID)
	r := newOpsReconciler(t, sn, ops)
	if _, err := r.runSimpleAction(context.Background(), ops, sn, nil, "cluster-uuid",
		webapi.NewClient(srv.URL)); err != nil {
		t.Fatalf("runSimpleAction returned error: %v", err)
	}
	if !strings.HasSuffix(path, "/storage-nodes/"+opsTestNodeUUID+"/"+ops.Spec.Action) {
		t.Fatalf("POST went to %q", path)
	}
	return got
}

// A restart wipes the node's journal only on the explicit request: the field
// is sent when set, and never otherwise.
func TestRestart_WipeCorruptJMIsSentOnlyWhenAskedFor(t *testing.T) {
	ops := newTestStorageNodeOps(opsTestOpsName, opsTestNS, "sn-1", utils.NodeActionRestart)
	if body := restartRequestBody(t, ops); body["wipe_corrupt_jm"] != nil {
		t.Errorf("restart without wipeCorruptJM sent wipe_corrupt_jm=%v", body["wipe_corrupt_jm"])
	}

	ops = newTestStorageNodeOps(opsTestOpsName, opsTestNS, "sn-1", utils.NodeActionRestart)
	ops.Spec.WipeCorruptJM = true
	if body := restartRequestBody(t, ops); body["wipe_corrupt_jm"] != true {
		t.Errorf("restart with wipeCorruptJM sent wipe_corrupt_jm=%v, want true", body["wipe_corrupt_jm"])
	}
}

// The field belongs to action=restart; another action does not carry it.
func TestWipeCorruptJM_IsNotSentForAnotherAction(t *testing.T) {
	ops := newTestStorageNodeOps(opsTestOpsName, opsTestNS, "sn-1", utils.NodeActionShutdown)
	ops.Spec.WipeCorruptJM = true
	if body := restartRequestBody(t, ops); body["wipe_corrupt_jm"] != nil {
		t.Errorf("shutdown sent wipe_corrupt_jm=%v", body["wipe_corrupt_jm"])
	}
}
