// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The alerts on state that can be resolved: a node, device, cluster or pool
// that is failed, offline or degraded, a control plane or CSI driver that does
// not serve, a fenced worker, a stalled replication. Each alert reads a gauge
// that holds the state for as long as it lasts, so it fires for as long as the
// problem is open and resolves with it.

package controlplane

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The PrometheusRule the install applies for the state alerts, named here as
// the install names it.
const wantStateRules = "simplyblock-state"

func rulesOf(t *testing.T, rule *unstructured.Unstructured) map[string]map[string]any {
	t.Helper()
	groups, _, _ := unstructured.NestedSlice(rule.Object, "spec", "groups")
	alerts := map[string]map[string]any{}
	for _, g := range groups {
		rules, _, _ := unstructured.NestedSlice(g.(map[string]any), "rules")
		for _, r := range rules {
			rm := r.(map[string]any)
			name := rm["alert"].(string)
			if _, dup := alerts[name]; dup {
				t.Errorf("alert %s is defined twice", name)
			}
			alerts[name] = rm
		}
	}
	return alerts
}

func stateAlerts(t *testing.T) map[string]map[string]any {
	t.Helper()
	return rulesOf(t, findUnstructured(t, managementAPIObjects(localControlPlane()), "PrometheusRule", wantStateRules))
}

func TestThePrometheusEvaluatesTheStateRules(t *testing.T) {
	objects := managementAPIObjects(localControlPlane())
	prom := findUnstructured(t, objects, "Prometheus", prometheusName)
	selector, _, _ := unstructured.NestedStringMap(prom.Object, "spec", "ruleSelector", "matchLabels")
	rule := findUnstructured(t, objects, "PrometheusRule", wantStateRules)
	if len(selector) == 0 {
		t.Fatal("the Prometheus selects no rules")
	}
	for k, v := range selector {
		if rule.GetLabels()[k] != v {
			t.Errorf("the Prometheus selects rules by %s=%s, which %s does not carry", k, v, wantStateRules)
		}
	}
}

// TestEachResolvableStateHasAnAlert pins the alert for each state, what it
// reads, and how bad it is.
func TestEachResolvableStateHasAnAlert(t *testing.T) {
	alerts := stateAlerts(t)
	for alert, want := range map[string]struct{ metric, severity string }{
		// Storage nodes.
		"SimplyblockStorageNodeFailed":            {"simplyblock_storagenode_phase_state", "critical"},
		"SimplyblockStorageNodeOffline":           {"simplyblock_storagenode_phase_state", "critical"},
		"SimplyblockStorageNodeDegraded":          {"simplyblock_storagenode_phase_state", "warning"},
		"SimplyblockStorageNodeNotProvisioned":    {"simplyblock_storagenode_phase_state", "warning"},
		"SimplyblockStorageNodeImagesOutOfDate":   {"simplyblock_storagenode_images_out_of_date_state", "warning"},
		"SimplyblockStorageNodeNetworkDetached":   {"simplyblock_storagenode_network_attached_state", "warning"},
		"SimplyblockStorageNodeHostUnreachable":   {"simplyblock_storagenode_network_host_reachable_state", "warning"},
		"SimplyblockStorageNodeHealthCheckFailed": {"simplyblock_snode_health_check", "warning"},
		// Storage devices.
		"SimplyblockStorageDeviceFailed":            {"simplyblock_storagedevice_phase_state", "critical"},
		"SimplyblockStorageDeviceDegraded":          {"simplyblock_storagedevice_phase_state", "warning"},
		"SimplyblockStorageDeviceSMARTFailing":      {"simplyblock_storagedevice_smart_state", "critical"},
		"SimplyblockStorageDeviceSMARTWarning":      {"simplyblock_storagedevice_smart_state", "warning"},
		"SimplyblockStorageDeviceSlow":              {"simplyblock_storagedevice_performance_state", "warning"},
		"SimplyblockStorageDeviceHealthCheckFailed": {"simplyblock_device_health_check", "warning"},
		"SimplyblockStorageDeviceReadLatencyHigh":   {"simplyblock_device_read_latency_ticks_total", "warning"},
		"SimplyblockStorageDeviceWriteLatencyHigh":  {"simplyblock_device_write_latency_ticks_total", "warning"},
		// Storage clusters.
		"SimplyblockStorageClusterUnavailable":    {"simplyblock_storagecluster_phase_state", "critical"},
		"SimplyblockStorageClusterSuspended":      {"simplyblock_cluster_status", "critical"},
		"SimplyblockStorageClusterReadOnly":       {"simplyblock_cluster_status", "critical"},
		"SimplyblockStorageClusterDegraded":       {"simplyblock_cluster_status", "warning"},
		"SimplyblockStorageClusterNotProvisioned": {"simplyblock_storagecluster_phase_state", "warning"},
		// Storage pools.
		"SimplyblockStoragePoolInactive":   {"simplyblock_pool_status", "warning"},
		"SimplyblockStoragePoolNearlyFull": {"simplyblock_storagepool_used_bytes", "warning"},
		"SimplyblockStoragePoolNotReady":   {"simplyblock_storagepool_phase_state", "warning"},
		// Control plane, CSI driver and object store.
		"SimplyblockControlPlaneNotReady":   {"simplyblock_controlplane_ready_state", "critical"},
		"SimplyblockCSIControllerDown":      {"simplyblock_simplyblockdriver_controller_ready_state", "critical"},
		"SimplyblockCSINodePluginsNotReady": {"simplyblock_simplyblockdriver_nodes_ready_count", "warning"},
		"SimplyblockObjectStoreDegraded":    {"simplyblock_objectstore_phase_state", "warning"},
		// Replication and backup.
		"SimplyblockReplicationRPOViolated": {"simplyblock_replication_rpo_violation", "warning"},
		"SimplyblockBackupsFailing":         {"simplyblock_storagebackup_completions_total", "warning"},
		// Two-node arbitration and fencing.
		"SimplyblockWorkerFenced":                {"simplyblock_storagecluster_node_fenced_state", "warning"},
		"SimplyblockArbitrationPartitioned":      {"simplyblock_storagecluster_arbitration_state", "critical"},
		"SimplyblockArbitrationUnsettled":        {"simplyblock_storagecluster_arbitration_state", "warning"},
		"SimplyblockArbitrationRecordUnreadable": {"simplyblock_storagecluster_arbitration_blocked_state", "critical"},
		"SimplyblockArbitrationCannotRun":        {"simplyblock_storagecluster_arbitration_blocked_state", "warning"},
		"SimplyblockFenceRemediationBlocked":     {"simplyblock_storagefenceremediation_phase_state", "critical"},
		"SimplyblockFenceRemediationPending":     {"simplyblock_storagefenceremediation_phase_state", "warning"},
		"SimplyblockWorkerOutOfService":          {"simplyblock_storagefenceremediation_phase_state", "warning"},
		// pNFS metadata server.
		"SimplyblockPNFSDataThroughMDS": {"simplyblock_pnfs_mds_client_bytes_total", "warning"},
		// Gauges that existed with no alert (the event audit's gap 1).
		"SimplyblockControlPlaneComponentNotReady": {"simplyblock_controlplane_component_ready_count", "warning"},
		"SimplyblockStoragePoolFullyProvisioned":   {"simplyblock_storagepool_provisioned_bytes", "warning"},
		"SimplyblockStorageDeviceNearlyFull":       {"simplyblock_device_size_used_bytes", "warning"},
		"SimplyblockSuperclusterMemberNotServing":  {"simplyblock_supercluster_member_count", "warning"},
		"SimplyblockStorageNodeDrainBlocked":       {"simplyblock_storagenode_drain_blocked_volumes_count", "warning"},
	} {
		rule, ok := alerts[alert]
		if !ok {
			t.Errorf("no alert %s", alert)
			continue
		}
		if expr, _ := rule["expr"].(string); !strings.Contains(expr, want.metric) {
			t.Errorf("%s does not read %s: %q", alert, want.metric, expr)
		}
		labels, _ := rule["labels"].(map[string]any)
		if s := labels["severity"]; s != want.severity {
			t.Errorf("%s has severity %v, want %s", alert, s, want.severity)
		}
	}
}

func TestEveryStateAlertSaysWhatToDo(t *testing.T) {
	for name, rule := range stateAlerts(t) {
		annotations, _ := rule["annotations"].(map[string]any)
		summary, _ := annotations["summary"].(string)
		description, _ := annotations["description"].(string)
		if summary == "" || description == "" {
			t.Errorf("%s has no summary or description", name)
		}
		if f, _ := rule["for"].(string); f == "" {
			t.Errorf("%s has no for: one bad scrape would page", name)
		}
	}
}

// An alert name is how Alertmanager routes and silences, so no two rules of
// the install may share one.
func TestNoTwoInstallAlertsShareAName(t *testing.T) {
	seen := map[string]string{}
	for _, o := range managementAPIObjects(localControlPlane()) {
		u, ok := o.(*unstructured.Unstructured)
		if !ok || u.GetKind() != prometheusRuleGVK.Kind {
			continue
		}
		for name := range rulesOf(t, u) {
			if other, dup := seen[name]; dup {
				t.Errorf("alert %s is in both %s and %s", name, other, u.GetName())
			}
			seen[name] = u.GetName()
		}
	}
}

var metricName = regexp.MustCompile(`\bsimplyblock_[a-z0-9_]+`)

// labelValue is a quoted label value in an expression.
var labelValue = regexp.MustCompile(`"[^"]*"`)

// operatorMetricNames are the metric names the operator's own source declares.
func operatorMetricNames(t *testing.T) map[string]bool {
	t.Helper()
	return declaredMetricNames(t, filepath.Join("..", ".."))
}

// mdsMetricNames are the metric names the pNFS metadata server's guest declares.
func mdsMetricNames(t *testing.T) map[string]bool {
	t.Helper()
	return declaredMetricNames(t, filepath.Join("..", "..", "..", "..", "csi-driver", "internal", "mds"))
}

func declaredMetricNames(t *testing.T, root string) map[string]bool {
	t.Helper()
	declared := regexp.MustCompile(`Name:\s*"(simplyblock_[a-z0-9_]+)"`)
	names := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range declared.FindAllStringSubmatch(string(src), -1) {
			names[m[1]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// TestEveryStateAlertReadsAMetricThatExists: a rule over a misspelt metric
// matches nothing and stays silent forever. Every metric a rule reads is either
// declared in the operator's or the metadata server's source, or listed as the
// management API's.
func TestEveryStateAlertReadsAMetricThatExists(t *testing.T) {
	operator, mds := operatorMetricNames(t), mdsMetricNames(t)
	for name, rule := range stateAlerts(t) {
		expr, _ := rule["expr"].(string)
		// A label's value is not a metric: job="simplyblock_api".
		for _, m := range metricName.FindAllString(labelValue.ReplaceAllString(expr, `""`), -1) {
			if operator[m] || mds[m] || slices.Contains(controlPlaneMetrics, m) {
				continue
			}
			t.Errorf("%s reads %s, which neither the operator nor the metadata server declares, nor controlPlaneMetrics lists", name, m)
		}
	}
	for _, m := range controlPlaneMetrics {
		if operator[m] {
			t.Errorf("%s is the operator's own metric, not the management API's", m)
		}
	}
}

func TestEveryStateAlertExpressionIsBalanced(t *testing.T) {
	for name, rule := range stateAlerts(t) {
		expr, _ := rule["expr"].(string)
		if strings.Count(expr, `"`)%2 != 0 {
			t.Errorf("%s has an unclosed quote: %q", name, expr)
		}
		depth := map[rune]int{}
		for _, c := range expr {
			switch c {
			case '(', '{', '[':
				depth[c]++
			case ')':
				depth['(']--
			case '}':
				depth['{']--
			case ']':
				depth['[']--
			}
		}
		for c, d := range depth {
			if d != 0 {
				t.Errorf("%s has unbalanced %c: %q", name, c, expr)
			}
		}
	}
}

// The state alerts go in with the rest of the Prometheus objects.
func TestTheStateRulesAreAPrometheusObject(t *testing.T) {
	var names []string
	for _, o := range prometheusObjects(localControlPlane()) {
		if o.GetObjectKind().GroupVersionKind().Kind == "PrometheusRule" {
			names = append(names, o.GetName())
		}
	}
	if !slices.Contains(names, wantStateRules) {
		t.Errorf("the Prometheus objects have rules %v, not %s", names, wantStateRules)
	}
}

// A pinned volume fails the removal at once and clears the gauge; only an
// unmanaged one holds the drain, waiting on somebody to remove it.
func TestOnlyAnUnmanagedVolumeHoldsADrainLongEnoughToAlert(t *testing.T) {
	expr, _ := stateAlerts(t)["SimplyblockStorageNodeDrainBlocked"]["expr"].(string)
	if !strings.Contains(expr, `reason="unmanaged"`) {
		t.Errorf("the drain alert reads more than unmanaged volumes: %q", expr)
	}
}

// The device threshold is the cluster's capacity warning, as the
// DeviceNearlyFull event's is, and the operator's default where the cluster
// sets none.
func TestADeviceIsNearlyFullAtTheClustersWarningThreshold(t *testing.T) {
	expr, _ := stateAlerts(t)["SimplyblockStorageDeviceNearlyFull"]["expr"].(string)
	for _, want := range []string{"simplyblock_cluster_capacity_warning_threshold_ratio > 0", " or ",
		fmt.Sprintf("%g", deviceNearlyFullDefaultRatio)} {
		if !strings.Contains(expr, want) {
			t.Errorf("the device alert does not contain %q: %q", want, expr)
		}
	}
}

// The pool alert reads what the CapacityExhausted event reads: provisioned
// bytes against the limit, so a thin pool that has promised its whole limit
// alerts though it holds little.
func TestAPoolIsFullOnceItHasPromisedItsLimit(t *testing.T) {
	expr, _ := stateAlerts(t)["SimplyblockStoragePoolFullyProvisioned"]["expr"].(string)
	if !strings.Contains(expr, "simplyblock_storagepool_provisioned_bytes >= simplyblock_storagepool_capacity_bytes") ||
		!strings.Contains(expr, "simplyblock_storagepool_capacity_bytes > 0") {
		t.Errorf("the pool alert is not provisioned against a set limit: %q", expr)
	}
}
