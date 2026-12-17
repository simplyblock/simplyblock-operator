// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The alerts on the operator's own reconcile lag (issue #142): rules over the
// workqueue and reconcile metrics controller-runtime exports for every
// controller, so a slow control plane shows as an alert before it shows as
// stale CR status.
//
// They live beside the problem alerts because the same Prometheus evaluates
// them. That Prometheus only has the series once a monitor selects the
// operator's metrics endpoint (issue #463). Until then the rules match nothing
// and stay silent. The Kustomize install, whose ServiceMonitor hands the
// endpoint to the cluster's own Prometheus, ships the same rules scoped to that
// scrape job (config/prometheus/operator_reconcile_rules.yaml, written from
// reconcileLagRuleGroups by TestKustomizeReconcileLagRulesMatch).

package controlplane

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// reconcileLagRulesName is the PrometheusRule holding the reconcile lag alerts,
// and reconcileLagGroupName its one group.
const (
	reconcileLagRulesName = "simplyblock-operator-reconcile"
	reconcileLagGroupName = "simplyblock-operator-reconcile"
)

// The thresholds. A reconcile is meant never to block (reconciler-patterns), so
// each one is far past what a healthy operator shows, and each holds for
// reconcileLagFor before it fires so a burst, such as the full resync after an
// operator restart, does not page.
const (
	reconcileLagFor = "15m"

	// workqueueDepthThreshold is the queued objects of one controller. The
	// queue holds each object once, so a deep queue that does not drain means
	// the workers cannot keep up with the objects of that kind.
	workqueueDepthThreshold = 50
	// queueLatencyThresholdSeconds is the 99th percentile of the time an
	// object waits for a worker. A delayed requeue does not count: the queue
	// takes the object in only when its delay has passed.
	queueLatencyThresholdSeconds = 60
	// reconcileDurationThresholdSeconds is the 99th percentile of one
	// reconcile: a full control-plane request timeout (atlas-lib/controlplane,
	// 30s by default), so the reconciles are waiting on requests that time out.
	reconcileDurationThresholdSeconds = 30
	// reconcileErrorRatioThreshold is the share of reconciles that end in an
	// error.
	reconcileErrorRatioThreshold = 0.1
	// stuckReconcileThresholdSeconds is how long the oldest running reconcile
	// of a controller has been running: twenty request timeouts. The two
	// latency alerts cannot see it, because a histogram records a reconcile
	// only when it ends and a queue wait only when a worker takes the object.
	stuckReconcileThresholdSeconds = 600
)

// operatorMetricsJobKustomize is the scrape job of the Kustomize install's
// ServiceMonitor: the job label is the name of the Service it selects
// (config/default/metrics_service.yaml, with the overlay's name prefix). The
// Helm chart's metrics Service has the same name, so a monitor for it scrapes
// the same job.
const operatorMetricsJobKustomize = "simplyblock-operator-controller-manager-metrics-service"

// metricsSelector restricts every series a rule reads, so the rules see only
// the operator's metrics where one Prometheus scrapes other controller-runtime
// processes too. Empty selects every series of the metric.
type metricsSelector string

// jobSelector selects the series of one scrape job.
func jobSelector(job string) metricsSelector {
	return metricsSelector(fmt.Sprintf(`job=%q`, job))
}

// of is the metric name with the selector applied.
func (s metricsSelector) of(metric string) string {
	if s == "" {
		return metric
	}
	return metric + "{" + string(s) + "}"
}

// reconcileLagAlerts are the alerts, every one per namespace and controller: an
// install is namespaced, so one Prometheus can scrape two operators whose
// controllers share names.
func reconcileLagAlerts(sel metricsSelector) []any {
	const by = "namespace, controller"
	p99 := func(histogram string) string {
		return fmt.Sprintf(`histogram_quantile(0.99, sum by (%s, le) (rate(%s[5m])))`, by, sel.of(histogram+"_bucket"))
	}
	return []any{
		alertRule("SimplyblockOperatorWorkqueueBacklog",
			fmt.Sprintf(`sum by (%s) (%s) > %d`, by, sel.of("workqueue_depth"), workqueueDepthThreshold),
			reconcileLagFor, "warning",
			"The {{ $labels.controller }} queue of the simplyblock operator is not draining",
			"The workqueue of the {{ $labels.controller }} controller in namespace {{ $labels.namespace }} "+
				"has held more than 50 objects for 15 minutes ({{ $value }} now). "+
				"The queue holds each object once, so the workers cannot keep up with the objects of this kind, "+
				"and a change to any of them is acted on late. "+
				"Check SimplyblockOperatorReconcileSlow and SimplyblockOperatorReconcileErrors for the same controller: "+
				"slow reconciles usually mean slow control-plane requests (the management API's latency and logs); "+
				"failing ones are retried with backoff and keep the queue full. "+
				"The Reconcile lag dashboard shows the busy workers of the controller."),
		alertRule("SimplyblockOperatorWorkqueueLatencyHigh",
			fmt.Sprintf(`%s > %d`, p99("workqueue_queue_duration_seconds"), queueLatencyThresholdSeconds),
			reconcileLagFor, "warning",
			"Objects wait {{ $value | humanizeDuration }} for the {{ $labels.controller }} controller",
			"The 99th percentile of the time an object waits in the {{ $labels.controller }} workqueue "+
				"in namespace {{ $labels.namespace }} before a worker takes it has been over 1 minute for 15 minutes. "+
				"A delayed requeue does not count toward it, so every change to an object of this kind, "+
				"including a failure the operator should react to, reaches the reconciler at least this late "+
				"and the CR status is that stale. "+
				"The workers are all busy: look at the reconcile duration of the same controller and at the "+
				"management API's response times. A controller with one worker is held up by any one slow object."),
		alertRule("SimplyblockOperatorReconcileSlow",
			fmt.Sprintf(`%s > %d`, p99("controller_runtime_reconcile_time_seconds"), reconcileDurationThresholdSeconds),
			reconcileLagFor, "warning",
			"Reconciles of the {{ $labels.controller }} controller take {{ $value | humanizeDuration }}",
			"The 99th percentile of one reconcile of the {{ $labels.controller }} controller in namespace "+
				"{{ $labels.namespace }} has been over 30 seconds, one control-plane request timeout, for 15 minutes. "+
				"A reconcile is meant to return quickly, so it is waiting on requests: the management API is slow "+
				"or unreachable. Check the management API pods and their logs, the FoundationDB cluster behind them, "+
				"and the operator's log for request timeouts. While it lasts, the controller's queue backs up "+
				"(SimplyblockOperatorWorkqueueLatencyHigh)."),
		alertRule("SimplyblockOperatorReconcileErrors",
			fmt.Sprintf(`sum by (%[1]s) (rate(%[2]s[5m])) / sum by (%[1]s) (rate(%[3]s[5m])) > %[4]g`,
				by, sel.of("controller_runtime_reconcile_errors_total"), sel.of("controller_runtime_reconcile_total"),
				reconcileErrorRatioThreshold),
			reconcileLagFor, "warning",
			"{{ $value | humanizePercentage }} of the {{ $labels.controller }} reconciles fail",
			"Over 10% of the reconciles of the {{ $labels.controller }} controller in namespace "+
				"{{ $labels.namespace }} have returned an error for 15 minutes. "+
				"A failed object is retried with a growing backoff, up to about 16 minutes, so its status falls behind. "+
				"The operator's log names the objects and the errors; the events on the objects say the same "+
				"where the controller records them. Errors from the management API point at the control plane, "+
				"conflicts and validation errors at the objects themselves."),
		alertRule("SimplyblockOperatorReconcileStuck",
			fmt.Sprintf(`max by (%s) (%s) > %d`, by, sel.of("workqueue_longest_running_processor_seconds"),
				stuckReconcileThresholdSeconds),
			"5m", "critical",
			"A reconcile of the {{ $labels.controller }} controller has run for {{ $value | humanizeDuration }}",
			"The oldest running reconcile of the {{ $labels.controller }} controller in namespace "+
				"{{ $labels.namespace }} has been running for over 10 minutes. A reconcile never blocks by design, "+
				"so it is hung, and it holds one of the controller's workers until it returns: "+
				"with a single worker, no object of this kind is reconciled at all. "+
				"The latency alerts stay silent, since they see a reconcile only when it ends. "+
				"The operator's log shows the last object the controller started on and the last request it made. "+
				"Keep that log for the bug report, then restart the operator pod to release the worker."),
	}
}

// reconcileLagRuleGroups is the spec.groups of the PrometheusRule.
func reconcileLagRuleGroups(sel metricsSelector) []any {
	return []any{map[string]any{"name": reconcileLagGroupName, "rules": reconcileLagAlerts(sel)}}
}

// reconcileLagRules are the alerts for the install's own Prometheus. It scrapes
// only the monitors in its namespace that carry its label, none of which is
// another controller-runtime process, so the rules need no selector.
func reconcileLagRules(namespace string) *unstructured.Unstructured {
	return monitoringObject(prometheusRuleGVK, namespace, reconcileLagRulesName, map[string]any{
		"groups": reconcileLagRuleGroups(""),
	})
}
