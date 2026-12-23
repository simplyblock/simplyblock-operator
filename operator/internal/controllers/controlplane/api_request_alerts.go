// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The management API's own requests: how long they take and how many fail.
//
// The API counts its requests per route and answer class
// (prometheus_fastapi_instrumentator: http_requests_total and
// http_request_duration_seconds) and serves the counts at /_meta/metrics,
// which takes no token. Each pod counts its own, so the job reads every pod,
// not the Service, which answers a scrape from one replica.
//
// Two alerts read them (platformAlerts). The counters run from each pod's
// start, so the rules take a rate over a window: the last few minutes, where
// the quotient of the plain counters is the mean since the start. An API that
// does not answer at all is SimplyblockControlPlaneNotReady, which mutes these
// (alertmanager.go).

package controlplane

import (
	"fmt"
	"strings"
)

const (
	// apiRequestsJob is the scrape job of the API pods' request metrics. The
	// alerts select it, so the http_request series of anything else the
	// Prometheus scrapes are not read as the API's.
	apiRequestsJob = "simplyblock_api"

	// apiRequestsPath is where the API serves them.
	apiRequestsPath = "/_meta/metrics"

	// apiRequestWindow is the stretch of requests the alerts judge.
	apiRequestWindow = "5m"

	// apiLatencySeconds is the mean time an API request may take. Most calls
	// answer in milliseconds; a volume create or a snapshot takes seconds.
	// A mean this high over every route means callers time out.
	apiLatencySeconds = 5

	// apiErrorRatio is the share of requests the API may answer with a 5xx.
	apiErrorRatio = 0.05
)

// apiRequests selects the API's requests but the ones for its own endpoints
// under /_meta (scrapes, health checks), with extra matchers. The API labels
// an answer by its class ("5xx"); a matcher on the class also matches the
// plain code, should the API stop grouping them.
func apiRequests(metric string, matchers ...string) string {
	all := append([]string{`job="` + apiRequestsJob + `"`, `handler!~".*/_meta/.*"`}, matchers...)
	return fmt.Sprintf("sum by (namespace) (rate(%s{%s}[%s]))", metric, strings.Join(all, ","), apiRequestWindow)
}

// apiRequestAlerts are the alerts on the API's requests.
func apiRequestAlerts() []any {
	return []any{
		alertRule("SimplyblockAPIRequestLatencyHigh",
			apiRequests("http_request_duration_seconds_sum")+" / "+apiRequests("http_request_duration_seconds_count")+
				fmt.Sprintf(" > %d", apiLatencySeconds),
			"10m", "warning",
			"The simplyblock API answers slowly",
			fmt.Sprintf("Requests to the management API have taken more than %d seconds on average for 10 minutes. "+
				"Provisioning, attaching and the operator's own reads wait on it and may time out. "+
				"Check the API pods' CPU and restarts, and FoundationDB, which every request reads.", apiLatencySeconds)),
		alertRule("SimplyblockAPIErrorRateHigh",
			apiRequests("http_requests_total", `status=~"5.."`)+" / "+apiRequests("http_requests_total")+
				fmt.Sprintf(" > %g", apiErrorRatio),
			"10m", "warning",
			"The simplyblock API answers with errors",
			fmt.Sprintf("More than %g%% of the requests to the management API have been answered with a server error "+
				"(5xx) for 10 minutes. Callers see failed operations. The API pods' logs name the failing requests; "+
				"check FoundationDB and the storage nodes the requests reach.", apiErrorRatio*100)),
	}
}

// apiRequestsScrapeJob is the job reading every API pod's request metrics,
// with the TLS settings of the storage metrics job (tls).
func apiRequestsScrapeJob(namespace, tls string) string {
	return `- job_name: ` + apiRequestsJob + `
  scrape_interval: 30s
  metrics_path: ` + apiRequestsPath + `
  kubernetes_sd_configs:
    - role: pod
      namespaces:
        names: ['` + namespace + `']
  relabel_configs:
    - source_labels: [__meta_kubernetes_pod_label_` + appLabel + `]
      action: keep
      regex: ` + ComponentWebAPI + `
    - source_labels: [__meta_kubernetes_pod_container_port_number]
      action: keep
      regex: "` + fmt.Sprint(webAPIPort) + `"
    - target_label: namespace
      replacement: ` + namespace + `
    - source_labels: [__meta_kubernetes_pod_name]
      target_label: pod
` + tls
}
