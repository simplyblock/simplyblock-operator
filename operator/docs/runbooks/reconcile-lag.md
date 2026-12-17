<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Operator reconcile lag: alerts and dashboard

When the control plane is slow, the operator falls behind: objects wait in a
controller's workqueue, the CR status goes stale, and a failure the operator
should react to reaches the reconciler late. controller-runtime exports the
signals for every controller, and the alerts and the dashboard below read them.
They live in one place for each Prometheus that can scrape the operator, and
they stay silent where none does.

## What ships

| Alert                                     | Severity | Fires when, per namespace and controller                                       | For |
|-------------------------------------------|----------|--------------------------------------------------------------------------------|-----|
| `SimplyblockOperatorWorkqueueBacklog`     | warning  | `workqueue_depth` is over 50                                                   | 15m |
| `SimplyblockOperatorWorkqueueLatencyHigh` | warning  | the 99th percentile of `workqueue_queue_duration_seconds` is over 60s          | 15m |
| `SimplyblockOperatorReconcileSlow`        | warning  | the 99th percentile of `controller_runtime_reconcile_time_seconds` is over 30s | 15m |
| `SimplyblockOperatorReconcileErrors`      | warning  | over 10% of reconciles return an error                                         | 15m |
| `SimplyblockOperatorReconcileStuck`       | critical | `workqueue_longest_running_processor_seconds` is over 600s                     | 5m  |

The thresholds are in
`operator/internal/controllers/controlplane/prometheus_reconcile_rules.go`,
each with the reason for its value. 30 seconds is the control-plane client's
request timeout (`atlas-lib/controlplane`), so a reconcile that takes longer is
waiting on requests that time out. The stuck alert covers what the latency
alerts cannot see: a histogram records a reconcile only when it ends, so a
reconcile that never returns leaves both latency alerts silent while it holds
the worker.

The **Operator reconcile lag** dashboard (`uid`
`simplyblock-operator-reconcile`) shows the same signals per controller: queue
depth, busy workers against `MaxConcurrentReconciles`, the longest running
reconcile, the queue wait and reconcile duration percentiles, reconciles by
result, the error ratio, retries, panics, and terminal errors. The dashed line
on a panel is the threshold of its alert. Its data source, job, namespace, and
controller are variables, so the same JSON works in the chart's Grafana and when
imported into any other.

## Where they live, and which installs scrape the operator

The rules and the dashboard read the operator's own metrics endpoint
(`--metrics-bind-address`, HTTPS behind Kubernetes authentication and
authorization). Neither does anything until a Prometheus scrapes it.

| Install path              | Endpoint served                                                    | Scraped by                                                                                      | Rules                                                                                                      |
|---------------------------|--------------------------------------------------------------------|-------------------------------------------------------------------------------------------------|------------------------------------------------------------------------------------------------------------|
| Helm chart                | Yes, with the metrics Service (`operatorMetrics.enabled`, default) | The install's Prometheus, and another with `operatorMetrics.serviceMonitor` and `.readers`      | `simplyblock-operator-reconcile` PrometheusRule, applied with the ControlPlane                             |
| Kustomize (`make deploy`) | Yes, with the metrics Service                                      | The install's Prometheus, and the cluster's once `../prometheus` is enabled in `config/default` | The ControlPlane's PrometheusRule, and `config/prometheus/operator_reconcile_rules.yaml` for the cluster's |
| OLM bundle                | Yes, with the metrics Service                                      | The install's Prometheus. Another needs a ServiceMonitor of its own (#468)                      | The ControlPlane's PrometheusRule                                                                          |

The metrics Service is `simplyblock-operator-controller-manager-metrics-service`
on every path, with the labels `control-plane: controller-manager` and
`app.kubernetes.io/name: simplyblock-operator` and the port `https`, so the
scrape job carries that name everywhere.

- **The install's own Prometheus.** The ControlPlane controller applies the
  `simplyblock-operator-reconcile` PrometheusRule next to
  `simplyblock-problems`, labeled so the install's Prometheus selects it,
  whatever the install path. It also applies the `simplyblock-operator`
  ServiceMonitor, labeled `storage.simplyblock.io/scraped-by: simplyblock`, which
  selects the metrics Service by its labels, and the
  `simplyblock-prometheus-metrics-reader` ClusterRole and binding, which let the
  `simplyblock-prometheus` ServiceAccount get `/metrics`. The monitor presents
  that account's token from `simplyblock-prometheus-token`. It finds the
  Service only in the ControlPlane's namespace, which is the operator's.
  The rules read every series of a metric, because nothing else this Prometheus
  scrapes exports controller-runtime metrics.
- **Another Prometheus, on the Helm path.** Set
  `operatorMetrics.serviceMonitor.enabled=true` and the labels its
  `serviceMonitorSelector` requires in `operatorMetrics.serviceMonitor.labels`
  (kube-prometheus-stack selects by `release`), and name its ServiceAccount in
  `operatorMetrics.readers`. The ServiceMonitor is rendered only where the
  cluster serves `monitoring.coreos.com/v1`. The scrape job is the same as on
  the Kustomize path, so `config/prometheus/operator_reconcile_rules.yaml`
  applies to that Prometheus with its namespace and labels adjusted.
- **The Kustomize install.** `config/prometheus` holds the ServiceMonitor and
  the same rules scoped to its scrape job,
  `simplyblock-operator-controller-manager-metrics-service`, because the
  cluster's Prometheus scrapes other controller-runtime operators too. To use
  them, enable `../prometheus` in `config/default/kustomization.yaml`, bind the
  Prometheus ServiceAccount to the `simplyblock-operator-metrics-reader`
  ClusterRole, and, where the Prometheus selects rules by a label
  (kube-prometheus-stack selects by `release`), add that label in an overlay.
  Import `helm-charts/charts/simplyblock-operator/dashboards/operator-reconcile.json`
  into that Prometheus's Grafana.
- **The dashboard in the chart.** With `controlplane.observability.enabled`, the
  chart's Grafana loads it from the `simplyblock-grafana-dashboard-operator`
  ConfigMap. Its data source is this release's Prometheus.

The Kustomize file is written from the Go rules, never edited:

```bash
cd operator
go test ./internal/controllers/controlplane/ -run TestKustomizeReconcileLagRulesMatch -update-kustomize-rules
```

`TestKustomizeReconcileLagRulesMatch` fails whenever the two differ.

## Runbook

Every alert names the controller. The controller is the lowercased kind it
reconciles, such as `storagenode` or `storagecluster`. Open the dashboard filtered
to that controller first: the panels together usually say which of the cases
below applies.

### SimplyblockOperatorWorkqueueBacklog

The queue holds each object once, so a depth that stays over 50 means the
controller's workers cannot keep up with the objects of that kind.

1. Look at **Busy workers.** At 100%, every worker is in a reconcile. Go on with
   `SimplyblockOperatorReconcileSlow`.
2. Look at **Reconcile error ratio** and **Retries.** Failing objects are
   retried with a growing backoff and keep the queue full. Go on with
   `SimplyblockOperatorReconcileErrors`.
3. Right after an operator restart, the full resync fills every queue at once.
   That drains in minutes and does not hold for 15.

### SimplyblockOperatorWorkqueueLatencyHigh

Objects wait over a minute for a worker. A delayed requeue does not count, so
this is how late every change, including a failure, reaches the reconciler, and
how stale the CR status is.

1. The workers are all busy. Check **Reconcile duration** for the same
   controller: slow reconciles are the usual cause.
2. **Workers per controller** shows how many workers the controller has. With
   one, a single slow object delays every other object of the kind.

### SimplyblockOperatorReconcileSlow

Reconciles take longer than one control-plane request timeout, so they are
waiting on the management API.

1. Check the management API pods (`simplyblock-webappapi`): restarts, CPU
   throttling, and their logs.
2. Check the FoundationDB cluster behind them: `kubectl get foundationdbcluster`
   and the FoundationDB dashboard.
3. Search the operator's log for request timeouts and for the objects the
   controller was working on.

### SimplyblockOperatorReconcileErrors

Over 10% of reconciles return an error. A failed object is retried with a
backoff that grows to about 16 minutes, so its status falls behind.

1. The operator's log names each failing object and its error. Events on the
   objects carry the same where the controller records them.
2. Errors from the management API point at the control plane: go on as for
   `SimplyblockOperatorReconcileSlow`.
3. Conflicts and validation errors point at the objects themselves.

### SimplyblockOperatorReconcileStuck

One reconcile has been running for over 10 minutes. A reconcile never blocks by
design, so it is hung, and it holds a worker until it returns. With one worker,
no object of the kind is reconciled at all.

1. Save the operator's log: it shows the last object the controller started on
   and the last request it made. The bug report needs it.
2. Restart the operator to release the worker:
   `kubectl -n <namespace> rollout restart deployment/<operator>`, where the
   Deployment is `simplyblock-operator` in a chart install and
   `simplyblock-operator-controller-manager` in a Kustomize install.
