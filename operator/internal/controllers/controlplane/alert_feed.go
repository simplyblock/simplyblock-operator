// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The alerts the control plane derives, as an alert of the install.
//
// The management API works out what an operator has to act on (sbcli's
// alerts_controller): a node nobody stopped that is offline, a restart that
// hangs, an unrecoverable I/O error. It leaves out what is deliberate, a node
// an operator shut down or a device they removed, which a rule over a status
// gauge cannot tell. It exports each alert that fires as a series of
// simplyblock_alert_firing, labelled with its kind and severity and the ids
// of the node and device it is on.
//
// One alert fires for every series it reads and keeps the series' severity.
// Some kinds are states the operator alerts on too, from its own gauges. The
// rule does not read those: the operator's alert announces the state, once,
// after its own wait and with its own severity, as it did before there was a
// feed. Muting the feed's alert in the Alertmanager instead would not do
// that. The operator's alerts wait 5 to 30 minutes and an inhibition mutes
// only while its source fires, so the feed's alert would notify first.
//
// An unavailable device is covered in part: the operator alerts on a device
// that is unavailable or failed, and on nothing for one that was removed. The
// rule reads that kind and drops it for a device in a phase the operator's
// device alerts fire on.
//
// The feed names a node and a device by the control plane's ids, the
// operator's alerts and gauges by their objects. The rule takes the object
// names from the operator's info gauges (simplyblock_storagenode_info,
// simplyblock_storagedevice_info) and keeps the control plane's device id as
// device_id. An alert whose object the operator has no info for fires as the
// feed gave it: it is never lost for a name.

package controlplane

import (
	"fmt"
	"strings"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// feedAlertName is the alert of the control plane's alert feed.
const feedAlertName = "SimplyblockControlPlaneAlert"

// feedNotEvaluatedAlertName is the alert on a feed that is blind: the control
// plane could not evaluate a cluster's alerts, so it exports none for it.
const feedNotEvaluatedAlertName = "SimplyblockControlPlaneAlertsNotEvaluated"

// feedTruncatedAlertName is the alert on a feed that is short: the cluster
// logged more events in the hour its alerts are worked out from than the
// control plane reads, so an alert from an older one may be missing.
const feedTruncatedAlertName = "SimplyblockControlPlaneAlertEventsTruncated"

// feedKindsCoveredHere are the feed's kinds the rule does not read: each is a
// state an alert of the operator's announces (prometheus_state_rules.go,
// prometheus_rules.go). The runbook says which.
var feedKindsCoveredHere = []string{
	"node_offline", "node_down", "node_unavailable",
	"device_slow", "device_unhealthy",
	"cluster_degraded", "cluster_suspended", "cluster_capacity_critical",
}

// feedDeviceUnavailable is the feed's kind for a device that is unavailable,
// failed or removed.
const feedDeviceUnavailable = "device_unavailable"

// feedDevicePhasesCoveredHere are the phases SimplyblockStorageDeviceFailed
// and SimplyblockStorageDeviceDegraded fire on. A removed device is in none
// of them.
var feedDevicePhasesCoveredHere = devicePhases(simplyblockv1alpha2.StorageDevicePhaseFailed,
	simplyblockv1alpha2.StorageDevicePhaseDegraded, simplyblockv1alpha2.StorageDevicePhaseUnknown)

// feedSeries is the feed's series matching selector, one for each alert of a
// kind the rule reads, with the device's id moved to device_id: the device
// label is for the object's name, which a join adds.
func feedSeries(selector string) string {
	kinds := fmt.Sprintf(`kind!~%q`, strings.Join(feedKindsCoveredHere, "|"))
	if selector != "" {
		kinds += "," + selector
	}
	return fmt.Sprintf(`max by (alert, cluster, cluster_name, kind, severity, snode, device_id) (`+
		`label_replace(simplyblock_alert_firing{%s}, "device_id", "$1", "device", "(.*)"))`, kinds)
}

// feedExpression is every firing alert of the feed the rule reads, with the
// names of the objects it is on where the operator knows them.
//
// The info gauges are read one series for an id (topk): two for one id would
// fail the join, and with it every alert of the feed.
//
// An unavailable device is dropped last, by the names the join gave it, where
// its phase is one the operator's device alerts fire on. It goes by the
// phase and not by those alerts firing, so it is dropped from the start and
// not once their wait is over. The phase series are given the kind, so they
// drop no other alert on the device.
func feedExpression() string {
	devices := feedSeries(`device!=""`) +
		` * on (device_id) group_left (node, device) topk by (device_id) (1, simplyblock_storagedevice_info)`
	nodes := feedSeries(`snode!="",device=""`) +
		` * on (snode) group_left (node) topk by (snode) (1, simplyblock_storagenode_info)`
	named := "(" + devices + ") or (" + nodes + ") or on (alert, cluster) " + feedSeries("")
	covered := fmt.Sprintf(`label_replace(%s, "kind", %q, "", "")`,
		isOne("simplyblock_storagedevice_phase_state", "phase", feedDevicePhasesCoveredHere...), feedDeviceUnavailable)
	return "(" + named + ") unless on (kind, node, device) " + covered
}

// feedAlerts are the alert of the feed, which sets no severity (each series
// carries its alert's), and the alert on a feed that could not be evaluated.
//
// A cluster whose events the control plane cannot read from its store exports
// no simplyblock_alert_firing series (simplyblock/sbcli#1933). To Prometheus
// that is a cluster where nothing fires, and every alert of the feed
// resolves. simplyblock_alert_evaluation_failed is 1 for that cluster: the
// second alert is what tells a quiet feed from a blind one. It is a warning,
// since the operator's own state alerts still fire, and nothing mutes it.
func feedAlerts() []any {
	return []any{
		feedFiringAlert(),
		alertRule(feedNotEvaluatedAlertName,
			`simplyblock_alert_evaluation_failed == 1`,
			"5m", "warning",
			"The control plane cannot evaluate the alerts of cluster {{ $labels.cluster_name }}",
			"The control plane has failed to evaluate the alerts of cluster {{ $labels.cluster_name }} for 5 minutes, "+
				"because its store fails the read of the cluster's events. It exports no alert for the cluster "+
				"meanwhile, so "+feedAlertName+
				" is quiet for it whatever its state: a restart that hangs, an unrecoverable I/O error or a "+
				"journal error would not be announced. The alerts on node, device and cluster state still fire. "+
				"The management API's log names the error, and says when the evaluation is back."),
		// The control plane reads the newest events of the last hour up to
		// a ceiling (simplyblock/sbcli#1933), so that a storm is not decoded
		// whole on every scrape. simplyblock_alert_events_truncated is 1
		// while the hour holds more. The alerts are still exported, and a
		// fault event is read from a record its writer keeps apart, whatever
		// the hour holds: only a fault logged by a control plane from before
		// those records can be missing. It is a storm worth looking at.
		alertRule(feedTruncatedAlertName,
			`simplyblock_alert_events_truncated == 1`,
			"5m", "warning",
			"The alerts of cluster {{ $labels.cluster_name }} are worked out from part of its events",
			"Cluster {{ $labels.cluster_name }} has logged more events in the last hour than the control plane "+
				"reads to work out its alerts, for 5 minutes: it is in an event storm. A fault event (an "+
				"unrecoverable I/O error, a journal error, a provisioned capacity limit) is kept apart and still "+
				"read, so its "+feedAlertName+" fires. One logged by a control plane of an older version is not "+
				"kept, and its alert may be missing or resolve early. The alerts on state still fire. The "+
				"cluster's event log says what floods it; a node that keeps reconnecting is the usual cause."),
	}
}

func feedFiringAlert() map[string]any {
	return map[string]any{
		"alert": feedAlertName,
		"expr":  feedExpression(),
		"for":   "1m",
		"annotations": map[string]any{
			"summary": "Control plane alert {{ $labels.kind }} in cluster {{ $labels.cluster_name }}",
			"description": "The control plane reports the {{ $labels.severity }} alert {{ $labels.kind }} for cluster " +
				"{{ $labels.cluster_name }}" +
				"{{ if $labels.snode }}, storage node {{ or $labels.node $labels.snode }}{{ end }}" +
				"{{ if $labels.device_id }}, device {{ or $labels.device $labels.device_id }}{{ end }}. " +
				"It leaves out what an operator did on purpose, so this needs somebody. " +
				"The alert's message and details are in the control plane's alert list " +
				"(GET /api/v2/clusters/{{ $labels.cluster }}/alerts). The runbook says what each kind means.",
		},
	}
}
