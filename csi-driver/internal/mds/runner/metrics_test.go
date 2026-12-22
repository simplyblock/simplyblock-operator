// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the runner's /metrics, against an HTTP server standing in for the
// guest agent.

package runner

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTheGuestsMetricsAreServedByThePod(t *testing.T) {
	var asked string
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path
		_, _ = io.WriteString(w, "simplyblock_pnfs_mds_client_bytes_total 1\n")
	}))
	defer guest.Close()

	rec := httptest.NewRecorder()
	GuestMetrics(strings.TrimPrefix(guest.URL, "http://")).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "simplyblock_pnfs_mds_client_bytes_total 1") {
		t.Errorf("got %d %q, want the guest's metrics", rec.Code, rec.Body)
	}
	if asked != "/metrics" {
		t.Errorf("the guest was asked for %q, want /metrics", asked)
	}
}

// A guest that is booting or gone fails the scrape. An empty success would
// read as a server that carries nothing.
func TestAGuestThatDoesNotAnswerFailsTheScrape(t *testing.T) {
	guest := httptest.NewServer(http.NotFoundHandler())
	address := strings.TrimPrefix(guest.URL, "http://")
	guest.Close()

	rec := httptest.NewRecorder()
	GuestMetrics(address).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("got %d, want %d", rec.Code, http.StatusBadGateway)
	}
}
