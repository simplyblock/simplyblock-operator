// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The alerts the control plane derives, in the install's Alertmanager.
//
// The management API exports each alert that fires as a series of
// simplyblock_alert_firing, with the rules about what is deliberate already
// applied. One alert fires for every series of a kind nothing else covers.
// Where the operator has an alert of its own on the same state, the feed's
// kind is left out of the rule, so a state is announced once, by the alert
// that announced it before. The feed names nodes and devices by the control
// plane's ids and the operator's alerts by their objects, so the rule takes
// the object names from the operator's info gauges.

package controlplane

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const feedAlert = "SimplyblockControlPlaneAlert"

const feedNotEvaluatedAlert = "SimplyblockControlPlaneAlertsNotEvaluated"

const feedTruncatedAlert = "SimplyblockControlPlaneAlertEventsTruncated"

func TestTheFeedIsOneAlertThatKeepsEachAlertsSeverity(t *testing.T) {
	rule, ok := stateAlerts(t)[feedAlert]
	if !ok {
		t.Fatalf("no alert %s", feedAlert)
	}
	expr, _ := rule["expr"].(string)
	if !strings.Contains(expr, "simplyblock_alert_firing") {
		t.Errorf("the alert does not read the feed: %q", expr)
	}
	// The series says whether its alert is critical or a warning. A label on
	// the rule would overwrite it with one severity for all.
	if labels, _ := rule["labels"].(map[string]any); labels["severity"] != nil {
		t.Errorf("the rule sets severity %v over the feed's own", labels["severity"])
	}
	if !slices.Contains(controlPlaneMetrics, "simplyblock_alert_firing") {
		t.Error("simplyblock_alert_firing is not listed as a metric of the management API")
	}
	annotations, _ := rule["annotations"].(map[string]any)
	for _, text := range []string{annotations["summary"].(string), annotations["description"].(string)} {
		if !strings.Contains(text, "$labels.kind") {
			t.Errorf("the annotation does not say which alert: %q", text)
		}
	}
}

// A cluster whose alerts the control plane could not evaluate exports none,
// which reads as "nothing fires" and resolves every alert of the feed
// (simplyblock/sbcli#1933). The gauge that says so has an alert of its own.
func TestAFeedThatCannotBeEvaluatedIsAnAlert(t *testing.T) {
	rule, ok := stateAlerts(t)[feedNotEvaluatedAlert]
	if !ok {
		t.Fatalf("no alert %s", feedNotEvaluatedAlert)
	}
	expr, _ := rule["expr"].(string)
	if !strings.Contains(expr, "simplyblock_alert_evaluation_failed") {
		t.Errorf("the alert does not read the gauge: %q", expr)
	}
	if !slices.Contains(controlPlaneMetrics, "simplyblock_alert_evaluation_failed") {
		t.Error("simplyblock_alert_evaluation_failed is not listed as a metric of the management API")
	}
	if labels, _ := rule["labels"].(map[string]any); labels["severity"] != severityWarning {
		t.Errorf("severity %v, want warning: the operator's own state alerts still fire", labels["severity"])
	}
	// One scrape that failed is not a feed that is blind.
	if f, _ := rule["for"].(string); f == "" || f == "0m" {
		t.Errorf("for %q: one failed evaluation would alert", f)
	}
	annotations, _ := rule["annotations"].(map[string]any)
	if d, _ := annotations["description"].(string); !strings.Contains(d, feedAlertName) {
		t.Errorf("the description does not say which alert goes quiet: %q", d)
	}
}

// Nothing mutes either: each is the one sign that the feed's silence is not
// health.
func TestNothingMutesTheAlertsOnTheFeedItself(t *testing.T) {
	for _, alert := range []string{feedNotEvaluatedAlert, feedTruncatedAlert} {
		for _, in := range inhibitions {
			if slices.Contains(in.targets, alert) {
				t.Errorf("%v mutes %s", in.sources, alert)
			}
		}
	}
}

// The control plane works its alerts out from the newest events of the last
// hour, up to a ceiling (simplyblock/sbcli#1933). A cluster that logs more
// than that is in an event storm, and an alert that comes from an older event
// of the hour (an unrecoverable I/O error, a journal error) may be missing.
// The feed is not blind then, as when it cannot be evaluated: it is short.
func TestAFeedWorkedOutFromACutEventWindowIsAnAlert(t *testing.T) {
	rule, ok := stateAlerts(t)[feedTruncatedAlert]
	if !ok {
		t.Fatalf("no alert %s", feedTruncatedAlert)
	}
	expr, _ := rule["expr"].(string)
	if !strings.Contains(expr, "simplyblock_alert_events_truncated") {
		t.Errorf("the alert does not read the gauge: %q", expr)
	}
	if !slices.Contains(controlPlaneMetrics, "simplyblock_alert_events_truncated") {
		t.Error("simplyblock_alert_events_truncated is not listed as a metric of the management API")
	}
	if labels, _ := rule["labels"].(map[string]any); labels["severity"] != severityWarning {
		t.Errorf("severity %v, want warning", labels["severity"])
	}
	// A burst that passes within a scrape or two is not a storm.
	if f, _ := rule["for"].(string); f == "" || f == "0m" {
		t.Errorf("for %q: one busy scrape would alert", f)
	}
	annotations, _ := rule["annotations"].(map[string]any)
	description, _ := annotations["description"].(string)
	// It says what may be missing and that the log itself is the thing to look at.
	for _, want := range []string{feedAlertName, "event"} {
		if !strings.Contains(description, want) {
			t.Errorf("the description does not mention %q: %q", want, description)
		}
	}
}

// The two say different things, and a cluster is in one state or the other:
// one that could not be evaluated reports no cut window.
func TestACutWindowAndAFailedEvaluationAreTwoAlerts(t *testing.T) {
	alerts := stateAlerts(t)
	a, _ := alerts[feedNotEvaluatedAlert]["expr"].(string)
	b, _ := alerts[feedTruncatedAlert]["expr"].(string)
	if a == "" || b == "" || a == b {
		t.Errorf("not two alerts on two gauges: %q and %q", a, b)
	}
	if strings.Contains(a, "truncated") || strings.Contains(b, "evaluation_failed") {
		t.Errorf("the alerts read each other's gauge: %q and %q", a, b)
	}
}

func TestTheFeedTakesObjectNamesFromTheOperatorsInfoGauges(t *testing.T) {
	expr, _ := stateAlerts(t)[feedAlert]["expr"].(string)
	for _, info := range []string{"simplyblock_storagenode_info", "simplyblock_storagedevice_info"} {
		if !strings.Contains(expr, info) {
			t.Errorf("the alert does not read %s: %q", info, expr)
		}
	}
}

// The kinds the feed has, as sbcli names them (alerts_controller), without
// api_slow, which it does not export. Each is either a state the operator
// already alerts on, named here with that alert, or new.
var feedKinds = map[string][]string{
	"node_offline":              {"SimplyblockStorageNodeOffline"},
	"node_down":                 {"SimplyblockStorageNodeFailed"},
	"node_unavailable":          {"SimplyblockStorageNodeFailed"},
	"device_slow":               {"SimplyblockStorageDeviceSlow"},
	"device_unhealthy":          {"SimplyblockStorageDeviceSMARTFailing", "SimplyblockStorageDeviceSMARTWarning"},
	"cluster_degraded":          {"SimplyblockStorageClusterDegraded"},
	"cluster_suspended":         {"SimplyblockStorageClusterSuspended"},
	"cluster_capacity_critical": {"SimplyblockClusterCapacityCritical"},
	// Covered in part: a device that is unavailable or failed has an alert, a
	// removed one has none. The rule keeps the kind and reads the phase.
	"device_unavailable": nil,
	// States and faults nothing else alerts on.
	"node_restart_hung":                     nil,
	"node_restart_refused":                  nil,
	"node_jc_compression_error":             nil,
	"node_unrecoverable_io_error":           nil,
	"node_unrecoverable_jc_error":           nil,
	"cluster_provisioned_capacity_critical": nil,
	"device_shrunk":                         nil,
}

// The operator's alert on a state waits longer than the feed's would (5 to 30
// minutes against 1), and an inhibition mutes only while its source fires: the
// feed's alert would notify first, with the control plane's severity. So the
// rule does not read those kinds at all.
func TestTheFeedLeavesOutTheStatesTheOperatorAlertsOn(t *testing.T) {
	alerts := stateAlerts(t)
	shipped := map[string]bool{}
	for _, o := range managementAPIObjects(localControlPlane()) {
		if u, ok := o.(*unstructured.Unstructured); ok && u.GetKind() == prometheusRuleGVK.Kind {
			for name := range rulesOf(t, u) {
				shipped[name] = true
			}
		}
	}
	var covered []string
	for kind, by := range feedKinds {
		if len(by) == 0 {
			continue
		}
		covered = append(covered, kind)
		for _, name := range by {
			if !shipped[name] {
				t.Errorf("%s is left out for %s, which no rule ships", kind, name)
			}
		}
	}
	slices.Sort(covered)
	left := slices.Clone(feedKindsCoveredHere)
	slices.Sort(left)
	if !slices.Equal(left, covered) {
		t.Errorf("the rule leaves out %v, want %v", left, covered)
	}
	expr, _ := alerts[feedAlert]["expr"].(string)
	selectors := strings.Count(expr, "simplyblock_alert_firing{")
	if selectors == 0 || strings.Count(expr, "simplyblock_alert_firing") != selectors {
		t.Fatalf("the feed is read without a selector: %q", expr)
	}
	if without := `kind!~"` + strings.Join(feedKindsCoveredHere, "|") + `"`; strings.Count(expr, without) != selectors {
		t.Errorf("not every read of the feed leaves the covered kinds out (%s): %q", without, expr)
	}
}

// Muting the feed in the Alertmanager is what announced a state twice: the
// feed's alert was sent before the alert that mutes it fired.
func TestNoInhibitionMutesTheFeed(t *testing.T) {
	for _, in := range inhibitions {
		if slices.Contains(in.targets, feedAlert) {
			t.Errorf("%v mutes %s in the Alertmanager", in.sources, feedAlert)
		}
	}
}

// A device that is unavailable or failed is in a phase the operator's device
// alerts fire on. One that was removed is not, and has no other alert.
func TestAnUnavailableDeviceIsLeftToTheOperatorsAlertWhereItHasOne(t *testing.T) {
	alerts := stateAlerts(t)
	expr, _ := alerts[feedAlert]["expr"].(string)
	if !strings.Contains(expr, "simplyblock_storagedevice_phase_state") {
		t.Fatalf("the alert does not read the device's phase: %q", expr)
	}
	for phase, alert := range map[string]string{
		"Failed": "SimplyblockStorageDeviceFailed", "Degraded": "SimplyblockStorageDeviceDegraded",
		"Unknown": "SimplyblockStorageDeviceDegraded",
	} {
		if !slices.Contains(feedDevicePhasesCoveredHere, phase) {
			t.Errorf("phase %s is not left to %s", phase, alert)
		}
		if own, _ := alerts[alert]["expr"].(string); !strings.Contains(own, phase) {
			t.Errorf("%s does not fire on phase %s, so nothing would announce it: %q", alert, phase, own)
		}
	}
	if slices.Contains(feedDevicePhasesCoveredHere, "Removed") {
		t.Error("a removed device is left out, and no other alert covers it")
	}
}

func TestTheRunbookListsTheFeedAlertAndItsKinds(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "runbooks", "state-alerts.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, alert := range []string{feedAlert, feedNotEvaluatedAlert, feedTruncatedAlert} {
		if !strings.Contains(string(raw), "`"+alert+"`") {
			t.Errorf("state-alerts.md does not list %s", alert)
		}
	}
	for kind := range feedKinds {
		if !strings.Contains(string(raw), "`"+kind+"`") {
			t.Errorf("state-alerts.md does not list the kind %s", kind)
		}
	}
}

// promtoolFeedTest is a rule test for promtool: the feed's series and the
// operator's gauges in, the alerts out.
const promtoolFeedTest = `
rule_files: [rules.yaml]
evaluation_interval: 1m
tests:
- interval: 1m
  input_series:
  # A node the operator knows: its alert carries the object's name.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="node_restart_hung:n-1",kind="node_restart_hung",severity="critical",snode="n-1",device=""}'
    values: '1x40'
  - series: 'simplyblock_storagenode_info{cluster="prod",node="vm02",snode="n-1"}'
    values: '1x40'
  # A device the operator knows: the names of its node and of itself, and the
  # control plane's id kept beside them.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="device_shrunk:d-1",kind="device_shrunk",severity="critical",snode="n-1",device="d-1"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_info{cluster="prod",node="vm02",device="vm02-d1",device_id="d-1"}'
    values: '1x40'
  # A node the operator has no object for: the alert fires all the same.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="node_unrecoverable_io_error:n-9",kind="node_unrecoverable_io_error",severity="critical",snode="n-9",device=""}'
    values: '1x40'
  # On the cluster.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="cluster_provisioned_capacity_critical:c-1",kind="cluster_provisioned_capacity_critical",severity="warning",snode="",device=""}'
    values: '1x40'
  # A cluster whose alerts could not be evaluated, and one whose could.
  - series: 'simplyblock_alert_evaluation_failed{cluster="c-2",cluster_name="edge"}'
    values: '1x40'
  - series: 'simplyblock_alert_evaluation_failed{cluster="c-1",cluster_name="prod"}'
    values: '0x40'
  # A cluster in an event storm: its window is cut for as long as it lasts.
  - series: 'simplyblock_alert_events_truncated{cluster="c-3",cluster_name="lab"}'
    values: '1x10'
  # One busy scrape is not a storm.
  - series: 'simplyblock_alert_events_truncated{cluster="c-1",cluster_name="prod"}'
    values: '0 1 0x8'
  # One that resolved: its series ended.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="node_restart_refused:n-2",kind="node_restart_refused",severity="critical",snode="n-2",device=""}'
    values: '1 1 stale'

  # The states the operator alerts on too, with the gauges its alerts read.
  # An offline node, in a degraded cluster.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="node_offline:n-3",kind="node_offline",severity="critical",snode="n-3",device=""}'
    values: '1x40'
  - series: 'simplyblock_storagenode_info{cluster="prod",node="vm03",snode="n-3"}'
    values: '1x40'
  - series: 'simplyblock_storagenode_phase_state{cluster="prod",node="vm03",phase="Offline"}'
    values: '1x40'
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="cluster_degraded:c-1",kind="cluster_degraded",severity="critical",snode="",device=""}'
    values: '1x40'
  - series: 'simplyblock_cluster_status{cluster="c-1",cluster_name="prod",status="degraded"}'
    values: '1x40'
  # A slow device.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="device_slow:d-2",kind="device_slow",severity="warning",snode="n-1",device="d-2"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_info{cluster="prod",node="vm02",device="vm02-d2",device_id="d-2"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_performance_state{cluster="prod",node="vm02",device="vm02-d2",verdict="Slow"}'
    values: '1x40'
  # An unavailable device, which is the Degraded phase.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="device_unavailable:d-3",kind="device_unavailable",severity="critical",snode="n-1",device="d-3"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_info{cluster="prod",node="vm02",device="vm02-d3",device_id="d-3"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_phase_state{cluster="prod",node="vm02",device="vm02-d3",phase="Degraded"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_phase_state{cluster="prod",node="vm02",device="vm02-d3",phase="Removed"}'
    values: '0x40'
  # A removed device, which no alert of the operator's covers.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="device_unavailable:d-4",kind="device_unavailable",severity="critical",snode="n-1",device="d-4"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_info{cluster="prod",node="vm02",device="vm02-d4",device_id="d-4"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_phase_state{cluster="prod",node="vm02",device="vm02-d4",phase="Removed"}'
    values: '1x40'
  - series: 'simplyblock_storagedevice_phase_state{cluster="prod",node="vm02",device="vm02-d4",phase="Degraded"}'
    values: '0x40'
  # An unavailable device the operator has no object for.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="device_unavailable:d-9",kind="device_unavailable",severity="critical",snode="n-1",device="d-9"}'
    values: '1x40'
  alert_rule_test:
  # At 3 minutes no alert of the operator's on these states fires yet, and at
  # 29 minutes its alert on a slow device still waits: the feed's alerts are
  # the same at both, without the states the operator announces.
  - &feed
    eval_time: 3m
    alertname: SimplyblockControlPlaneAlert
    exp_alerts:
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "node_restart_hung:n-1", kind: node_restart_hung, severity: critical, snode: n-1, node: vm02}
      exp_annotations:
        summary: Control plane alert node_restart_hung in cluster prod
        description: "The control plane reports the critical alert node_restart_hung for cluster prod, storage node vm02. TAIL"
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "device_shrunk:d-1", kind: device_shrunk, severity: critical, snode: n-1, device_id: d-1, node: vm02, device: vm02-d1}
      exp_annotations:
        summary: Control plane alert device_shrunk in cluster prod
        description: "The control plane reports the critical alert device_shrunk for cluster prod, storage node vm02, device vm02-d1. TAIL"
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "node_unrecoverable_io_error:n-9", kind: node_unrecoverable_io_error, severity: critical, snode: n-9}
      exp_annotations:
        summary: Control plane alert node_unrecoverable_io_error in cluster prod
        description: "The control plane reports the critical alert node_unrecoverable_io_error for cluster prod, storage node n-9. TAIL"
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "cluster_provisioned_capacity_critical:c-1", kind: cluster_provisioned_capacity_critical, severity: warning}
      exp_annotations:
        summary: Control plane alert cluster_provisioned_capacity_critical in cluster prod
        description: "The control plane reports the warning alert cluster_provisioned_capacity_critical for cluster prod. TAIL"
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "device_unavailable:d-4", kind: device_unavailable, severity: critical, snode: n-1, device_id: d-4, node: vm02, device: vm02-d4}
      exp_annotations:
        summary: Control plane alert device_unavailable in cluster prod
        description: "The control plane reports the critical alert device_unavailable for cluster prod, storage node vm02, device vm02-d4. TAIL"
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "device_unavailable:d-9", kind: device_unavailable, severity: critical, snode: n-1, device_id: d-9}
      exp_annotations:
        summary: Control plane alert device_unavailable in cluster prod
        description: "The control plane reports the critical alert device_unavailable for cluster prod, storage node n-1, device d-9. TAIL"
  - <<: *feed
    eval_time: 7m
  - <<: *feed
    eval_time: 29m
  - <<: *feed
    eval_time: 35m
  # Each of those states is announced once, by the operator's alert, when its
  # own wait is over.
  - eval_time: 3m
    alertname: SimplyblockStorageNodeOffline
    exp_alerts: []
  - eval_time: 7m
    alertname: SimplyblockStorageNodeOffline
    exp_alerts:
    - exp_labels: {cluster: prod, node: vm03, phase: Offline, severity: critical}
      exp_annotations:
        summary: Storage node vm03 of cluster prod is offline
        description: "NODEOFFLINE"
  - eval_time: 7m
    alertname: SimplyblockStorageClusterDegraded
    exp_alerts:
    - exp_labels: {cluster: c-1, cluster_name: prod, status: degraded, severity: warning}
      exp_annotations:
        summary: Cluster prod is degraded
        description: "CLUSTERDEGRADED"
  - eval_time: 29m
    alertname: SimplyblockStorageDeviceSlow
    exp_alerts: []
  - eval_time: 35m
    alertname: SimplyblockStorageDeviceSlow
    exp_alerts:
    - exp_labels: {cluster: prod, node: vm02, device: vm02-d2, verdict: Slow, severity: warning}
      exp_annotations:
        summary: Device vm02-d2 on storage node vm02 is slower than its peers
        description: "DEVICESLOW"
  - eval_time: 35m
    alertname: SimplyblockStorageDeviceDegraded
    exp_alerts:
    - exp_labels: {cluster: prod, node: vm02, device: vm02-d3, phase: Degraded, severity: warning}
      exp_annotations:
        summary: Device vm02-d3 on storage node vm02 is Degraded
        description: "DEVICEDEGRADED"
  - eval_time: 9m
    alertname: SimplyblockControlPlaneAlertsNotEvaluated
    exp_alerts:
    - exp_labels: {cluster: c-2, cluster_name: edge, severity: warning}
      exp_annotations:
        summary: The control plane cannot evaluate the alerts of cluster edge
        description: "NOTEVALUATED"
  - eval_time: 9m
    alertname: SimplyblockControlPlaneAlertEventsTruncated
    exp_alerts:
    - exp_labels: {cluster: c-3, cluster_name: lab, severity: warning}
      exp_annotations:
        summary: The alerts of cluster lab are worked out from part of its events
        description: "TRUNCATED"
  # A single failed evaluation is not one.
  - eval_time: 2m
    alertname: SimplyblockControlPlaneAlertsNotEvaluated
    exp_alerts: []
`

// The expression joins three metrics and falls back when a join finds
// nothing, which reads right and can still be wrong: promtool evaluates it.
// It runs where promtool is installed (PROMTOOL names another binary).
func TestPromtoolEvaluatesTheFeedRuleAsMeant(t *testing.T) {
	promtool := os.Getenv("PROMTOOL")
	if promtool == "" {
		promtool = "promtool"
	}
	if _, err := exec.LookPath(promtool); err != nil {
		t.Skipf("%s is not installed", promtool)
	}
	rules := findUnstructured(t, managementAPIObjects(localControlPlane()), "PrometheusRule", wantStateRules)
	spec, err := yaml.Marshal(rules.Object["spec"])
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// What every description ends with, whatever the alert is on.
	tail := "It leaves out what an operator did on purpose, so this needs somebody. The alert's message and " +
		"details are in the control plane's alert list (GET /api/v2/clusters/c-1/alerts). The runbook says what " +
		"each kind means."
	test := strings.ReplaceAll(promtoolFeedTest, "TAIL", tail)
	notEvaluated, _ := stateAlerts(t)[feedNotEvaluatedAlert]["annotations"].(map[string]any)["description"].(string)
	test = strings.ReplaceAll(test, "NOTEVALUATED", strings.ReplaceAll(notEvaluated, "{{ $labels.cluster_name }}", "edge"))
	truncated, _ := stateAlerts(t)[feedTruncatedAlert]["annotations"].(map[string]any)["description"].(string)
	test = strings.ReplaceAll(test, "TRUNCATED", strings.ReplaceAll(truncated, "{{ $labels.cluster_name }}", "lab"))
	for placeholder, own := range map[string]struct {
		alert  string
		labels map[string]string
	}{
		"NODEOFFLINE":     {"SimplyblockStorageNodeOffline", map[string]string{"node": "vm03", "cluster": "prod"}},
		"CLUSTERDEGRADED": {"SimplyblockStorageClusterDegraded", map[string]string{"cluster_name": "prod"}},
		"DEVICESLOW":      {"SimplyblockStorageDeviceSlow", map[string]string{"device": "vm02-d2", "node": "vm02"}},
		"DEVICEDEGRADED": {"SimplyblockStorageDeviceDegraded",
			map[string]string{"device": "vm02-d3", "node": "vm02", "cluster": "prod", "phase": "Degraded"}},
	} {
		description, _ := stateAlerts(t)[own.alert]["annotations"].(map[string]any)["description"].(string)
		for label, value := range own.labels {
			description = strings.ReplaceAll(description, "{{ $labels."+label+" }}", value)
		}
		test = strings.ReplaceAll(test, placeholder, description)
	}
	for name, content := range map[string]string{"rules.yaml": string(spec), "feed_test.yaml": test} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"check", "rules", "rules.yaml"}, {"test", "rules", "feed_test.yaml"}} {
		cmd := exec.Command(promtool, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("promtool %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}
