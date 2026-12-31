// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a refused node call says as an error.
//
// The client returns atlas-lib's StatusError for it. Its text reaches the
// StorageNodeOps status and its events, so it carries the control plane's own
// message and not the body as it arrived.

package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	atlascp "github.com/simplyblock/atlas/controlplane"

	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// Regression: simplyblock-operator#1014 review. A refused call printed the
// whole response body, so a stack trace reached the operation's status.
func TestARefusedCallIsAStatusErrorWithOnlyTheControlPlanesMessage(t *testing.T) {
	body := `{"error":"Preconditions are not met","detail":"Can not suspend node n1: node is offline",` +
		`"stacktrace":"Traceback (most recent call last): File \"/app/x.py\""}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body + "\n"))
	}))
	defer server.Close()
	api := &httpControlPlane{client: webapi.NewClient(server.URL)}

	err := api.Suspend(context.Background(), "c1", "n1")

	var refusal *atlascp.StatusError
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v (%T), want a *controlplane.StatusError", err, err)
	}
	if refusal.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %d, want 400", refusal.StatusCode)
	}
	if refusal.Body != body {
		t.Errorf("Body = %q, want the whole body", refusal.Body)
	}
	if want := "POST /api/v2/clusters/c1/storage-nodes/n1/suspend: control-plane returned 400: " +
		"Preconditions are not met: Can not suspend node n1: node is offline"; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	if strings.Contains(err.Error(), "Traceback") {
		t.Errorf("Error() carries the stack trace: %q", err.Error())
	}
}
