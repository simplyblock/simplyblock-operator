// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a refused node call says as an error.
//
// A ControlPlaneError's text reaches the StorageNodeOps status and its events,
// so it carries the control plane's own message and not the body as it arrived.

package node

import (
	"net/http"
	"strings"
	"testing"
)

// Regression: simplyblock-operator#1014 review. ControlPlaneError printed the
// whole response body, so a stack trace reached the node operation's status.
func TestARefusalCarriesOnlyTheControlPlanesMessage(t *testing.T) {
	body := `{"error":"Preconditions are not met","detail":"Can not remove node n1: node is online",` +
		`"stacktrace":"Traceback (most recent call last): File \"/app/x.py\""}`
	refusal := &ControlPlaneError{Status: http.StatusBadRequest, Body: body}

	got := refusal.Error()
	if want := "the control plane answered 400: Preconditions are not met: " +
		"Can not remove node n1: node is online"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if strings.Contains(got, "Traceback") {
		t.Errorf("Error() carries the stack trace: %q", got)
	}
	if refusal.Body != body {
		t.Error("Body was changed; refusalReason reads it whole")
	}
}
