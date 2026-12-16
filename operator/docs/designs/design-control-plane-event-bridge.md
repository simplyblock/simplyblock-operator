# Design Document: Control-Plane Event Bridge

**Status:** Phases 1–3 implemented and live-tested on cluster_111. Phase 4
implemented for the floor and the fence loop (state, gauges, conditions, the
open-problem view, alerts), not live-tested; the other lasting problems of §6.1
are still to come
**Author:** geoffrey1330
**Date:** 2026-12-03
**Origin:** [`event-audit.md`](../event-audit.md) §3, priority P0
**Depends on:** sbcli `ClusterLogEntryDTO` additions (§4), not yet made

---

## Table of Contents

1. [Background](#1-background)
2. [Goals and Non-Goals](#2-goals-and-non-goals)
3. [What the Control Plane Offers Today](#3-what-the-control-plane-offers-today)
4. [Control-Plane Changes](#4-control-plane-changes)
5. [Architecture](#5-architecture)
6. [Where Each Entry Goes](#6-where-each-entry-goes)
7. [Mapping an Entry to an Object](#7-mapping-an-entry-to-an-object)
8. [The Kubernetes Event](#8-the-kubernetes-event)
9. [Delivery: Restarts, Gaps and Duplicates](#9-delivery-restarts-gaps-and-duplicates)
10. [Volume and Noise Control](#10-volume-and-noise-control)
11. [Alternatives Considered](#11-alternatives-considered)
12. [Testing](#12-testing)
13. [Implementation Phases](#13-implementation-phases)
14. [Open Questions](#14-open-questions)

---

## 1. Background

The control plane keeps a per-cluster event log (`EventObj`,
`sbcli/simplyblock_core/models/events.py`). Its monitors and API write an entry
whenever something happens to a cluster, node, device, pool, volume, snapshot,
task, backup or migration. Many entries are things the operator cannot learn
any other way:

| Event | Written by | What it says |
|---|---|---|
| `DISTR_IO_ERROR` | distrib event collector | A distrib reported an I/O it could not serve |
| `FENCE_LOOP` | storage events | A client LVS port was fenced again after every reopen, and the control plane stopped reopening it |
| `LUN_TAKEOVER` | LUN takeover | An array LUN was, or could not be, taken over after its node failed |
| `REPLICATION_STALLED` | lvol events | A replication step on the target keeps failing (merge out of memory, leaderless target, low space) |
| `FLOOR` | cluster events | Online resources fell below an erasure-coding floor, or recovered |
| `CAPACITY`, `LIMIT_REACHED` | cluster and management events | Capacity thresholds crossed; an object limit refused an operation |
| `STATUS_CHANGE` (Warning or above) | storage and device events | RPC timeouts, port-check failures, orphaned objects, device latency outliers, a device shrink, a failed resize, a failed restart |

The operator never reads this log, so none of it appears on a Kubernetes
object (event audit §1, finding 1). It polls and streams *state*, so it can
see that a node is offline but not the control plane's account of why, and it
misses events that are not state at all.

The goal set for the operator is that all relevant event information is on
the operator object it concerns. This design adds a bridge that streams the
log and records each relevant entry as a Kubernetes event on the matching CR.

## 2. Goals and Non-Goals

### Goals

- Every Warning, Error or Critical log entry about an object the operator
  manages is visible on that object's CR within seconds: a one-off happening as
  a Warning event, a lasting problem as a condition that stays until it is
  resolved (§6).
- Every open problem in a cluster is listed in one place, the StorageCluster,
  and each one is paired with the event that resolved it (§6.4, §6.5).
- Selected Info entries appear as Normal events where they explain a change
  the operator does not already report (§6).
- No entry is recorded twice: not across operator restarts, not across leader
  changes, and not across the stream's hourly reconnects.
- An entry that may have been lost is reported as a gap, never skipped
  silently.
- Every event identifies the control plane as its source and carries the
  entry's identifiers, so it can be found in `sbctl cluster get-logs`.

### Non-Goals

- **Replacing the operator's own events.** The phase events added with the
  audit (`NodeOffline`, `ClusterDegraded`, …) stay. The bridge does not repeat
  plain status changes they already report (§6.6).
- **Using events as reconcile triggers.** Events are an observability record
  (design-sse-push-notifications §1). The bridge changes no CR status and
  triggers no reconcile. Problems that last are conditions, which the
  reconcilers set from control-plane state, not from log entries (§6.3).
- **Using events for problems that last.** Kubernetes keeps events for an hour
  by default (`--event-ttl`), while a fence loop or a stalled replication can
  outlast that. Such a problem is a condition and a metric (§6).
- **Keeping a history.** The log itself, Grafana and `sbctl cluster get-logs`
  remain the history.
- **The Docker (non-Kubernetes) deployment.** It has no CRs; its Grafana event
  alerts are covered by `sbctl cluster event-alerts`.

## 3. What the Control Plane Offers Today

`GET /api/v2/clusters/{id}/logs?limit=N` returns the most recent entries,
oldest first. `?watch=true` streams them
(`simplyblock_web/api/v2/cluster/__init__.py:323`,
`cluster_ops.watch_events`):

- **The stream is a tailed scope.** The snapshot is the last
  `EVENT_LOG_TAIL` = 50 entries, sorted by date. A new entry arrives as
  `created`. An entry that ages out of the tail arrives as `deleted` with an
  empty body.
- **An entry can be updated.** The distrib event collector increments `count`
  on a repeated event (`main_distr_event_collector.py:673`), which arrives as
  `updated`.
- **Every SSE event carries `id:`,** the entry's key. Nothing else is
  replayed: `Last-Event-ID` is ignored, and a reconnect delivers a fresh
  snapshot (design-sse-push-notifications §3.6).
- **The stream closes after one hour,** as every watch stream does.

The DTO the API returns (`ClusterLogEntryDTO`, `_dtos.py:298`) is too thin
for the bridge:

| Field | Present | Problem |
|---|---|---|
| `id`, `cluster_id`, `date`, `event`, `level`, `message`, `status` | yes | — |
| `node_id` | yes | Not always a node: device entries put the **device** id here (`device_events._device_event`) |
| `storage_id`, `vuid` | yes | Usable for distrib and JM entries only |
| `object_name` (the model's class, e.g. `StorageNode`, `NVMeDevice`, `LVol`) | **no** | Without it the entry's kind is unknown |
| `object_dict` id (the object's uuid) | **no** | Without it a pool, volume or cluster entry names no object |
| `domain`, `caused_by` | **no** | Needed to tell a monitor's finding from an operator request |
| `count` | **no** | Folded into the message text for two event types only |

## 4. Control-Plane Changes

The bridge needs these additions to `ClusterLogEntryDTO`. All are additive
fields, so existing clients are unaffected:

```python
class ClusterLogEntryDTO(BaseModel):
    ...                              # existing fields unchanged
    domain: str                      # cluster | management | storage | distr | jm
    caused_by: str                   # cli | api | monitor
    count: int                       # repetitions folded into this entry
    object_kind: str | None          # EventObj.object_name: StorageNode, NVMeDevice, LVol, Pool, Cluster, ...
    object_id: str | None            # object_dict["uuid"]
    object_node_id: str | None       # the storage node the object is on (devices, lvols), when known
    object_pool_id: str | None       # the pool, for LVol and SnapShot entries
    code: str | None                 # stable name of the situation (see below)
```

**`code`** is the one change that is more than a projection. Today's `event`
values are coarse. `STATUS_CHANGE` covers a status change, an RPC timeout, a
latency outlier and a shrink, so an event reason built from it cannot say which
happened. The helper that writes each entry names the situation precisely
(`snode_rpc_timeout`, `device_shrink_detected`,
`replication_merge_failing`, …). Recording that name on the entry gives the
bridge a stable, precise reason (§8). Entries written before the change have no
`code`, and the bridge then falls back to `event`.

### 4.1 State for conditions, and the missing metrics

A condition is built from state (§6.3), so each lasting problem needs its
state readable through the API, not only written to the log:

| Problem | Readable today | sbcli addition |
|---|---|---|
| Below a floor | No: only the log entry, and `degraded` status without the reason | `floor_violations: list[str]` on the cluster DTO; gauge `simplyblock_cluster_floor_violation` |
| Capacity over a threshold | Yes: the cluster DTO's `capacity` and its thresholds | — |
| Fence loop | No: the `FenceReleaseLedger` is not exposed | `fence_loops: [{lvstore, until}]` on the node DTO; gauge `simplyblock_snode_fence_loop_active{lvstore}` |
| Replication stalled | Yes: the replication status read (`state`), and `simplyblock_replication_degraded` | — |
| Journal degraded, lvstore member failing | No | A `journal` and `lvstore_members` health field on the node DTO, and gauges |
| Management-node usage and API latency | No | Gauges |

Counters for the one-off rows of §6.1, incremented where the entry is written:
`simplyblock_distr_io_errors_total`, `simplyblock_lun_takeover_total{outcome}`,
`simplyblock_rpc_timeouts_total`, `simplyblock_device_latency_outliers_total`.

## 5. Architecture

```
control plane                     operator (leader only)
─────────────                     ──────────────────────────────────────────────
/clusters/{id}/logs?watch=true ─► LogSubscription (cpinformer)       Ingest: decode, queue
                                       │  per cluster scope           (no I/O on the stream goroutine)
                                       ▼
                                  bounded queue per cluster
                                       │
                                       ▼
                                  EventBridge (manager.Runnable)
                                    filter (§6) → map (§7) → write (§8)
                                    mark + gap handling (§9)
                                       │
                                       ▼
                                  events.k8s.io/v1 Event on the CR
```

- **`LogSubscription`** is a new `cpinformer` subscription. It has one scope
  per StorageCluster, driven by the same `ScopeSet` the cluster stream uses,
  and its path is `/api/v2/clusters/<id>/logs/`. `Ingest` follows the
  subscription contract (`cpinformer/subscription.go`): it decodes the entry,
  puts it on the cluster's queue, and returns. It does no API calls. The
  queue is bounded (1000 entries). When it is full, the oldest queued entry is
  dropped and counted, and the drop is reported as a gap (§9.3).
- **`EventBridge`** drains the queues and does the Kubernetes writes. It is a
  runnable rather than a reconciler, because it writes events and no state, so
  there is nothing to reconcile.
- **Leader election.** Both run on the leader only, as the subscription
  manager already does (design-sse-push-notifications §8). On failover the new
  leader opens the stream and resumes from the mark (§9).

## 6. Where Each Entry Goes

An entry is one of four things, and each has its own place. Events are only
one of them, because they expire after an hour.

| Kind of entry | Where it goes | Read with |
|---|---|---|
| **A problem that lasts** until something fixes it | A condition on the CR (§6.3), and a gauge metric | `kubectl describe`, `kubectl get` (printer column), Prometheus |
| **A one-off happening** (an I/O error, a LUN takeover, an RPC timeout) | An Event on the CR (this bridge), and a counter metric | `kubectl describe` within the hour, Prometheus |
| **A change the operator already reports** (a status change) | Nowhere new: the operator's own phase event (§6.6) | `kubectl describe` |
| **History** | The control-plane log, as today | `sbctl cluster get-logs`, Grafana |

Alerting is built on the metrics: the Prometheus the operator runs for the
control plane evaluates a PrometheusRule over the gauges below (none shipped
before). It is applied beside that Prometheus and its monitors, and selected
the same way, so the rules exist exactly where that Prometheus does. A condition is there for
installations without Prometheus (an OpenShift cluster without user workload
monitoring, see #1029), and because a metric does not show in `kubectl describe`.

### 6.1 Per entry type

`code` is the field added in §4. The counters marked *new* and the state the
conditions are derived from are sbcli additions (§4.1).

| Entry (`event` / `code`) | Kind | Condition (on) | Metric | Event (bridge) |
|---|---|---|---|---|
| `FLOOR` / `cluster_floor_violation`, `cluster_floor_restored` | Lasting | `BelowFloor` (StorageCluster), reason the floor text | `simplyblock_cluster_floor_violation` *new* | No; the condition's transitions record `BelowFloor` / `FloorRestored` |
| `CAPACITY` / `cluster_cap_warn`, `cluster_cap_crit`, `cluster_prov_cap_*` | Lasting | `CapacityHigh` (StorageCluster), reason `Warning` or `Critical` | `simplyblock_cluster_size_used_bytes` against `..._capacity_*_threshold_ratio` (exist) | No |
| `CAPACITY` / `dist_usage_warning`, `api_latency_warning` | Lasting | `ControlPlaneDegraded` (ControlPlane) | *new* gauges | No |
| `FENCE_LOOP` / `snode_fence_loop_detected` | Lasting, up to the ledger window | `PortFenceLoop` (StorageNode), naming the lvstore and when the window ends | `simplyblock_snode_fence_loop_active{lvstore}` *new* | No |
| `REPLICATION_STALLED` / `replication_merge_failing`, `replication_target_leaderless` | Lasting | `ReplicationStalled` (StorageCluster), listing the volumes; the PVC gets the opening event | `simplyblock_replication_degraded`, `..._lag_seconds` (exist) | No |
| `REPLICATION_STALLED` / `migration_space_low` | Lasting | `MigrationBlocked` (StorageCluster) | *new* gauge | No |
| `STATUS_CHANGE` / `jm_corrupt_not_wiped`, `jm_raid_not_rebuilt`, `jm_raid_rebuild_failing` | Lasting | `JournalDegraded` (StorageNode) | `simplyblock_snode_journal_degraded` *new* | No |
| `LVS_MEMBER_REGISTER_FAILING` | Lasting | `LvstoreMemberDegraded` (StorageNode) | *new* gauge | No |
| `DISTR_IO_ERROR` / `snode_distrib_io_error` | One-off | — | `simplyblock_distr_io_errors_total` *new* | Warning on the StorageDevice |
| `LUN_TAKEOVER` / `lun_taken_over`, `lun_takeover_failed`, `lun_cold_open_failed`, `lun_*` | One-off | — | `simplyblock_lun_takeover_total{outcome}` *new* | Warning on the StorageNode |
| `STATUS_CHANGE` / `snode_rpc_timeout` | One-off | — | `simplyblock_rpc_timeouts_total` *new* | Warning on the StorageNode |
| `STATUS_CHANGE` / `snode_port_check_correlated`, `snode_orphaned_objects`, `node_ports_changed`, `sync_site_returned` | One-off | — | — | Warning on the StorageNode |
| `STATUS_CHANGE` / `device_latency_outlier`, `device_shrink_detected`, `device_resize_failed`, `device_restart_teardown_warning` | One-off | — | `simplyblock_device_latency_outliers_total` *new* | Warning on the StorageDevice |
| `LVS_MEMBER_REPAIR`, `LVS_MEMBER_AUTO_RESTART`, `LVS_MEMBER_BLOCKS_DELTA` | One-off | — | — | Warning on the StorageNode |
| `REPLICATION_FULL_SEND`, `migration_failed`, `migration_cancelled` | One-off | — | — | Warning on the PVC |
| `LIMIT_REACHED` / `limit_reached_*` | One-off | — | — | Warning on the object refused |
| `STATUS_CHANGE` Info of a cluster, node, device or pool; distrib device-removal reports (`SPDK_BDEV_EVENT_REMOVE`) | Already reported | — | (status gauges exist) | No (§6.6) |
| Info of a volume, snapshot, task, port, backup or migration | History | — | — | No |

### 6.2 Bridge rules

What is left for the bridge is the one-off rows of §6.1. The rules:

| Entry | Forwarded as |
|---|---|
| A `code` of a lasting row of §6.1, or an `event` of `FLOOR`, `CAPACITY`, `FENCE_LOOP`, `REPLICATION_STALLED` | **dropped**: a condition reports it (§6.3) |
| Level Warning, Error or Critical, any other kind | Warning |
| Level Info, `LUN_TAKEOVER` | Normal |
| Level Info, `OBJ_CREATED` / `OBJ_DELETED` of a node, device or pool, whose `code` is that object's creation or deletion (`snode_add`, `device_create`, `pool_add`, and their deletions; any, on an entry with no code) | Normal. A port allowed or denied is also recorded as created on a node, and is not forwarded |
| Level Info, `STATUS_CHANGE` of a kind the operator mirrors (cluster, node, device, pool) | **dropped** (§6.6) |
| A distrib's device-removal report (`SPDK_BDEV_EVENT_REMOVE`) | **dropped** (§6.6) |
| Level Info of a volume, snapshot, task, port or backup | **dropped** (§10) |
| Level Debug | **dropped** |

The rules are a table in code, so a rule can change without code elsewhere
changing. The dropped entries are counted in a metric by rule, so whether they
are worth forwarding can be decided from data rather than guessed.

### 6.3 Conditions for problems that last

A lasting problem is a condition with the standard `metav1.Condition`
semantics: `status: "True"` while the problem is open, `"False"` once it is
resolved, with `lastTransitionTime`, a `reason` and a `message`.

- **Derived from state, never from log entries.** The reconciler of the CR
  sets the condition from what the control plane reports *now* (a DTO field,
  §4.1), on every sync. A log entry can be missed (§9.3), and several have no
  resolving entry at all: nothing is written when a fence loop's window rolls
  past or a stalled replication catches up. A condition built from entries
  would stay open forever in those cases. Built from state, it closes when the
  state does.
- **The bridge sets no condition.** It stays a writer of events only (§2).
- **Where conditions live.** StorageCluster gains `status.conditions`;
  StorageNode already has the field. StoragePool, StorageDevice and the
  ControlPlane gain it with their first condition. A
  PVC is not the operator's to add conditions to: a volume's lasting problem
  is a condition on its StorageCluster that lists the claims, and the PVC
  receives the opening and closing events.
- **Bounded.** One condition per problem type and object, not per occurrence.
  A list inside a condition (the stalled volumes, the fenced lvstores) is cut
  at 10 names, followed by "and N more".

### 6.4 Open and resolved

Each condition transition records one event, after the status write:

| Transition | Event |
|---|---|
| `False`/absent → `True` | Warning `<Type>`, e.g. `PortFenceLoop`: what, where, since when |
| `True` → `False` | Normal `<Type>Resolved`, e.g. `PortFenceLoopResolved`: how long it was open, and what resolved it when the state says (the node restarted, the window rolled past, replication caught up) |

So the pair *opened / resolved* is always readable:

- **Open now:** the conditions with `status: "True"`. They do not expire.
- **Resolved recently:** the condition with `status: "False"` keeps its
  `lastTransitionTime` and the resolving reason until it opens again. The
  `<Type>Resolved` event shows it for the hour after.
- **Earlier:** the control-plane log.

### 6.5 One view of every open problem

To answer "is anything wrong in this cluster" without visiting every object,
the StorageCluster reconciler rolls up the open conditions of the cluster
and of its StorageNodes (and of its other objects as they gain conditions):

```yaml
status:
  openProblems:
    count: 2
    critical: 1
    items:                          # at most 20, most severe and oldest first
      - kind: StorageNode
        name: vm03
        type: PortFenceLoop
        severity: Critical
        since: "2026-12-04T10:02:11Z"
        message: "lvstore LVS_4033 fenced on this node until 10:12:11"
      - kind: StorageCluster
        name: simplyblock
        type: CapacityHigh
        severity: Warning
        since: "2026-12-04T08:40:00Z"
```

- **Severity** is fixed per condition type in a table in code (§6.1). A
  `Critical` type is one where I/O is or may be failing: `BelowFloor`,
  `PortFenceLoop`, `JournalDegraded` with `jm_corrupt_not_wiped`,
  and `CapacityHigh` at `Critical`.
- **Printer column.** `kubectl get storagecluster` shows `PROBLEMS` (the
  count), and `-o wide` adds `CRITICAL`.
- **Metric.** `simplyblock_storagecluster_problem_state{namespace,cluster,kind,name,type,severity}`
  is 1 while a condition is open, and its series is removed once it closes. It is the operator-side view, for
  installations whose Prometheus scrapes the operator but not the control
  plane.

### 6.6 No double reporting of status

The operator already reports a node, cluster, device or pool changing status
(`NodeOffline`, `ClusterDegraded`, `DeviceFailed`, `PoolInactive`, …) from its
own reading of the same state. If it also forwarded the control plane's Info
`STATUS_CHANGE` entries, every transition would be recorded twice. Those
entries are dropped.

The same holds for a distrib's report that a device was removed
(`SPDK_BDEV_EVENT_REMOVE`). On cluster_111 it put `ControlPlaneDeviceStatus` on
each device beside the operator's own `DeviceStateUnknown` for the same
transition. It is dropped and counted. The reporting peers it named are not
lost: they are in the log.

Entries of the same `event` value at Warning or above are kept, because they
are not plain status changes: an RPC timeout, a port-check correlation, a
latency outlier. This is where the `code` field (§4) matters: it is what lets
the event say which of these it is.

## 7. Mapping an Entry to an Object

The entry's kind and id select the CR. The mapping reads the manager's cache,
never the API server, and only the cluster's own objects are candidates (an id
another cluster's object carries is not this cluster's). Phase 1 resolves
clusters, nodes and pools by `status.uuid` and devices by name from their node
(`StorageDeviceName`), so it needs no new registry; the subscription itself does
no lookup, since it runs on the stream goroutine.

| `object_kind` | CR | Lookup |
|---|---|---|
| `Cluster` | StorageCluster | `ClusterRegistry` (backend cluster id → object) |
| `StorageNode` | StorageNode | `NodeRegistry` (backend node id → object) |
| `NVMeDevice` | StorageDevice | The node by `object_node_id`, then the device named after it (`StorageDeviceName`). The control plane writes a device's creation about a second before the operator creates its StorageDevice, so an entry whose device has no object yet is held, retried every 2 s for up to 20 s, and only then goes on the node. A cluster's mark is not written while one of its entries is held, so a restart reads the entry again |
| none, with `storage_id` (a distrib's report) | The StorageDevice with that `status.clusterDeviceOrder` in the cluster, with the reporting node (`node_id`) related | A device lost on one node is reported by the others, so the report goes on the device, not on the node that noticed. `clusterDeviceOrder` is published on StorageDevice status from the control plane's `cluster_device_order` |
| `Pool` | StoragePool | The cluster's StoragePool with that `status.uuid` |
| `LVol` | The PVC bound to the volume, with the PV as related; the PV when no claim holds it | The manager's PV-by-volume-handle index (`kube.IndexPVByVolumeHandle`, now registered once in `cmd/main.go`), keyed `cluster:pool:lvol` from `cluster_id`, `object_pool_id`, `object_id`. Only simplyblock's PVs are keyed |
| `SnapShot` | The VolumeSnapshot its content is bound to, with the content as related; the content when the VolumeSnapshot is gone | The simplyblock VolumeSnapshotContent whose snapshot handle (taken or pre-provisioned) ends in `:<object_id>`. Reading contents needs `get`/`list`/`watch` on `volumesnapshotcontents`, added to the operator's role |
| `MgmtNode` | ControlPlane | The ControlPlane beside the cluster, or the installation's only one |
| anything else, or no match | StorageCluster | The entry's cluster, with the object named in the message |

**Events about cluster-scoped objects** (a PV no claim holds, a
VolumeSnapshotContent) are created in `default`, as the API server's own
events about such objects are.

**Known limit.** A PV provisioned by an older driver that put the pool's
*name* in the handle's middle segment is not found by its uuid handle, so its
entries go on the cluster. Those handles are rewritten by the upgrade's
migration step.

**Fallback.** An entry is never dropped for lack of a target. If nothing
more specific matches, the event goes on the StorageCluster, so nothing
relevant is lost.

**Fan-out.** An entry with a single object produces one event. The
StorageCluster does not also receive every node and device entry; its own
phase events summarize those.

## 8. The Kubernetes Event

| Field | Value |
|---|---|
| `regarding` | The CR from §7 |
| `related` | The node, for a device entry. The PV, for a volume entry. Otherwise unset |
| `type` | Warning or Normal, per §6.2 |
| `reason` | `ControlPlane` + CamelCase of `code`, e.g. `ControlPlaneSnodeRpcTimeout`, `ControlPlaneDeviceShrinkDetected`. Without a `code`: `ControlPlane` + CamelCase of `event`, e.g. `ControlPlaneFenceLoop` |
| `action` | The entry's `domain`, CamelCase: `Cluster`, `Storage`, `Distr`, `Jm`, `Management` |
| `note` | The control plane's message, then `[cp-event <id>, <caused_by>, <date RFC3339>]`. A `storage_id` or `vuid` is added when present |
| `reportingController` | `simplyblock.io/control-plane-bridge`, so the source can be filtered (`kubectl get events --field-selector reportingComponent=...`) |
| `metadata.name` | `<regarding-name>.cp-<first 16 hex chars of the entry id>` (§9.1) |

The `ControlPlane` prefix keeps these reasons apart from the operator's own
reasons: a reader can tell the control plane's account from the operator's.

## 9. Delivery: Restarts, Gaps and Duplicates

The stream has no replay (§3), and the operator restarts, fails over and
reconnects every hour. The bridge handles this in three layers.

### 9.1 Deterministic event names

The bridge writes `events.k8s.io/v1` Event objects itself, through the
client, rather than through the recorder. Each event's name is derived from
the entry id (§8). If the same entry is seen twice (a snapshot after a
reconnect, a second leader), the create answers `AlreadyExists`, and that
counts as success. This makes duplicates harmless for as long as Kubernetes
keeps the event (one hour by default).

The operator's ClusterRole already allows `create` and `patch` on events in
every namespace (`config/rbac/role.yaml:75-84`), so no RBAC change is needed.

### 9.2 The mark

Each StorageCluster status gains a field:

```yaml
status:
  controlPlaneEvents:
    lastForwarded:        # the newest entry the bridge has written
      date: "2026-12-03T10:04:11.412Z"
      id: "6f3a…"
    lastGap:              # set when a gap was reported, for §9.3
      from: "…"
      to: "…"
```

- **When it is written.** The bridge writes the mark at most every 30 s, and
  on shutdown. It is not written per entry, which would mean one status write
  per log entry.
- **Dates are kept to the microsecond** (`metav1.MicroTime`). Entries are
  milliseconds apart, and a mark rounded to the second would misplace every
  entry written later in that second. Entries of the mark's own millisecond
  are told apart by id but not ordered by it, since ids are random: another
  entry of that millisecond counts as after the mark.
- **On a first start, with no mark,** only entries of the last hour (the
  lifetime of an event) are recorded, so a new bridge does not record a
  snapshot of history as if it were news.
- **On every snapshot**, entries at or before the mark are skipped. Entries
  between the mark and the moment the operator stopped fall inside the 30 s
  window, and §9.1 catches those.
- **The mark outlives the one-hour event TTL.** So a restart after a long
  outage does not record a day of old entries again: the mark filters them out
  before §9.1 would have to.

### 9.3 Gaps

A gap is possible when the oldest entry in a snapshot is newer than the mark
and the snapshot is full (50 entries). Then more than 50 entries were written
while the bridge was away. In that case:

1. The bridge backfills with `GET /logs?limit=500` and forwards what lies
   after the mark.
2. If the backfill still does not reach the mark, or the queue dropped entries
   (§5), it records one Warning on the StorageCluster,
   `ControlPlaneEventsMissed`: "control-plane log entries between <mark> and
   <oldest seen> may not have been recorded as events; see `sbctl cluster
   get-logs <id>`". It also sets `lastGap`.

### 9.4 Updated entries

An `updated` entry with a higher `count` is the same occurrence repeated. The
bridge patches the existing Event's `series.count` and
`series.lastObservedTime`, the way the events API records a repetition. It
does not create a new event.

## 10. Volume and Noise Control

- **What is dropped.** The filter (§6) removes most volume. Volume, snapshot
  and task Info entries are created per object and make up the bulk of a busy
  log; they are not forwarded.
- **Per-object rate limit.** Each regarding object has a token bucket of 10
  events per minute. Entries over the limit are folded into one
  `ControlPlaneEventsSuppressed` Normal event per minute, with the count and
  the reasons suppressed, and counted in a metric. A suppressed entry still
  moves the mark: it was read, and leaving it out was a decision, not a gap.
  The bridge's own gap events are never rate-limited.
- **Metrics.** The bridge exports counters for forwarded, dropped by rule,
  dropped by rate, unmapped (sent to the StorageCluster), gaps and queue
  overflow. They show whether the rules are right on a real cluster before any
  of them is loosened.

## 11. Alternatives Considered

| Alternative | Why not |
|---|---|
| The control plane writes Kubernetes events itself (it already patches node CR status in Kubernetes mode) | A managed control plane runs on another Kubernetes cluster and cannot reach these CRs. The Docker deployment has no Kubernetes. It would also tie the control plane's event code to Kubernetes object names a second time |
| Poll `GET /logs` | Polling is what the SSE design replaced. A 50-entry tail polled every N seconds loses entries in bursts and still needs the same mark and dedup |
| Events for everything, including lasting problems | Events expire after an hour (`--event-ttl`). A fence loop, a stalled replication or a floor violation can outlast that, and someone checking later sees nothing. Several also have no resolving log entry, so nothing would say they ended (§6.3) |
| Metrics only | Prometheus is not always installed, and a metric does not show in `kubectl describe`. Conditions cover both (§6) |
| Conditions set by the bridge from log entries | An entry can be missed (§9.3), and fence loops and stalls write no resolving entry, so the condition would never close. Conditions are set from state by the reconcilers |
| Mirror the log into a CRD (`ClusterEventLog`) | It duplicates the log's storage in etcd and is not where `kubectl describe` looks. Events are the Kubernetes idiom for this |
| Rely on Grafana alerts | Alerts are not on the object, and the Kubernetes deployment does not provision the event-log alerts |
| Forward everything | One `OBJ_CREATED` per volume and snapshot would drown the entries that matter and strain the API server on a busy cluster |

## 12. Testing

Tests are written first, in the operator's style (behaviour-named, a fake
control plane, a capturing recorder or fake client):

- **Filter.** Every row of §6.2, including an Info `STATUS_CHANGE` of a
  mirrored kind being dropped while the same event at Warning is kept.
- **Mapping.** Every row of §7, the device entry whose `node_id` is the
  device, the volume handle built from cluster, pool and lvol, and the
  fallback to the StorageCluster for an unknown kind and for an id no
  registry holds.
- **Event fields.** Reason with and without `code`, action, the note carrying
  the entry id, deterministic name, and the related object.
- **Delivery.**
  - Snapshot replay after a reconnect writes nothing new.
  - The mark filters entries older than it.
  - A full snapshot past the mark triggers the backfill, and then
    `ControlPlaneEventsMissed` when the backfill doesn't reach the mark.
  - An `updated` entry bumps `series.count`.
  - Queue overflow reports a gap.
- **Noise.** The rate limit folds the excess into `ControlPlaneEventsSuppressed`.
- **Leader.** The runnable needs leader election.
- **Live.**
  - On a lab cluster, stop one storage node's SPDK, so the monitors write
    `snode_rpc_timeout` and status entries. The StorageNode should show
    `ControlPlaneSnodeRpcTimeout` beside the operator's `NodeFailed`.
  - Restart the operator mid-burst and confirm no duplicate events and no
    unreported gap.

Mutation checks run on every guard (filter rules, mark comparison, gap
condition, rate limit), as for the other event fixes.

## 13. Implementation Phases

| Phase | Scope | Repository |
|---|---|---|
| 0 | DTO additions and `code` on every `log_event_cluster` caller (§4), with API tests | sbcli |
| 1 | (done) `LogSubscription`, `EventBridge`, filter, mapping for cluster, node, device and pool, deterministic names, mark and gaps | operator |
| 2 | Volume entries to PVCs, snapshot entries to VolumeSnapshots, management entries to ControlPlane (done) | operator |
| 3 | (done) Rate limit and suppression event, and the metrics `simplyblock_storagecluster_controlplane_events_total{outcome}` (`forwarded`, `forwarded_to_cluster`, `dropped`, `suppressed`) and `simplyblock_storagecluster_controlplane_event_gaps_total{cause}` (`tail`, `queue`). Not done: a dashboard panel, since the chart ships no operator dashboard to add one to | operator |

| 4a | State fields and the new gauges and counters (§4.1). Done for the floor (`Cluster.floor_violations`, kept by the monitor) and the fence loop (`Cluster.fence_loops`, kept when a loop is reported), with `simplyblock_cluster_floor_violation` and `simplyblock_snode_fence_loop_active`. To come: the journal and lvstore-member state, and the counters | sbcli |
| 4b | Bridge rules of §6.2. Done: a lasting entry is dropped once its condition exists (a table its conditions add their codes to), and the device-removal report is dropped | operator |
| 4c | Conditions from state and the event pair of §6.4. Done: `BelowFloor` on StorageCluster (which gains `status.conditions`) and `PortFenceLoop` on StorageNode. A reading without the field leaves the condition as it is. To come: `CapacityHigh`, `ReplicationStalled`, `MigrationBlocked`, `JournalDegraded`, `LvstoreMemberDegraded`, `ControlPlaneDegraded` | operator |
| 4d | Done: `status.openProblems`, the `Problems` and `Critical` printer columns and `simplyblock_storagecluster_problem_state` (§6.5) | operator |
| 4e | Done: the `simplyblock-problems` PrometheusRule on the operator-managed Prometheus (floor, fence loop, capacity warning and critical, replication degraded), selected by its `ruleSelector`, and removed by the cleanup script | operator |
| 4f | Done: the `simplyblock-state` PrometheusRule, alerts on the resolvable state the operator and the management API already export (node, device, cluster and pool phases and statuses, SMART and performance verdicts, device latency, control plane and CSI readiness, RPO, failing backups), and fencing gauges for two-node arbitration and StorageFenceRemediation. See `docs/runbooks/state-alerts.md`. They go to the Alertmanager the install runs beside Prometheus (`docs/runbooks/alerting.md`), which delivers nowhere until a receiver is configured | operator |

Phase 1 is useful without phase 2. It covers the node and device entries the
audit ranked highest (I/O errors, fence loops, RPC timeouts). Phase 0 must
ship before phase 1 is enabled. Until then the bridge can run in a degraded
mode that maps only `node_id` entries, but that is not proposed as a release
state.

## 14. Open Questions

1. **The `code` field.** Should it be the helper function's name or a new
   enumerated constant? Constants are stabler; function names are free. This
   design asks for a constant per helper, defined beside `EVENT_*` in
   `events_controller.py`.
2. **Retention.** Should the event TTL (`--event-ttl` on the API server,
   default 1 h) be documented as a deployment recommendation for clusters that
   want a longer window on objects? The log remains the long-term record
   either way.
3. **Supercluster members.** For a supercluster, should member-cluster entries
   also be summarized on the supercluster StorageCluster? Proposed: no in
   phase 1. The member clusters are StorageClusters of their own.
