// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A test for the runner's /metrics, against a stand-in for the guest agent.

package runner

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTheGuestsMetricsAreServedByThePod(t *testing.T) {
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "guest "+r.URL.Path)
	}))
	scrape := func() (int, string) {
		rec := httptest.NewRecorder()
		GuestMetrics(strings.TrimPrefix(guest.URL, "http://")).
			ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return rec.Code, rec.Body.String()
	}
	if code, body := scrape(); code != http.StatusOK || body != "guest /metrics" {
		t.Errorf("got %d %q, want the guest's metrics", code, body)
	}
	guest.Close()
	if code, _ := scrape(); code != http.StatusBadGateway {
		t.Errorf("a guest that is gone answered %d, want %d", code, http.StatusBadGateway)
	}
}
