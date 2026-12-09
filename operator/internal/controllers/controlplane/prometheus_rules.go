// The alerts on the problems that last (design-control-plane-event-bridge.md
// §4.1, §6): rules the install's own Prometheus evaluates over the gauges the
// management API exports. A gauge is 1 for as long as its problem is open, so
// an alert fires for as long as the problem lasts, where an event would have
// expired within the hour.

package controlplane

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var prometheusRuleGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "PrometheusRule"}

// problemRulesName is the PrometheusRule holding the problem alerts.
const problemRulesName = "simplyblock-problems"

// alertRule is one alert. For is how long the expression must hold before it
// fires, so a value that flaps for one scrape does not page.
func alertRule(name, expr, forDuration, severity, summary, description string) map[string]any {
	return map[string]any{
		"alert":  name,
		"expr":   expr,
		"for":    forDuration,
		"labels": map[string]any{"severity": severity},
		"annotations": map[string]any{
			"summary":     summary,
			"description": description,
		},
	}
}

// problemRules are the alerts, labelled so the install's Prometheus selects
// them (prometheusResource's ruleSelector).
func problemRules(namespace string) *unstructured.Unstructured {
	rules := []any{
		alertRule("SimplyblockClusterBelowFloor",
			`max by (cluster, cluster_name) (simplyblock_cluster_floor_violation) == 1`,
			"1m", "critical",
			"Cluster {{ $labels.cluster_name }} is below a resource floor",
			"The online nodes or devices of cluster {{ $labels.cluster }} are below an erasure-coding resource floor, "+
				"so the cluster is degraded. The StorageCluster's BelowFloor condition names the floor."),
		alertRule("SimplyblockPortFenceLoop",
			`max by (cluster, snode, lvstore) (simplyblock_snode_fence_loop_active) == 1`,
			"0m", "critical",
			"A fence loop keeps {{ $labels.lvstore }} fenced on node {{ $labels.snode }}",
			"SPDK fenced the client port of lvstore {{ $labels.lvstore }} on storage node {{ $labels.snode }} again "+
				"after every release, so it is left fenced. An I/O on the lvstore keeps failing; "+
				"look for distrib I/O error events. The StorageNode's PortFenceLoop condition says until when."),
		alertRule("SimplyblockClusterCapacityWarning",
			`simplyblock_cluster_size_used_bytes / simplyblock_cluster_size_total_bytes`+
				` >= simplyblock_cluster_capacity_warning_threshold_ratio`+
				` and simplyblock_cluster_capacity_warning_threshold_ratio > 0`,
			"5m", "warning",
			"Cluster {{ $labels.cluster_name }} is over its capacity warning threshold",
			"The used capacity of cluster {{ $labels.cluster }} is at or over the warning threshold set on the cluster."),
		alertRule("SimplyblockClusterCapacityCritical",
			`simplyblock_cluster_size_used_bytes / simplyblock_cluster_size_total_bytes`+
				` >= simplyblock_cluster_capacity_critical_threshold_ratio`+
				` and simplyblock_cluster_capacity_critical_threshold_ratio > 0`,
			"5m", "critical",
			"Cluster {{ $labels.cluster_name }} is over its capacity critical threshold",
			"The used capacity of cluster {{ $labels.cluster }} is at or over the critical threshold set on the cluster."),
		alertRule("SimplyblockReplicationDegraded",
			`max by (cluster, lvol, lvol_name, pvc_name, policy_name, peer_cluster) (simplyblock_replication_degraded) == 1`,
			"10m", "warning",
			"Replication of {{ $labels.pvc_name }} is degraded",
			"Replication of volume {{ $labels.lvol }} ({{ $labels.pvc_name }}) to cluster {{ $labels.peer_cluster }} "+
				"has been degraded or failing for 10 minutes."),
	}
	return monitoringObject(prometheusRuleGVK, namespace, problemRulesName, map[string]any{
		"groups": []any{map[string]any{"name": "simplyblock-problems", "rules": rules}},
	})
}
