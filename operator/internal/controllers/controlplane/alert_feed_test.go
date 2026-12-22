// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The alerts the control plane derives, in the install's Alertmanager.
//
// The management API exports each alert that fires as a series of
// simplyblock_alert_firing, with the rules about what is deliberate already
// applied. One alert fires for every series. Where the operator has an alert
// of its own on the same state of the same object, that one mutes the feed's,
// so a state is announced once. The feed names nodes and devices by the
// control plane's ids and the operator's alerts by their objects, so the rule
// takes the object names from the operator's info gauges.

package controlplane

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const feedAlert = "SimplyblockControlPlaneAlert"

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
// already alerts on, muted by that alert on the same object, or new.
var feedKinds = map[string]struct {
	mutedBy []string
	equal   []string
}{
	"node_offline":       {[]string{"SimplyblockStorageNodeOffline"}, []string{"node"}},
	"node_down":          {[]string{"SimplyblockStorageNodeFailed"}, []string{"node"}},
	"node_unavailable":   {[]string{"SimplyblockStorageNodeFailed"}, []string{"node"}},
	"device_unavailable": {[]string{"SimplyblockStorageDeviceFailed", "SimplyblockStorageDeviceDegraded"}, []string{"node", "device"}},
	"device_slow":        {[]string{"SimplyblockStorageDeviceSlow"}, []string{"node", "device"}},
	"device_unhealthy": {[]string{"SimplyblockStorageDeviceSMARTFailing", "SimplyblockStorageDeviceSMARTWarning"},
		[]string{"node", "device"}},
	"cluster_degraded":          {[]string{"SimplyblockStorageClusterDegraded"}, []string{"cluster"}},
	"cluster_suspended":         {[]string{"SimplyblockStorageClusterSuspended"}, []string{"cluster"}},
	"cluster_capacity_critical": {[]string{"SimplyblockClusterCapacityCritical"}, []string{"cluster"}},
	// States and faults nothing else alerts on.
	"node_restart_hung":                     {},
	"node_restart_refused":                  {},
	"node_jc_compression_error":             {},
	"node_unrecoverable_io_error":           {},
	"node_unrecoverable_jc_error":           {},
	"cluster_provisioned_capacity_critical": {},
	"device_shrunk":                         {},
}

func TestEachStateAlertedTwiceIsMutedInTheFeed(t *testing.T) {
	for kind, want := range feedKinds {
		var mutedBy, equal []string
		for _, in := range inhibitions {
			if slices.Contains(in.targets, feedAlert) && slices.Contains(in.targetKinds, kind) {
				mutedBy = append(mutedBy, in.sources...)
				equal = in.equal
			}
		}
		slices.Sort(mutedBy)
		wantBy := slices.Clone(want.mutedBy)
		slices.Sort(wantBy)
		if !slices.Equal(mutedBy, wantBy) {
			t.Errorf("%s is muted by %v, want %v", kind, mutedBy, wantBy)
		}
		if len(want.mutedBy) > 0 && !slices.Equal(equal, want.equal) {
			t.Errorf("%s is muted on equal %v, want %v: another object's alert would mute it", kind, equal, want.equal)
		}
	}
}

// A kind in a rule that the feed does not have mutes nothing and says a
// muting is there that is not.
func TestNoInhibitionNamesAKindTheFeedDoesNotHave(t *testing.T) {
	for _, in := range inhibitions {
		for _, kind := range in.targetKinds {
			if _, ok := feedKinds[kind]; !ok {
				t.Errorf("an inhibition names the kind %q, which the feed does not have", kind)
			}
		}
		if len(in.targetKinds) > 0 && !slices.Equal(in.targets, []string{feedAlert}) {
			t.Errorf("kinds %v are set on targets %v: only %s has kinds", in.targetKinds, in.targets, feedAlert)
		}
	}
}

func TestTheConfigurationMutesTheFeedByKind(t *testing.T) {
	cfg := defaultAlertmanagerConfig(t)
	found := false
	for _, rule := range cfg.InhibitRules {
		if !slices.Contains(rule.TargetMatchers, `alertname="`+feedAlert+`"`) {
			continue
		}
		found = true
		if !slices.ContainsFunc(rule.TargetMatchers, func(m string) bool { return strings.HasPrefix(m, "kind=") }) {
			t.Errorf("an inhibition mutes every %s, whatever its kind: %v", feedAlert, rule.TargetMatchers)
		}
	}
	if !found {
		t.Errorf("no inhibition targets %s", feedAlert)
	}
}

func TestTheRunbookListsTheFeedAlertAndItsKinds(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "runbooks", "state-alerts.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "`"+feedAlert+"`") {
		t.Errorf("state-alerts.md does not list %s", feedAlert)
	}
	for kind := range feedKinds {
		if !strings.Contains(string(raw), "`"+kind+"`") {
			t.Errorf("state-alerts.md does not list the kind %s", kind)
		}
	}
}

// promtoolFeedTest is a rule test for promtool: the feed's series and the
// operator's info gauges in, the alerts out.
const promtoolFeedTest = `
rule_files: [rules.yaml]
evaluation_interval: 1m
tests:
- interval: 1m
  input_series:
  # A node the operator knows: its alert carries the object's name.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="node_offline:n-1",kind="node_offline",severity="critical",snode="n-1",device=""}'
    values: '1x10'
  - series: 'simplyblock_storagenode_info{cluster="prod",node="vm02",snode="n-1"}'
    values: '1x10'
  # A device the operator knows: the names of its node and of itself, and the
  # control plane's id kept beside them.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="device_unavailable:d-1",kind="device_unavailable",severity="critical",snode="n-1",device="d-1"}'
    values: '1x10'
  - series: 'simplyblock_storagedevice_info{cluster="prod",node="vm02",device="vm02-d1",device_id="d-1"}'
    values: '1x10'
  # A node the operator has no object for: the alert fires all the same.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="node_unrecoverable_io_error:n-9",kind="node_unrecoverable_io_error",severity="critical",snode="n-9",device=""}'
    values: '1x10'
  # On the cluster.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="cluster_degraded:c-1",kind="cluster_degraded",severity="warning",snode="",device=""}'
    values: '1x10'
  # One that resolved: its series ended.
  - series: 'simplyblock_alert_firing{cluster="c-1",cluster_name="prod",alert="node_down:n-2",kind="node_down",severity="critical",snode="n-2",device=""}'
    values: '1 1 _x8'
  alert_rule_test:
  - eval_time: 9m
    alertname: SimplyblockControlPlaneAlert
    exp_alerts:
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "node_offline:n-1", kind: node_offline, severity: critical, snode: n-1, node: vm02}
      exp_annotations:
        summary: Control plane alert node_offline in cluster prod
        description: "The control plane reports the critical alert node_offline for cluster prod, storage node vm02. TAIL"
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "device_unavailable:d-1", kind: device_unavailable, severity: critical, snode: n-1, device_id: d-1, node: vm02, device: vm02-d1}
      exp_annotations:
        summary: Control plane alert device_unavailable in cluster prod
        description: "The control plane reports the critical alert device_unavailable for cluster prod, storage node vm02, device vm02-d1. TAIL"
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "node_unrecoverable_io_error:n-9", kind: node_unrecoverable_io_error, severity: critical, snode: n-9}
      exp_annotations:
        summary: Control plane alert node_unrecoverable_io_error in cluster prod
        description: "The control plane reports the critical alert node_unrecoverable_io_error for cluster prod, storage node n-9. TAIL"
    - exp_labels: {cluster: c-1, cluster_name: prod, alert: "cluster_degraded:c-1", kind: cluster_degraded, severity: warning}
      exp_annotations:
        summary: Control plane alert cluster_degraded in cluster prod
        description: "The control plane reports the warning alert cluster_degraded for cluster prod. TAIL"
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
