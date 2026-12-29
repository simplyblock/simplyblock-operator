// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The alert on a volume the control plane reports offline.
//
// It is the last of the Grafana-native rules the chart shipped
// (Lvol_status_online_to_offline) to get a rule here, where Prometheus
// evaluates it and the Alertmanager delivers it (#467).

package controlplane

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const volumeOfflineAlert = "SimplyblockVolumeOffline"

func TestAVolumeTheControlPlaneReportsOfflineIsAnAlert(t *testing.T) {
	rule, ok := stateAlerts(t)[volumeOfflineAlert]
	if !ok {
		t.Fatalf("no alert %s", volumeOfflineAlert)
	}
	expr, _ := rule["expr"].(string)
	if !strings.Contains(expr, `simplyblock_lvol_status{status="offline"}`) {
		t.Errorf("the alert does not read the volume's offline status: %q", expr)
	}
	if !slices.Contains(controlPlaneMetrics, "simplyblock_lvol_status") {
		t.Error("simplyblock_lvol_status is not listed as a metric of the management API")
	}
	// The control plane sets a volume offline when it gives up on an operation
	// on it, which today is a delete: a volume to clean up, not a workload down.
	if labels, _ := rule["labels"].(map[string]any); labels["severity"] != severityWarning {
		t.Errorf("severity %v, want warning", labels["severity"])
	}
	// A status that flips for one scrape is not a volume that is down.
	if f, _ := rule["for"].(string); f == "" || f == "0m" {
		t.Errorf("for %q: one scrape would alert", f)
	}
	annotations, _ := rule["annotations"].(map[string]any)
	for _, key := range []string{"summary", "description"} {
		text, _ := annotations[key].(string)
		if !strings.Contains(text, "$labels.lvol_name") {
			t.Errorf("the %s does not name the volume: %q", key, text)
		}
	}
	// The event log only has the change to offline. What the storage node
	// answered is in the volume monitor's log (review on #1294).
	if d, _ := annotations["description"].(string); !strings.Contains(d, "lvol-monitor") ||
		!strings.Contains(d, ComponentMonitoring) {
		t.Errorf("the description does not say where the error is logged: %q", d)
	}
	if !slices.ContainsFunc(monitoringServices(), func(s service) bool { return s.name == "lvol-monitor" }) {
		t.Error("the control plane runs no lvol-monitor container, which the alert sends the reader to")
	}
	// The claim is what the volume's owner knows it by.
	if d, _ := annotations["description"].(string); !strings.Contains(d, "$labels.pvc_name") {
		t.Errorf("the description does not name the claim: %q", d)
	}
}

func TestTheRunbookListsTheVolumeAlert(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "runbooks", "state-alerts.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "`"+volumeOfflineAlert+"`") {
		t.Errorf("state-alerts.md does not list %s", volumeOfflineAlert)
	}
}
