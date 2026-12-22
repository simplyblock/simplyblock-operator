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

## What is not covered yet

- **Lasting problems the control plane only logs.** A degraded journal, a
  failing lvstore member, a blocked migration and the management node's own
  load or API latency have no state field or gauge in the management API yet
  (design-control-plane-event-bridge.md §4.1).
- **The Kustomize install's cluster Prometheus.** The reconcile-lag rules have a
  copy in `config/prometheus` for a Prometheus outside the install. These rules
  do not, because half of them read the management API, which only the
  install's own Prometheus scrapes.
