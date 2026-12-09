// Alerts on the problems that last, which the control plane exports as gauges
// (design-control-plane-event-bridge.md §4.1, §6): the Prometheus the install
// runs evaluates them, so a problem is alerted on for as long as it lasts.

package controlplane

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func alertRules(t *testing.T) map[string]map[string]any {
	t.Helper()
	rule := findUnstructured(t, managementAPIObjects(localControlPlane()), "PrometheusRule", problemRulesName)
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

func TestThePrometheusEvaluatesTheProblemRules(t *testing.T) {
	objects := managementAPIObjects(localControlPlane())
	prom := findUnstructured(t, objects, "Prometheus", prometheusName)
	selector, _, _ := unstructured.NestedStringMap(prom.Object, "spec", "ruleSelector", "matchLabels")
	rule := findUnstructured(t, objects, "PrometheusRule", problemRulesName)
	for k, v := range selector {
		if rule.GetLabels()[k] != v {
			t.Errorf("the Prometheus selects rules by %s=%s, which %s does not carry", k, v, problemRulesName)
		}
	}
	if len(selector) == 0 {
		t.Error("the Prometheus selects no rules")
	}
}

func TestEachLastingProblemHasAnAlert(t *testing.T) {
	alerts := alertRules(t)
	for alert, metric := range map[string]string{
		"SimplyblockClusterBelowFloor":       "simplyblock_cluster_floor_violation",
		"SimplyblockPortFenceLoop":           "simplyblock_snode_fence_loop_active",
		"SimplyblockClusterCapacityWarning":  "simplyblock_cluster_capacity_warning_threshold_ratio",
		"SimplyblockClusterCapacityCritical": "simplyblock_cluster_capacity_critical_threshold_ratio",
		"SimplyblockReplicationDegraded":     "simplyblock_replication_degraded",
	} {
		rule, ok := alerts[alert]
		if !ok {
			t.Errorf("no alert %s", alert)
			continue
		}
		if expr, _ := rule["expr"].(string); !strings.Contains(expr, metric) {
			t.Errorf("%s does not read %s: %q", alert, metric, expr)
		}
		labels, _ := rule["labels"].(map[string]any)
		if s := labels["severity"]; s != "critical" && s != "warning" {
			t.Errorf("%s has severity %v", alert, s)
		}
		annotations, _ := rule["annotations"].(map[string]any)
		if annotations["summary"] == nil || annotations["description"] == nil {
			t.Errorf("%s has no summary or description", alert)
		}
	}
}
