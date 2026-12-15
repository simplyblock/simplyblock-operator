// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Kustomize install's copy of the reconcile lag alerts: the PrometheusRule
// in config/prometheus that rides along with the ServiceMonitor, for the
// cluster's own Prometheus. This test writes it from the same rules the install
// applies, so the two never drift, and scopes it to the ServiceMonitor's job.

package controlplane

import (
	"bytes"
	"flag"
	"os"
	"regexp"
	"testing"

	"sigs.k8s.io/yaml"
)

// updateKustomizeRules rewrites the Kustomize copy from the rules, for
// recording a change to them rather than checking one.
var updateKustomizeRules = flag.Bool("update-kustomize-rules", false,
	"rewrite config/prometheus/operator_reconcile_rules.yaml from the reconcile lag rules")

const kustomizeReconcileLagRulesFile = "../../../config/prometheus/operator_reconcile_rules.yaml"

// kustomizeRulesHeader opens the file. It is written rather than edited, and a
// header the writer did not emit would be stripped by the next update.
//
// REUSE-IgnoreStart
const kustomizeRulesHeader = "# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH\n" +
	"# SPDX-License-Identifier: Apache-2.0\n\n" +
	"# The alerts on the operator's reconcile lag, for the Prometheus that scrapes\n" +
	"# the ServiceMonitor beside this file. The rules are the ones the install's own\n" +
	"# Prometheus evaluates, scoped to the ServiceMonitor's scrape job. A Prometheus\n" +
	"# whose ruleSelector requires a label (kube-prometheus-stack: release) needs\n" +
	"# that label added in an overlay. Written from\n" +
	"# internal/controllers/controlplane/prometheus_reconcile_rules.go by\n" +
	"# `go test ./internal/controllers/controlplane/ -run TestKustomizeReconcileLagRulesMatch -update-kustomize-rules`.\n"

// REUSE-IgnoreEnd

// kustomizeReconcileLagRules is the file as the rules make it. The overlay
// prefixes the name and replaces the namespace, as it does for the
// ServiceMonitor.
func kustomizeReconcileLagRules(t *testing.T) []byte {
	t.Helper()
	obj := map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "PrometheusRule",
		"metadata": map[string]any{
			"name":      "reconcile-lag-rules",
			"namespace": "system",
			"labels": map[string]any{
				"control-plane":                "controller-manager",
				"app.kubernetes.io/name":       "simplyblock-operator",
				"app.kubernetes.io/managed-by": "kustomize",
			},
		},
		"spec": map[string]any{"groups": reconcileLagRuleGroups(jobSelector(operatorMetricsJobKustomize))},
	}
	body, err := yaml.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(kustomizeRulesHeader), body...)
}

func TestKustomizeReconcileLagRulesMatch(t *testing.T) {
	want := kustomizeReconcileLagRules(t)
	if *updateKustomizeRules {
		if err := os.WriteFile(kustomizeReconcileLagRulesFile, want, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(kustomizeReconcileLagRulesFile)
	if err != nil {
		t.Fatalf("the Kustomize install has no reconcile lag rules: %v", err)
	}
	// A checkout with core.autocrlf writes the file with CRLF line endings.
	got = bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Errorf("%s is not what the reconcile lag rules make; rerun this test with -update-kustomize-rules",
			kustomizeReconcileLagRulesFile)
	}
}

// metricRef finds the controller-runtime metrics a rule reads, with the
// selector that follows each, if any.
var metricRef = regexp.MustCompile(`\b(workqueue_[a-z_]+|controller_runtime_[a-z_]+)(\{[^}]*\})?`)

// The cluster's Prometheus scrapes other controller-runtime processes too, so
// every metric the Kustomize rules read is scoped to the ServiceMonitor's job.
func TestKustomizeReconcileLagRulesReadOnlyTheOperator(t *testing.T) {
	want := `{job="` + operatorMetricsJobKustomize + `"}`
	refs := 0
	for _, alert := range reconcileLagAlerts(jobSelector(operatorMetricsJobKustomize)) {
		expr := alert.(map[string]any)["expr"].(string)
		for _, m := range metricRef.FindAllStringSubmatch(expr, -1) {
			refs++
			if m[2] != want {
				t.Errorf("%s reads %s without %s", alert.(map[string]any)["alert"], m[1], want)
			}
		}
	}
	if refs == 0 {
		t.Error("the Kustomize rules read no controller-runtime metric")
	}
}
