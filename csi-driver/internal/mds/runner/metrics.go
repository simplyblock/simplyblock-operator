// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The guest agent's metrics, as the pod serves them. The agent listens on the
// bridge, which only the runner reaches.

package runner

import (
	"net/http"
	"net/http/httputil"
	"net/url"
)

// GuestMetrics serves the /metrics of the guest agent at address. A guest that
// does not answer is a 502, which Prometheus records as a failed scrape.
func GuestMetrics(address string) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: address})
	// A guest still booting is not worth a log line at every scrape.
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		w.WriteHeader(http.StatusBadGateway)
	}
	return proxy
}
