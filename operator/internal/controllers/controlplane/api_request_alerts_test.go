// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The management API's own requests in Prometheus: how long they take and how
// many fail. The API counts them per route and answer class
// (prometheus_fastapi_instrumentator, at /_meta/metrics), each pod its own,
// so every pod is scraped, and two alerts read the last few minutes of them.

package controlplane

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// scrapeJobs is the additional scrape configuration, parsed, by job name.
func scrapeJobs(t *testing.T, cp *simplyblockv1alpha2.ControlPlane) (map[string]map[string]any, []string) {
	t.Helper()
	raw, mounted := scrapeJob(t, managementAPIObjects(cp))
	var jobs []map[string]any
	if err := yaml.Unmarshal([]byte(raw), &jobs); err != nil {
		t.Fatalf("the scrape configuration is not a list of jobs: %v\n%s", err, raw)
	}
	byName := map[string]map[string]any{}
	for _, job := range jobs {
		name, _ := job["job_name"].(string)
		if _, dup := byName[name]; dup {
			t.Errorf("job %q is defined twice", name)
		}
		byName[name] = job
	}
	return byName, mounted
}

func TestTheStorageMetricsJobIsKeptAsItWas(t *testing.T) {
	jobs, _ := scrapeJobs(t, localControlPlane())
	job, ok := jobs["simplyblock_metrics"]
	if !ok {
		t.Fatalf("no simplyblock_metrics job among %v", jobs)
	}
	if job["metrics_path"] != "/api/v2/metrics" {
		t.Errorf("metrics_path %v", job["metrics_path"])
	}
}

// A Service answers a scrape from one replica, and each replica counts its own
// requests: read through the Service, the counters would jump between pods.
func TestPrometheusScrapesTheRequestMetricsOfEveryAPIPod(t *testing.T) {
	cp := localControlPlane()
	jobs, _ := scrapeJobs(t, cp)
	job, ok := jobs[apiRequestsJob]
	if !ok {
		t.Fatalf("no %s job among %v", apiRequestsJob, jobs)
	}
	if job["metrics_path"] != "/_meta/metrics" {
		t.Errorf("metrics_path %v, want the API's own /_meta/metrics", job["metrics_path"])
	}
	if _, static := job["static_configs"]; static {
		t.Error("the job names the Service, which reaches one replica a scrape")
	}
	sd, _ := job["kubernetes_sd_configs"].([]any)
	if len(sd) != 1 {
		t.Fatalf("kubernetes_sd_configs %v, want one", job["kubernetes_sd_configs"])
	}
	discovery := sd[0].(map[string]any)
	if discovery["role"] != "pod" {
		t.Errorf("role %v, want pod", discovery["role"])
	}
	names, _ := discovery["namespaces"].(map[string]any)["names"].([]any)
	if len(names) != 1 || names[0] != cp.Namespace {
		t.Errorf("discovers pods in %v, want only %s: the Prometheus account reads no other namespace", names, cp.Namespace)
	}

	relabel := func(action string) []map[string]any {
		var out []map[string]any
		for _, r := range job["relabel_configs"].([]any) {
			rm := r.(map[string]any)
			if a, _ := rm["action"].(string); a == action || (action == "replace" && a == "") {
				out = append(out, rm)
			}
		}
		return out
	}
	keeps := map[string]string{}
	for _, r := range relabel("keep") {
		labels, _ := r["source_labels"].([]any)
		keeps[labels[0].(string)], _ = r["regex"].(string)
	}
	if keeps["__meta_kubernetes_pod_label_app"] != ComponentWebAPI {
		t.Errorf("keeps %v, want only the pods labelled app=%s", keeps, ComponentWebAPI)
	}
	if keeps["__meta_kubernetes_pod_container_port_number"] != "5000" {
		t.Errorf("keeps %v, want only the API's port", keeps)
	}
	targets := map[string]string{}
	for _, r := range relabel("replace") {
		target, _ := r["target_label"].(string)
		targets[target], _ = r["replacement"].(string)
	}
	if targets["namespace"] != cp.Namespace {
		t.Errorf("namespace label %q, want %s: the alerts and their inhibition go by it", targets["namespace"], cp.Namespace)
	}
	if _, ok := targets["pod"]; !ok {
		t.Errorf("no pod label among %v: the replicas' series would collide", targets)
	}
}

// The endpoint takes no token (a scraper of the SPDK proxy's twin has none to
// give), so the account's token is not sent where it is not asked for.
func TestTheRequestMetricsJobSendsNoToken(t *testing.T) {
	jobs, _ := scrapeJobs(t, localControlPlane())
	if auth, sent := jobs[apiRequestsJob]["authorization"]; sent {
		t.Errorf("the job sends %v", auth)
	}
}

func TestTheRequestMetricsJobFollowsTheAPIsTLS(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		tls              simplyblockv1alpha2.ControlPlaneTLS
		scheme           string
		wantCA, wantCert bool
	}{
		"plain":  {simplyblockv1alpha2.ControlPlaneTLS{EnableTLS: &off}, "", false, false},
		"mutual": {simplyblockv1alpha2.ControlPlaneTLS{}, "https", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			cp := aLocalControlPlane(tc.tls)
			jobs, mounted := scrapeJobs(t, cp)
			job := jobs[apiRequestsJob]
			if scheme, _ := job["scheme"].(string); scheme != tc.scheme {
				t.Errorf("scheme %q, want %q", scheme, tc.scheme)
			}
			tlsConfig, _ := job["tls_config"].(map[string]any)
			if _, has := tlsConfig["ca_file"]; has != tc.wantCA {
				t.Errorf("ca_file set: %v, want %v (%v)", has, tc.wantCA, tlsConfig)
			}
			if tc.wantCA && tlsConfig["server_name"] != ComponentWebAPI {
				t.Errorf("server_name %v: a pod is reached by its address, and the certificate names %s",
					tlsConfig["server_name"], ComponentWebAPI)
			}
			cert, has := tlsConfig["cert_file"].(string)
			if has != tc.wantCert {
				t.Errorf("cert_file set: %v, want %v", has, tc.wantCert)
			}
			if has && !slices.ContainsFunc(mounted, func(s string) bool { return strings.Contains(cert, "/"+s+"/") }) {
				t.Errorf("cert_file %s is of no mounted Secret (%v)", cert, mounted)
			}
			// What it has in TLS, it has as the storage metrics job has it.
			if got, want := job["tls_config"], jobs["simplyblock_metrics"]["tls_config"]; tc.wantCA && !sameTLSConfig(got, want) {
				t.Errorf("tls_config %v differs from the storage metrics job's %v", got, want)
			}
		})
	}
}

// sameTLSConfig is whether two scrape jobs carry the same tls_config.
func sameTLSConfig(a, b any) bool {
	am, _ := a.(map[string]any)
	bm, _ := b.(map[string]any)
	if len(am) != len(bm) {
		return false
	}
	for k, v := range am {
		if bm[k] != v {
			return false
		}
	}
	return true
}

func TestTheAPIsRequestsHaveAlerts(t *testing.T) {
	alerts := stateAlerts(t)
	for alert, metric := range map[string]string{
		"SimplyblockAPIRequestLatencyHigh": "http_request_duration_seconds",
		"SimplyblockAPIErrorRateHigh":      "http_requests_total",
	} {
		rule, ok := alerts[alert]
		if !ok {
			t.Errorf("no alert %s", alert)
			continue
		}
		expr, _ := rule["expr"].(string)
		if !strings.Contains(expr, metric) {
			t.Errorf("%s does not read %s: %q", alert, metric, expr)
		}
		// The counters run from each pod's start. A rate over a window is the
		// last few minutes; their plain quotient is the mean since the start,
		// which a slow hour hardly moves.
		if !strings.Contains(expr, "rate(") || !strings.Contains(expr, "[5m]") {
			t.Errorf("%s does not read a rate over a window: %q", alert, expr)
		}
		if strings.Count(expr, `job="`+apiRequestsJob+`"`) != strings.Count(expr, "http_request") {
			t.Errorf("%s reads http_request series of other jobs too (the operator's, a customer's): %q", alert, expr)
		}
		// Scrapes and health checks are not the API's work.
		if strings.Count(expr, `handler!~".*/_meta/.*"`) != strings.Count(expr, "http_request") {
			t.Errorf("%s counts the /_meta requests: %q", alert, expr)
		}
		if !strings.Contains(expr, "by (namespace)") {
			t.Errorf("%s is not one alert an install: %q", alert, expr)
		}
		if labels, _ := rule["labels"].(map[string]any); labels["severity"] != severityWarning {
			t.Errorf("%s has severity %v, want warning: an API that does not answer at all is SimplyblockControlPlaneNotReady",
				alert, labels["severity"])
		}
	}
}

func TestOnlyServerErrorsCountAsAPIErrors(t *testing.T) {
	expr, _ := stateAlerts(t)["SimplyblockAPIErrorRateHigh"]["expr"].(string)
	// A 4xx is the caller's: a 409 for a busy node, a 404 for a deleted volume.
	// The API labels an answer by its class, "5xx"; the matcher takes a plain
	// code too.
	if !strings.Contains(expr, `status=~"5.."`) || strings.Contains(expr, "4") {
		t.Errorf("the error rate is not the 5xx answers alone: %q", expr)
	}
}

// A control plane that does not answer is the cause; slow or failing requests
// on the way down are its symptoms.
func TestAControlPlaneThatIsDownMutesItsRequestAlerts(t *testing.T) {
	for _, target := range []string{"SimplyblockAPIRequestLatencyHigh", "SimplyblockAPIErrorRateHigh"} {
		muted := false
		for _, in := range inhibitions {
			if slices.Contains(in.sources, "SimplyblockControlPlaneNotReady") && slices.Contains(in.targets, target) &&
				slices.Equal(in.equal, []string{"namespace"}) {
				muted = true
			}
		}
		if !muted {
			t.Errorf("SimplyblockControlPlaneNotReady does not mute %s in its namespace", target)
		}
	}
}

func TestTheRunbookListsTheRequestAlerts(t *testing.T) {
	runbook := readRunbook(t, "state-alerts.md")
	for _, alert := range []string{"SimplyblockAPIRequestLatencyHigh", "SimplyblockAPIErrorRateHigh"} {
		if !strings.Contains(runbook, "`"+alert+"`") {
			t.Errorf("state-alerts.md does not list %s", alert)
		}
	}
}

func readRunbook(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "runbooks", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
