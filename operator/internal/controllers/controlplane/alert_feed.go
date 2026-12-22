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
// One alert fires for every series and keeps the series' severity. Some kinds
// are states the operator alerts on too, from its own gauges: those alerts
// mute the feed's for the same object (alertmanager.go), so a state is
// announced once, and the feed adds the kinds nothing else covers.
//
// To be matched, the two must name the object alike. The feed names a node
// and a device by the control plane's ids, the operator's alerts by their
// objects. The rule takes the object names from the operator's info gauges
// (simplyblock_storagenode_info, simplyblock_storagedevice_info) and keeps
// the control plane's device id as device_id. An alert whose object the
// operator has no info for fires as the feed gave it: it is never lost for a
// name.

package controlplane

import "fmt"

// feedAlertName is the alert of the control plane's alert feed.
const feedAlertName = "SimplyblockControlPlaneAlert"

// feedNotEvaluatedAlertName is the alert on a feed that is blind: the control
// plane could not evaluate a cluster's alerts, so it exports none for it.
const feedNotEvaluatedAlertName = "SimplyblockControlPlaneAlertsNotEvaluated"

// feedSeries is the feed's series matching selector, one for each alert, with
// the device's id moved to device_id: the device label is for the object's
// name, which a join adds.
func feedSeries(selector string) string {
	return fmt.Sprintf(`max by (alert, cluster, cluster_name, kind, severity, snode, device_id) (`+
		`label_replace(simplyblock_alert_firing{%s}, "device_id", "$1", "device", "(.*)"))`, selector)
}

// feedExpression is every firing alert of the feed, with the names of the
// objects it is on where the operator knows them.
//
// The info gauges are read one series for an id (topk): two for one id would
// fail the join, and with it every alert of the feed.
func feedExpression() string {
	devices := feedSeries(`device!=""`) +
		` * on (device_id) group_left (node, device) topk by (device_id) (1, simplyblock_storagedevice_info)`
	nodes := feedSeries(`snode!="",device=""`) +
		` * on (snode) group_left (node) topk by (snode) (1, simplyblock_storagenode_info)`
	return "(" + devices + ") or (" + nodes + ") or on (alert, cluster) " + feedSeries("")
}

// feedAlerts are the alert of the feed, which sets no severity (each series
// carries its alert's), and the alert on a feed that could not be evaluated.
//
// A cluster with a record the control plane cannot read exports no
// simplyblock_alert_firing series (simplyblock/sbcli#1933). To Prometheus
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
				"on a record it cannot read. It exports no alert for the cluster meanwhile, so "+feedAlertName+
				" is quiet for it whatever its state: a restart that hangs, an unrecoverable I/O error or a "+
				"journal error would not be announced. The alerts on node, device and cluster state still fire. "+
				"The management API's log names the record and the error."),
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
