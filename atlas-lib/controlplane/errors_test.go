// What a refused control-plane call says as an error.
//
// A consumer puts a StatusError's text into Kubernetes events and status
// messages, which anyone who can read the object can read, so the text carries
// the control plane's own message and not the response body as it arrived.

package controlplane

import (
	"strings"
	"testing"
)

// Regression: simplyblock-operator#1014 review. StatusError printed the whole
// trimmed body, so a stack trace or an HTML page from a proxy reached the
// StorageCluster's events and status through every atlas-client call.
func TestStatusErrorCarriesOnlyTheControlPlanesMessage(t *testing.T) {
	const body = `{"error":"Preconditions are not met","detail":"distr_ndcs must be positive",` +
		`"stacktrace":"Traceback (most recent call last): File \"/app/simplyblock_core/db.py\""}`
	err := &StatusError{Op: "create cluster", StatusCode: 400, Body: body}

	got := err.Error()
	if want := "create cluster: control-plane returned 400: " +
		"Preconditions are not met: distr_ndcs must be positive"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if strings.Contains(got, "Traceback") {
		t.Errorf("Error() carries the stack trace: %q", got)
	}
	if err.Body != body {
		t.Errorf("Body = %q, want the response kept whole for callers that classify it", err.Body)
	}
}

func TestStatusErrorLeavesOutAnHTMLPage(t *testing.T) {
	err := &StatusError{Op: "get cluster", StatusCode: 502, Body: "<html><h1>502 Bad Gateway</h1></html>"}
	if got, want := err.Error(), "get cluster: control-plane returned 502: HTML response omitted"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestStatusErrorWithoutABody(t *testing.T) {
	err := &StatusError{Op: "get cluster", StatusCode: 503}
	if got, want := err.Error(), "get cluster: control-plane returned 503"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}
