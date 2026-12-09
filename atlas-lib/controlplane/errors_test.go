// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a refused control-plane call says as an error.
//
// A consumer puts a StatusError's text into Kubernetes events and status
// messages, which anyone who can read the object can read, so the text carries
// the control plane's own message and not the response body as it arrived.

package controlplane

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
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

// longMessage is a control-plane message longer than any it writes on purpose,
// on more than one line.
var longMessage = "first line\n" + strings.Repeat("x", 10_000)

// assertOneBoundedLine fails a text that runs over one line or past the bound
// with room for the operation and status around the message.
func assertOneBoundedLine(t *testing.T, what, text string) {
	t.Helper()
	if strings.ContainsAny(text, "\r\n") {
		t.Errorf("%s runs over more than one line: %q", what, text[:min(len(text), 80)])
	}
	if n := utf8.RuneCountInString(text); n > maxErrorDetail+128 {
		t.Errorf("%s is %d characters, want the message cut to %d", what, n, maxErrorDetail)
	}
}

// Regression: simplyblock-operator#1014 review. A 409 the subsystem-move and
// membership endpoints answered without a detail was quoted whole beside its
// sentinel, and the messages parsed out of a move or sync-replication refusal
// were never cut, so either reached events and status at any length.
func TestARefusalCarriesOnlyTheControlPlanesMessage(t *testing.T) {
	t.Run("a conflict without a detail", func(t *testing.T) {
		body := []byte(`{"stacktrace":"Traceback (most recent call last): File \"/app/x.py\""}`)
		err := refusal("join", http.StatusConflict, body, ErrMembershipRefused)
		if !errors.Is(err, ErrMembershipRefused) {
			t.Fatalf("err = %v, want ErrMembershipRefused", err)
		}
		if strings.Contains(err.Error(), "Traceback") {
			t.Errorf("err = %q, want the body left out", err)
		}
	})
	t.Run("a conflict with an HTML page", func(t *testing.T) {
		err := refusal("join", http.StatusConflict, []byte("<html>409</html>"), ErrMembershipRefused)
		if !strings.HasSuffix(err.Error(), "HTML response omitted") {
			t.Errorf("err = %q, want the page left out", err)
		}
	})
	t.Run("a prose detail", func(t *testing.T) {
		body, _ := json.Marshal(map[string]string{"detail": longMessage})
		err := refusal("join", http.StatusConflict, body, ErrMembershipRefused)
		if !errors.Is(err, ErrMembershipRefused) {
			t.Fatalf("err = %v, want ErrMembershipRefused", err)
		}
		assertOneBoundedLine(t, "the error", err.Error())
	})
	t.Run("a move refusal", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{"detail": map[string]string{
			"reason": "MoveFailed", "message": longMessage,
		}})
		err := refusal("move", http.StatusConflict, body, nil)
		var moved *MoveRefusal
		if !errors.As(err, &moved) || moved.Message != longMessage {
			t.Fatalf("err = %v, want a MoveRefusal with its message kept whole", err)
		}
		assertOneBoundedLine(t, "the error", err.Error())
	})
	t.Run("a sync refusal", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{"detail": map[string]string{"message": longMessage}})
		err := syncError("demote", http.StatusConflict, body)
		var refused *SyncRefusedError
		if !errors.As(err, &refused) || refused.Message != longMessage {
			t.Fatalf("err = %v, want a SyncRefusedError with its message kept whole", err)
		}
		assertOneBoundedLine(t, "the error", err.Error())
	})
	t.Run("a peer site offline", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{"detail": map[string]string{"message": longMessage}})
		err := syncError("promote", http.StatusPreconditionFailed, body)
		if !errors.Is(err, ErrSyncPeerSiteOffline) {
			t.Fatalf("err = %v, want ErrSyncPeerSiteOffline", err)
		}
		assertOneBoundedLine(t, "the error", err.Error())
	})
}
