<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

<!--
Runbook: the alerts on state that can be resolved, which the install's own
Prometheus evaluates. Written for administrators who receive the alerts and for
support. Keep it in step with
operator/internal/controllers/controlplane/prometheus_state_rules.go.
-->

# Storage state alerts

A failed device, an offline node or a fenced worker is announced by a
Kubernetes event when it starts. Events expire after an hour, but the state
lasts until something fixes it. The operator and the management API both keep
that state in gauges, and the `simplyblock-state` PrometheusRule alerts on those
gauges. Each alert fires for as long as the state lasts and resolves when it
ends.

Events that only mark a transition, such as a volume created or a node added,
have no resolution. They stay events and have no alert.

## What ships

The ControlPlane controller applies the `simplyblock-state` PrometheusRule next
to the install's Prometheus, which evaluates it. The alerts read two sources,
and that Prometheus scrapes both:

- **The operator's `/metrics`.** The state of the CRs, labelled with CR names
  (`cluster`, `node`, `device`, `pool`, `worker`).
- **The management API's `/api/v2/metrics`** (job `simplyblock_metrics`). The
  control plane's own status, labelled with its IDs and names (`cluster`,
  `cluster_name`, `snode`, `hostname`, `device`, `pool_name`).

When both sources carry a state, the alert reads the one that cannot hide it. A
StorageCluster's phase shows `Rebalancing` or `Shrinking` in place of `Degraded`,
so the cluster's degraded, read-only and suspended alerts read the control
plane's status instead.

Prometheus sends every firing alert to the install's Alertmanager. Its default
configuration delivers to no receiver. [Delivering alerts](alerting.md) explains
how to add one.

### Storage nodes

| Alert                                     | Severity | Fires when                                                           | For |
|-------------------------------------------|----------|----------------------------------------------------------------------|-----|
| `SimplyblockStorageNodeFailed`            | critical | the StorageNode phase is `Failed`                                    | 1m  |
| `SimplyblockStorageNodeOffline`           | critical | the StorageNode phase is `Offline`                                   | 5m  |
| `SimplyblockStorageNodeDegraded`          | warning  | the StorageNode phase is `Degraded`                                  | 10m |
| `SimplyblockStorageNodeNotProvisioned`    | warning  | the StorageNode phase is `Pending` or `Provisioning`                 | 30m |
| `SimplyblockStorageNodeImagesOutOfDate`   | warning  | the node runs images other than its desired ones                     | 2h  |
| `SimplyblockStorageNodeNetworkDetached`   | warning  | a declared network is not attached and verified                      | 10m |
| `SimplyblockStorageNodeHostUnreachable`   | warning  | the worker cannot reach the node's SPDK address on a network         | 10m |
| `SimplyblockStorageNodeHealthCheckFailed` | warning  | the control plane reports the node online but its health check fails | 10m |
| `SimplyblockStorageNodeDrainBlocked`      | warning  | a node removal is held by volumes no PersistentVolume accounts for   | 5m  |

A restart passes through `Provisioning`, not `Offline`, and takes less than 5
minutes, so a planned restart does not fire `SimplyblockStorageNodeOffline`.

### Storage devices

| Alert                                       | Severity | Fires when                                                                                  | For |
|---------------------------------------------|----------|---------------------------------------------------------------------------------------------|-----|
| `SimplyblockStorageDeviceFailed`            | critical | the StorageDevice phase is `Failed`                                                         | 1m  |
| `SimplyblockStorageDeviceDegraded`          | warning  | the StorageDevice phase is `Degraded` or `Unknown`                                          | 10m |
| `SimplyblockStorageDeviceSMARTFailing`      | critical | the SMART verdict is `Failing`                                                              | 5m  |
| `SimplyblockStorageDeviceSMARTWarning`      | warning  | the SMART verdict is `Warning`                                                              | 30m |
| `SimplyblockStorageDeviceSlow`              | warning  | the performance verdict is `Slow` against the device's fleet                                | 30m |
| `SimplyblockStorageDeviceHealthCheckFailed` | warning  | the control plane reports the device online but its health check fails                      | 10m |
| `SimplyblockStorageDeviceNearlyFull`        | warning  | the device holds more than the cluster's capacity warning threshold (80% where none is set) | 15m |
| `SimplyblockStorageDeviceReadLatencyHigh`   | warning  | the mean read latency over 5 minutes is over 50 ms, at over 1 IOPS                          | 15m |
| `SimplyblockStorageDeviceWriteLatencyHigh`  | warning  | the mean write latency over 5 minutes is over 50 ms, at over 1 IOPS                         | 15m |

The latency is `rate(latency_ticks) / rate(operations) / tick_rate_hertz`, the
only form that compares across nodes. NVMe devices answer in well under a
millisecond, so 50 ms means a device in trouble, not just a busy one.

### Storage clusters and pools

| Alert                                     | Severity | Fires when                                                                         | For |
|-------------------------------------------|----------|------------------------------------------------------------------------------------|-----|
| `SimplyblockStorageClusterUnavailable`    | critical | the StorageCluster phase is `Unavailable`                                          | 1m  |
| `SimplyblockStorageClusterSuspended`      | critical | the control plane reports the cluster `suspended`                                  | 1m  |
| `SimplyblockStorageClusterReadOnly`       | critical | the control plane reports the cluster `read_only`                                  | 1m  |
| `SimplyblockStorageClusterDegraded`       | warning  | the control plane reports the cluster `degraded`                                   | 5m  |
| `SimplyblockStorageClusterNotProvisioned` | warning  | the StorageCluster phase is `Pending`, `Creating`, `Provisioning` or `Activating`  | 1h  |
| `SimplyblockStoragePoolInactive`          | warning  | the control plane reports the pool `inactive`                                      | 5m  |
| `SimplyblockStoragePoolNearlyFull`        | warning  | a capacity-limited pool has used 90% of its limit                                  | 15m |
| `SimplyblockStoragePoolFullyProvisioned`  | warning  | a capacity-limited pool's volumes are promised its whole limit, so new claims fail | 5m  |
| `SimplyblockStoragePoolNotReady`          | warning  | the StoragePool phase is `Pending`                                                 | 30m |

A cluster also suspends on a deliberate shutdown. Silence
`SimplyblockStorageClusterSuspended` for a planned one.

The `simplyblock-problems` rule already covers a cluster below a resource floor,
over its capacity thresholds, or with degraded replication. Those alerts are not
repeated here.

### Control plane, CSI driver and object store

| Alert                                      | Severity | Fires when                                                                                     | For |
|--------------------------------------------|----------|------------------------------------------------------------------------------------------------|-----|
| `SimplyblockControlPlaneNotReady`          | critical | the control plane's readiness probe fails                                                      | 5m  |
| `SimplyblockControlPlaneComponentNotReady` | warning  | a control-plane component has fewer ready replicas than desired (the ControlPlane is Degraded) | 10m |
| `SimplyblockCSIControllerDown`             | critical | no CSI controller replica serves                                                               | 5m  |
| `SimplyblockCSINodePluginsNotReady`        | warning  | fewer workers run a ready node plugin than should                                              | 15m |
| `SimplyblockObjectStoreDegraded`           | warning  | the ObjectStore phase is `Degraded`                                                            | 10m |
| `SimplyblockSuperclusterMemberNotServing`  | warning  | a supercluster runs on fewer members than it was built with                                    | 5m  |
| `SimplyblockAPIRequestLatencyHigh`         | warning  | requests to the management API take more than 5 s on average over the last 5 minutes           | 10m |
| `SimplyblockAPIErrorRateHigh`              | warning  | more than 5% of the requests to the management API are answered with a server error (5xx)      | 10m |

The two API alerts read the requests each management API pod counts
(`http_requests_total` and `http_request_duration_seconds`, at `/_meta/metrics`,
scraped by the `simplyblock_api` job), over the last 5 minutes. Requests for the
API's own `/_meta` endpoints are left out, and only 5xx answers count as errors:
a 4xx is the caller's. An API that does not answer at all is
`SimplyblockControlPlaneNotReady`, which mutes both. For a slow API, check the
API pods' CPU and restarts, then FoundationDB, which every request reads. For
errors, the API pods' logs name the failing requests.

### Replication and backup

| Alert                               | Severity | Fires when                                                                        | For |
|-------------------------------------|----------|-----------------------------------------------------------------------------------|-----|
| `SimplyblockReplicationRPOViolated` | warning  | a volume's last replicated point is older than its policy's RPO                   | 5m  |
| `SimplyblockBackupsFailing`         | warning  | a backup policy has had a failed backup in the last 6 hours and no successful one | 15m |

### Two-node arbitration and fencing

These read four gauges the operator sets from the StorageCluster's
`status.arbitration` and each StorageFenceRemediation's phase:

- `simplyblock_storagecluster_node_fenced_state{cluster, worker}`
- `simplyblock_storagecluster_arbitration_state{cluster, state}`
- `simplyblock_storagecluster_arbitration_blocked_state{cluster, reason}`
- `simplyblock_storagefenceremediation_phase_state{remediation, worker, phase}`

The operator sets them on every pass, so they are correct again right after an
operator restart.

| Alert                                    | Severity | Fires when                                                                         | For |
|------------------------------------------|----------|------------------------------------------------------------------------------------|-----|
| `SimplyblockWorkerFenced`                | warning  | the arbiter keeps a worker fenced                                                  | 1m  |
| `SimplyblockArbitrationPartitioned`      | critical | the arbiter is `partitioned` or `degraded`                                         | 5m  |
| `SimplyblockArbitrationUnsettled`        | warning  | the arbiter is `deciding` or `healing`                                             | 30m |
| `SimplyblockArbitrationRecordUnreadable` | critical | the operator cannot read the arbitration record, so no verdict is followed         | 5m  |
| `SimplyblockArbitrationCannotRun`        | warning  | arbitration is on, but there is no record yet or not exactly two storage nodes     | 15m |
| `SimplyblockFenceRemediationBlocked`     | critical | a remediation will not taint its worker: volumes of other CSI drivers are attached | 5m  |
| `SimplyblockFenceRemediationPending`     | warning  | a remediation waits for the control plane to confirm the fence                     | 15m |
| `SimplyblockWorkerOutOfService`          | warning  | a worker has carried the out-of-service taint after a fence                        | 1h  |

[Two-node clusters: Kubernetes follows the storage fence](two-node-storage-fencing.md)
describes what each state means and what to do when a node stays fenced.

### The control plane's own alerts

| Alert                                       | Severity        | Fires when                                                         | For |
|---------------------------------------------|-----------------|--------------------------------------------------------------------|-----|
| `SimplyblockControlPlaneAlert`              | the alert's own | the control plane reports an alert as firing                       | 1m  |
| `SimplyblockControlPlaneAlertsNotEvaluated` | warning         | the control plane cannot evaluate a cluster's alerts, so reports none | 5m  |

The control plane works out what somebody has to act on and leaves out what was
done on purpose: a node an operator shut down, a device they removed, a node
that is down only while a peer restarts. The management API exports each alert
that fires (`simplyblock_alert_firing`), and this one alert fires for each,
with the alert's `kind` and `severity` as labels. Route and silence by them.
The alert's message and details are in the control plane's alert list
(`GET /api/v2/clusters/<cluster id>/alerts`).

Some kinds are states an alert above covers too. That alert mutes this one for
the same object, so a state is announced once and the muted one still shows in
the Alertmanager as inhibited. The other kinds have no other alert.

| Kind                                    | Severity | Means                                                              | Muted by, for the same object                                               |
|-----------------------------------------|----------|--------------------------------------------------------------------|-----------------------------------------------------------------------------|
| `node_offline`                          | critical | a node is offline and nobody shut it down                          | `SimplyblockStorageNodeOffline`                                             |
| `node_down`                             | critical | a node has been down for more than a minute, with no peer restart  | `SimplyblockStorageNodeFailed`                                              |
| `node_unavailable`                      | critical | a node is unreachable                                              | `SimplyblockStorageNodeFailed`                                              |
| `node_restart_hung`                     | critical | a node has been restarting for more than 3 minutes                 | nothing                                                                     |
| `node_restart_refused`                  | critical | a node is offline and its restart was refused for good             | nothing                                                                     |
| `node_unrecoverable_io_error`           | critical | a node reported an I/O error it could not recover, in the last hour | nothing                                                                     |
| `node_unrecoverable_jc_error`           | critical | a node reported a journal error, in the last hour                  | nothing                                                                     |
| `node_jc_compression_error`             | critical | a node reported a journal compression error, in the last hour      | nothing                                                                     |
| `device_unavailable`                    | critical | a device of an online node is unavailable, failed or gone          | `SimplyblockStorageDeviceFailed`, `SimplyblockStorageDeviceDegraded`        |
| `device_shrunk`                         | critical | a device's block device is smaller than the device                 | nothing                                                                     |
| `device_slow`                           | warning  | a device is slow against the others                                | `SimplyblockStorageDeviceSlow`                                              |
| `device_unhealthy`                      | either   | a device's health log says it fails (critical) or wears out (warning) | `SimplyblockStorageDeviceSMARTFailing`, `SimplyblockStorageDeviceSMARTWarning` |
| `cluster_degraded`                      | critical | a cluster is degraded and no operator shut a node down             | `SimplyblockStorageClusterDegraded`                                         |
| `cluster_suspended`                     | critical | a cluster is suspended                                             | `SimplyblockStorageClusterSuspended`                                        |
| `cluster_capacity_critical`             | warning  | a cluster reached its critical capacity threshold, in the last hour | `SimplyblockClusterCapacityCritical`                                        |
| `cluster_provisioned_capacity_critical` | warning  | a cluster reached its provisioned capacity limit, in the last hour | nothing                                                                     |

The control plane rates a degraded cluster critical, where
`SimplyblockStorageClusterDegraded` is a warning. While that one fires it
mutes this one, so a degraded cluster notifies as a warning, as before.

A removed device is `device_unavailable` with no alert to mute it: the
operator's device alerts cover the Failed and Degraded phases only.

The control plane names a node and a device by its own ids, and the alerts
above by their objects. The rule takes the object names from
`simplyblock_storagenode_info` and `simplyblock_storagedevice_info`, which the
operator exports, so this alert carries `node` and `device` like the others,
and the control plane's ids as `snode` and `device_id`. An alert on a node or
device the operator has no object for fires without the names, and nothing
mutes it.

`SimplyblockControlPlaneAlertsNotEvaluated` is the one sign that the alert
above is quiet because the control plane is blind, not because nothing is
wrong. A record it cannot read (an event with a bad date, a device field of
another type) stops the evaluation for that cluster, and it then exports no
alert for it. The alerts on node, device and cluster state still fire. The
management API's log names the record and the error, once for as long as it
lasts. Nothing mutes this alert.

The control plane's alert on its own API latency is not exported: the
`SimplyblockAPI*` alerts read every API pod's request metrics.

## What is not covered yet

- **Lasting problems the control plane only logs.** A degraded journal, a
  failing lvstore member, a blocked migration and the management node's own
  load have no state field or gauge in the management API yet
  (design-control-plane-event-bridge.md §4.1). A journal error the control
  plane does log fires as the `node_unrecoverable_jc_error` kind above.
- **The Kustomize install's cluster Prometheus.** The reconcile-lag rules have a
  copy in `config/prometheus` for a Prometheus outside the install. These rules
  do not, because half of them read the management API, which only the
  install's own Prometheus scrapes.
