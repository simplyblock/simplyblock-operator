// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The alerts on the operator's own reconcile lag (issue #142): the Prometheus
// the install runs carries one alert per lag signal controller-runtime exports,
// aggregated per controller, so a slow control plane is alerted on before the
// CR status goes stale.

package controlplane

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The PrometheusRule the install applies for the reconcile lag alerts, named
// here as the install names it.
const wantReconcileLagRules = "simplyblock-operator-reconcile"

func reconcileLagAlertsOf(t *testing.T, rule *unstructured.Unstructured) map[string]map[string]any {
	t.Helper()
	groups, _, _ := unstructured.NestedSlice(rule.Object, "spec", "groups")
	alerts := map[string]map[string]any{}
	for _, g := range groups {
		rules, _, _ := unstructured.NestedSlice(g.(map[string]any), "rules")
		for _, r := range rules {
			rm := r.(map[string]any)
			alerts[rm["alert"].(string)] = rm
		}
	}
	return alerts
}

func TestThePrometheusEvaluatesTheReconcileLagRules(t *testing.T) {
	objects := managementAPIObjects(localControlPlane())
	prom := findUnstructured(t, objects, "Prometheus", prometheusName)
	selector, _, _ := unstructured.NestedStringMap(prom.Object, "spec", "ruleSelector", "matchLabels")
	rule := findUnstructured(t, objects, "PrometheusRule", wantReconcileLagRules)
	if len(selector) == 0 {
		t.Fatal("the Prometheus selects no rules")
	}
	for k, v := range selector {
		if rule.GetLabels()[k] != v {
			t.Errorf("the Prometheus selects rules by %s=%s, which %s does not carry", k, v, wantReconcileLagRules)
		}
	}
	if rule.GetNamespace() != testNamespace {
		t.Errorf("%s is in namespace %q, not the install's %q", wantReconcileLagRules, rule.GetNamespace(), testNamespace)
	}
}

// Every lag signal of issue #142 has an alert that reads it per controller and
// says what to do about it.
func TestEachReconcileLagSignalHasAnAlert(t *testing.T) {
	rule := findUnstructured(t, managementAPIObjects(localControlPlane()), "PrometheusRule", wantReconcileLagRules)
	alerts := reconcileLagAlertsOf(t, rule)
	for alert, metric := range map[string]string{
		"SimplyblockOperatorWorkqueueBacklog":     "workqueue_depth",
		"SimplyblockOperatorWorkqueueLatencyHigh": "workqueue_queue_duration_seconds_bucket",
		"SimplyblockOperatorReconcileSlow":        "controller_runtime_reconcile_time_seconds_bucket",
		"SimplyblockOperatorReconcileErrors":      "controller_runtime_reconcile_errors_total",
		"SimplyblockOperatorReconcileStuck":       "workqueue_longest_running_processor_seconds",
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
		// Per controller, and per namespace because one Prometheus can scrape
		// two installs whose controllers share names.
		if !strings.Contains(expr, "by (namespace, controller") {
			t.Errorf("%s is not aggregated per namespace and controller: %q", alert, expr)
		}
		if f, _ := rule["for"].(string); f == "" || f == "0m" {
			t.Errorf("%s fires on a single evaluation (for %q)", alert, f)
		}
		labels, _ := rule["labels"].(map[string]any)
		if s := labels["severity"]; s != "critical" && s != "warning" {
			t.Errorf("%s has severity %v", alert, s)
		}
		annotations, _ := rule["annotations"].(map[string]any)
		summary, _ := annotations["summary"].(string)
		description, _ := annotations["description"].(string)
		if !strings.Contains(summary, "$labels.controller") {
			t.Errorf("%s's summary does not name the controller: %q", alert, summary)
		}
		if len(description) < 200 {
			t.Errorf("%s's description says too little to act on: %q", alert, description)
		}
	}
}

// The error alert is a ratio of errors to all reconciles, so a controller that
// reconciles often is not alerted on for a handful of conflicts.
func TestTheReconcileErrorAlertIsARatio(t *testing.T) {
	rule := findUnstructured(t, managementAPIObjects(localControlPlane()), "PrometheusRule", wantReconcileLagRules)
	expr, _ := reconcileLagAlertsOf(t, rule)["SimplyblockOperatorReconcileErrors"]["expr"].(string)
	if !strings.Contains(expr, "controller_runtime_reconcile_total") || !strings.Contains(expr, " / ") {
		t.Errorf("the error alert is not a ratio of errors to reconciles: %q", expr)
	}
}

// The install's Prometheus scrapes only its own monitors, so the rules read
// every series of a metric: a job the rules named would have to match whatever
// job name the operator's monitor ends up with.
func TestTheInstallReconcileLagRulesNameNoJob(t *testing.T) {
	rule := findUnstructured(t, managementAPIObjects(localControlPlane()), "PrometheusRule", wantReconcileLagRules)
	for name, alert := range reconcileLagAlertsOf(t, rule) {
		if expr, _ := alert["expr"].(string); strings.Contains(expr, "job=") {
			t.Errorf("%s names a scrape job: %q", name, expr)
		}
	}
}
