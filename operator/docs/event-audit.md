# Event Audit: Kubernetes Events per CRD

**Status:** Review, no code changed
**Date:** 2026-12-03
**Scope:** `operator/` at `f249e44aa` (main). This covers every controller that
records a Kubernetes event, and the control plane's own event log.

The old synchronous replication was removed after this review: StretchedCluster,
the stretched blocks on StorageCluster, StorageNode, and ClusterDeploymentConfig,
the site link, the sync forced promotion, and the Ramen VRG follower. The
findings about them no longer apply.

The goal is that all relevant event information is on the operator object it
concerns. The more precisely an event and its details point at the problem,
the better. This document lists, per CRD, what is silent today, what is
inconsistent, and the event that should exist instead.

---

## 1. Summary

The operator records events at **452 call sites** with **297 distinct
reasons**: 220 Warning and 206 Normal (the rest pass the type through
wrappers). The coverage is uneven, and what users miss most is not a missing
reason but missing *paths*:

1. **The control plane's event log never reaches a CR.** It records node,
   device and cluster status changes, capacity, `DISTR_IO_ERROR`, `FENCE_LOOP`,
   `LUN_TAKEOVER` and `REPLICATION_STALLED`. The control plane serves it at
   `GET /api/v2/clusters/{id}/logs`, which can also be watched over SSE. The
   operator never reads it, so none of it appears on a StorageNode,
   StorageDevice or StorageCluster. See §3.
2. **Fencing is silent.** StorageFenceRemediation emits nothing, including when
   it applies the out-of-service taint that force-detaches volumes.
   Two-node arbitration emits nothing on the StorageCluster when it fences a
   node.
3. **Phase changes for the worse are silent on StorageNode, StorageCluster and
   StoragePool.** A node emits only when it *enters* Online. Going Offline,
   Degraded or Failed produces no event. A cluster going Degraded, Suspended or
   read-only produces no event.
4. **Errors from the control-plane API that the controller will retry are only
   logged, in every reconciler.** Only a refusal that ends the operation gets
   an event. When the step deadline then fires, the event says "step X outlived
   its deadline" and drops the cause. A StorageNodeOps whose `ShutdownNode`
   keeps failing shows nothing until it times out.
5. **Apply and create errors returned to controller-runtime are not events.**
   This covers the CSI DaemonSet, the management API, the ObjectStore, NFS
   export assembly and S3 mount delivery. An admission or RBAC rejection of the
   CSI plugins, for example, is invisible on the object.
6. **Sync-replication leadership changes are only logged.** The one event that
   does exist (`SyncPeerSiteOffline`) fires *before* the forced promote it
   announces (`atlas-lib/switchover/switchover.go:122` vs `:125`). It is
   reported even when that promote fails, and it lands on every StorageCluster
   in the namespace.
7. **Some events go on objects nobody inspects.** Watchdog restarts are
   recorded on the pod they then delete. MDS failover goes on the Driver, not
   on the NFSExport whose mount hangs. Migrate and Relocate outcomes,
   including "pods lose the volume until restarted", never reach the PVC.
8. **The `action` field carries no information.** All but 4 call sites pass
   the reason as the action. `related` is almost never set.
9. **Reasons drift:**
   - Some reasons have two types (`TaskCanceled`, `BackupGone`,
     `ClusterNotReady`, `MigrationRetried`, `SubsystemSwapDeferred`,
     `WorkerDeclined`).
   - StretchedCluster and StorageSiteDeployment use phase names as reasons, and
     NFSExport builds one at runtime (`"MDSReady"+status`).
   - Some names describe something else (`HostUnreachable` for any provisioning
     failure, `FDBNotReady` for any control-plane readiness failure).
   - Some reasons are declared but never emitted (`StoreUnreachable`,
     `BackupPruned`, `BackupTargetMissing`, `OperationTargetFailed`).
   - One failure often emits two or three Warnings with the same text
     (`StepDeadlineExceeded` + `OperationFailed`).
10. **Noise and missing recoveries.** Many Warnings fire on every requeue, some
    with changing counters that defeat dedup. Few have a "recovered"
    counterpart.

### Priorities

| # | Change | Why first |
|---|--------|-----------|
| P0 | Bridge the control-plane event log onto CRs (§3) | Covers most of the node, device and cluster gaps at once |
| P0 | StorageFenceRemediation and two-node arbitration events | Force-detach and fencing with no trace |
| P0 | Edge-triggered phase events for StorageNode, StorageCluster, StoragePool | Data-path degradation is invisible |
| P0 | Fix the `SyncPeerSiteOffline` ordering and target | It reports a promotion that may not have happened |
| P1 | One shared "retrying" Warning in all Ops and step reconcilers, and keep the last cause in the deadline event | Stuck operations become diagnosable |
| P1 | `ApplyFailed` on Driver, ControlPlane, ObjectStore; assembly, grow and delivery failures on NFSExport and S3Bucket | Silent install and data-path failures |
| P1 | Data-path outcomes mirrored onto the PVC and NFSExport | Users look there first |
| P2 | The conventions in §2: action verbs, `related`, reason taxonomy, dedup, recoveries | Consistency |
| P2 | Deprecate or retire the v1alpha1 controllers instead of improving their events | Avoid work on code that is going away |

---

## 2. Proposed event conventions

These are the rules each finding below is measured against. They should go
into a shared helper (§2.7), so that each controller doesn't re-implement them.

### 2.1 Regarding and related
- **The regarding object is the object the user acts on or inspects.** For an
  operation, that is the Ops. For a status change, it is the CR whose status
  changed.
- **Set `related` whenever a second object is involved:** the target of an Ops,
  the device of a node event, the Pod a watchdog deleted, the PVC of a volume
  operation.
- **Mirror outcomes, never progress.** When an Ops changes another CR, emit
  Started, Succeeded and Failed on that CR as well, with the Ops as `related`.
  StorageNodeOps already does this; StorageClusterOps, StorageDeviceOps and
  PersistentVolumeOps (towards the PVC) don't.
- **Never put an event only on an object that is about to be deleted.**

### 2.2 Type
- **Warning:** something failed, is refused, is degraded, or needs a human.
- **Normal:** progress, success, recovery, or an expected wait.
- **One reason has one type.** Split a reason that today has two (see §1, item 9).

### 2.3 Reason
- **Reasons are CamelCase constants in the package's `events.go`.** No
  literals, no phase names, and nothing built at runtime.
- **Endings:**
  - `<Action>Failed` for a terminal failure;
  - `<Action>Refused` for a 4xx or a policy refusal;
  - `<Action>TimedOut` or `StepDeadlineExceeded` for a deadline;
  - `<Thing>Unreachable` for transport errors;
  - `Waiting<For…>` or `Awaiting<…>` (Normal) for expected waits;
  - `<Thing>Recovered` or `…Restored` (Normal) for recovery.
- **Ops kinds share one family:** `OperationQueued`, `OperationStarted`,
  `OperationSucceeded`, `OperationFailed`, `OperationAborted`, `AbortRefused`,
  `StepDeadlineExceeded`, `StepRetrying`. StorageDeviceOps
  (`DeviceOperation*`, `DeviceStepDeadlineGone`) and VolumeGroupSnapshotOps
  (`Restore*`) should join it.
- **One failure produces one Warning.** A deadline should emit
  `StepDeadlineExceeded` *or* `OperationFailed` carrying the deadline cause,
  not both.

### 2.4 Action
The events/v1 `action` field names the operation that was attempted, as a verb:
`Create`, `AddNode`, `Activate`, `Remove`, `Fence`, `Taint`, `Promote`,
`Demote`, `Move`, `Migrate`, `Restore`, `Backup`, `Apply`, `Assemble`,
`Deliver`, `SyncStatus`, and so on. It is never a copy of the reason and never
a phase. Today all but four sites copy the reason.

### 2.5 Message
The message is a single sentence that says:
- **what** happened, and in which step;
- **which backend objects** were involved: cluster, node, device, pool or lvol
  UUIDs, and PVC namespace/name;
- the **control-plane answer**: the HTTP status and the error detail, not only
  `err.Error()` of a wrapped transport error;
- for a wait: **what it waits on**, and until when;
- for a terminal or blocked state: **what the user can do**.

It must not contain values that change on every pass (counters, elapsed time,
timestamps), because these defeat the events API's deduplication. Put those in
status.

### 2.6 When to emit
- **Emit on transitions, not on every reconcile.** Gate on (reason, message)
  changing, as `VolumeGroupSnapshotOps.block` and the backup request `hold`
  already do. Keep the last-emitted key in status, not in memory, so an
  operator restart doesn't re-fire it (`DeviceNearlyFull` and pool
  `CapacityExhausted` keep it in memory today).
- **Pair every Warning state with a Normal recovery event.**
- **Emit after the status write succeeds.** Otherwise a failed write re-emits
  the event: VGROps `fail`, ReplicationSlot `:1074` and ReplicationOps
  `:342`/`:463` do this today.
- **Retryable errors:** emit one Warning per distinct error (`StepRetrying`,
  `ControlPlaneCallFailed`), not one per attempt.

### 2.7 Shared helper (proposal)
Today there are 15 per-controller wrappers that all pass action = reason. Replace
them with one package, `internal/events`, that provides:

```go
type Event struct {
    Type, Reason, Action string     // Action: a verb from §2.4
    Related              runtime.Object
    Message              string     // §2.5
}
// Emit records ev on obj once per (reason, message) transition; the last key
// lives in the object's status (a small LastEvent field or annotation).
func (r *Recorder) Emit(obj client.Object, ev Event)
// Retrying is the shared "a retryable control-plane call failed" Warning,
// carrying the call, HTTP status, detail and the deadline.
func (r *Recorder) Retrying(obj client.Object, call string, err error, deadline time.Time)
```

A unit test in `internal/controllers` should check the convention the same way
the existing convention tests do:
- no literal reasons;
- action is never equal to reason;
- no reason with two types.

---

## 3. The control-plane event log

The control plane writes an event log, `EventObj` in
`sbcli/simplyblock_core/models/events.py`. The API serves it at
`GET /api/v2/clusters/{id}/logs?watch=true` (SSE), and every entry carries:
- `event`;
- `level`;
- `domain` (cluster, storage, distr, jm, management);
- `node_id`;
- `storage_id` (device order);
- `vuid`;
- `message`;
- `status`.

The operator never reads it: there is no call to `/logs` anywhere in
`operator/`. The operator learns state by polling, so it sees *that* a node is
offline but not the control plane's account of *why*, and it misses events
that are not state at all (I/O errors, fence loops, LUN takeover, replication
stalls).

**Proposal:** add one leader-elected watcher per StorageCluster. It reuses the
SSE consumer from `design-sse-push-notifications.md` and maps each entry to a
CR, then records a Kubernetes event on it:

| Control-plane entry | Key | Regarding CR | Type |
|---|---|---|---|
| `STATUS_CHANGE`, domain cluster | cluster | StorageCluster | Warning for degraded, suspended or read-only; Normal for online |
| `STATUS_CHANGE`, node, `node_id` | node UUID | StorageNode | Warning for offline, unreachable or down; Normal for online |
| `STATUS_CHANGE`, device, `storage_id` | node + device order | StorageDevice (also mirrored to the node) | as above |
| `DISTR_IO_ERROR` | node, `storage_id` | StorageDevice / StorageNode | Warning |
| `FENCE_LOOP`, `LUN_TAKEOVER` | node | StorageNode; StorageFenceRemediation when one exists | Warning |
| `CAPACITY`, `LIMIT_REACHED` | cluster, pool or lvol | StorageCluster / StoragePool / NFSExport or S3Bucket of the lvol | Warning |
| `REPLICATION_STALLED`, `sync_replication_status` | lvol | the replication CR of the volume, and the PVC | Warning |
| `OBJ_CREATED`, `OBJ_DELETED` | node, device, pool | the matching CR | Normal |
| `TWO_NODE_*` (arbitration API) | cluster | StorageCluster | Warning |
| domain `management` | management node | ControlPlane | Warning or Normal |

Rules for the bridge:
- **Reason:** `ControlPlane` followed by the CamelCase event name (for example
  `ControlPlaneStatusChange` or `ControlPlaneFenceLoop`), so the source is
  visible.
- **Action:** the control-plane domain.
- **Message:** the control-plane message, followed by the entry's IDs and
  `caused_by`.
- **Level:** Info and Debug entries are dropped unless they are a
  `STATUS_CHANGE`.
- **Entries with no matching CR go on the StorageCluster,** so nothing is lost.
- **The SSE resume token is kept in StorageCluster status,** so a restart
  neither replays nor skips entries.

**Two backend gaps found along the way:**
- The backup stream DTO has no error field, so `BackupFailed` can't carry the
  control plane's cause.
- The site link drops the peer's `RefreshNode` message (`sitelink.go:205-211`).

---

## 4. Findings per CRD

Each section lists **Gaps** (paths that are silent today, with the proposed
event in the form `Type / Reason / action / message`) and **Inconsistencies**.
`file:line` references are relative to `operator/`, or to `atlas-lib/` where
noted, and were read at `f249e44aa`.

CRDs whose controllers emit no events at all:
- StorageFenceRemediation;
- two-node arbitration (on StorageCluster);
- the node latency controller;
- Task;
- ReplicationPair;
- ReplicationPolicy;
- PVC replication.

### 4.1 Cluster topology

#### StorageFenceRemediation

**Controller:** `internal/controllers/twonode/remediation_controller.go`.
**Events today: none.** This is the highest-impact CRD in the review, because
its job is to force-detach volumes.

**Gaps**
1. **Applying the out-of-service taint is only logged** (`:120-131`). The taint
   force-detaches volumes. Add Warning `OutOfServiceTainted / Taint`:
   `"worker %s tainted %s (fence epoch %d); volumes on it are force-detached"`,
   with the StorageNode as `related`.
2. **The Blocked phase is silent** (`:113-116`). Volumes of another CSI driver
   are attached, and only the user can resolve it. Add Warning
   `RemediationBlocked / Taint`: `"volumes of other CSI drivers attached: %s; set
   spec.allowForeignVolumes or detach them"`.
3. **Pending is silent.** This covers a missing node (`:91-92`) and a node not
   confirmed fenced (`:105-106`).
4. **Taint removal is only logged** (`:209`), and an already-tainted node is
   adopted silently (`:97-98`).
5. **Belongs here from the control-plane log:** `FENCE_LOOP` and `LUN_TAKEOVER`.

#### StorageCluster

**Controllers:**
- `internal/controllers/cluster/` (`storagecluster_controller.go`, `stretched.go`,
  `serviceclasses.go`, `workloadnames.go`, `supercluster_controller.go`)
- `node/remote_controller.go`, `node/workload_controller.go`
- `controller/volumerebalancer_controller.go`, `placement/service.go`
- `twonode/arbitration_controller.go` (no events)

**Events today:** about 45 sites, covering:
- creation and adoption;
- backup configuration;
- service classes;
- tasks;
- stretched-site records and the site link;
- the rebalancer (`VolumeRebalancing*`, `DataRealignment*`);
- supercluster membership and capacity.

**Gaps**
1. **Two-node arbitration and fencing are silent**
   (`twonode/arbitration_controller.go:115-204`). Fenced-node taints
   (`applyTaints`, `:179`), the `StorageFenced` condition and the epoch change
   (`:192`) go into status only. An unreadable arbitration record is a
   `log.Info` (`:157`), and so are host-fence release refusals
   (`hostfence.go:120,124`). Add Warning `NodeFenced / Fence`: `"arbiter epoch %d
   fenced storage node %s (worker %s); taint %s applied"`. Pair it with Normal
   `NodeUnfenced`.
2. **Phase changes are silent** (`storagecluster_controller.go:844`). Moving
   from Online to Degraded, Unavailable or Suspended produces no event.
   `read_only` is folded into Degraded, or into Rebalancing
   (`phaseFor`, `:1747-1754`), which hides a read-only data path. Add an
   edge-triggered `ClusterDegraded`, `ClusterReadOnly`, `ClusterSuspended` and
   `ClusterRecovered`, action `SyncStatus`, carrying the control-plane status
   and the maximum fault tolerance. This is where control-plane `STATUS_CHANGE`
   for the cluster domain belongs.
3. **A failed control-plane read leaves a stale phase.** It is only logged
   (`:818-821`), and the status can still say Online. Add an edge-triggered
   Warning `ControlPlaneUnreachable`, and `ControlPlaneReachable` when it
   clears.
4. **Failed writes of the CSI credentials are only logged or noted**
   (steady state `:799-802`, creation `:704-710`). The CSI driver can't
   authenticate. Add Warning `CSICredentialsNotWritten`.
5. **A failed creation is silent.** The cluster goes to Unavailable through
   `reportUnavailable` (`:1583`), which emits nothing. This covers an
   unresumable creation (`:321`), a step past its deadline (`:355`) and an
   unknown step (`:397`). Reuse `ClusterCreationFailed`, which `:497` already
   uses, and include the last note.
6. **A successful creation is only logged** (`persist`, `:735-741`). Adoption
   gets an event. Add Normal `ClusterCreated`, carrying the backend UUID and
   NQN.
7. **A blocked teardown is only logged** (`:1074-1083`), and the finalizer then
   holds forever. Add Warning `ClusterDeletionFailed`.
8. **StorageClusterOps outcomes never reach the cluster.** Activate, Shutdown,
   RollingRestart and GrowDevices report only on the Ops. StorageNodeOps mirrors
   its events onto the node, but cluster Ops don't. Mirror them, with the Ops as
   `related`.
9. **There are no capacity events for a plain cluster.** Thresholds are pushed
   to the control plane (`:1138-1141`), but only superclusters raise events
   about capacity. The control-plane `CAPACITY` and `LIMIT_REACHED` events
   belong here.
10. **Several stretched-cluster failures are only logged:**
    - `SetLeaderSite` (`stretched.go:209-212`);
    - the stretched-status read (`storagecluster_controller.go:826-829`).
11. **Rebalancer refusals and skips are silent.** An invalid rebalancing
    configuration is a spec rejection with no event
    (`volumerebalancer_controller.go:146`). "Offline nodes; skipping cycle"
    (`:177`) and "only pinned volumes" (`:208`) are `log.Info`.

**Inconsistencies**
1. **`FDBNotReady` fires for any control-plane readiness failure**
   (`storagecluster_controller.go:364`, `stretched.go:47`). Rename it
   `ControlPlaneNotReady`.
2. **`BackupCredentialsError` (with action `InvalidConfig`) at `:697` reports an
   adopted cluster whose secret is unknown.** That has nothing to do with
   backups. Rename it `ClusterSecretUnknown`.
3. **`TaskCanceled` has two types.** It is a Warning here (`:991`) and a Normal
   on StorageClusterOps (`actions.go:284`).
4. **`SiteRecordChanged` (`stretched.go:327`) is used for both "site lost"
   (Warning) and "cleared" (Normal).**
5. **Rebalancer reasons are string literals**
   (`volumerebalancer_controller.go:267-527`). They don't use `related` even
   though the VolumeMigration is known. `VolumeRebalancingDeferred` (`:267`) puts
   a changing count in its message.
6. **`recordBackupConfig` (`:1262-1284`) runs on every sync,** and
   `BackupConfigured` can repeat every pass. Unverified: it depends on how the
   control plane answers a re-post.

#### StorageClusterOps

**Events today:** 17 sites:
- the `Operation*` family and `StepDeadlineExceeded`;
- `RoleLost`, `AbortRefused`, `ActivationRetried`;
- `FailureDomainNotReady`, `StripeNodesNotReady`, `PeerNodeNotOnline`;
- `NodeSkipped`, `NodeRestarted`;
- `DeviceShrunk`, `DevicesGrown`, `DevicesNotGrown`.

**Gaps**
1. **Control-plane refusals of Activate, Expand, Shutdown and Start
   (`actions.go:106-150`) are not events.** They take the generic path
   (`storageclusterops_controller.go:377-379`): logged, noted, and retried until
   the deadline. The user then sees only "Step X outlived its deadline". Add an
   edge-triggered Warning `ControlPlaneRefused`, carrying the HTTP status and the
   detail, and make a 4xx terminal, as `remove.go` does.
2. **Rolling-restart `ShutdownNode` and `RestartNode` failures are only logged**
   (`rollingrestart.go:263-266`, `375-378`).
3. **Progress is silent.** Entering a step (`:410`) and the call being accepted
   (`actions.go:166`) produce no event.
4. **`NodeRestarted` and `NodeSkipped` stay on the Ops**
   (`rollingrestart.go:424-431`). They don't set the StorageNode as `related`.

**Inconsistencies**
1. **A deadline produces two Warnings with the same text:**
   `StepDeadlineExceeded` (`:332`) and then `OperationFailed` (`:504`). Losing
   the role produces `RoleLost` and then `OperationFailed`, and the status
   message starts with the text `"RoleLost: "` (`:309-314`).
2. **Some readiness waits repeat on every poll with no "resumed" event.**
   `PeerNodeNotOnline`, `FailureDomainNotReady` and `StripeNodesNotReady` fire
   each poll.

#### StorageNode

**Events today:** about 17 sites, plus everything mirrored from StorageNodeOps.

**Gaps**
1. **Leaving Online is silent. This is the biggest data-path gap.** The node
   emits only on *entering* Online (`storagenode_controller.go:1104-1106`). The
   moves to Offline, Degraded (devices down), Failed (unreachable), Removing and
   Removed (`phaseOf`, `:1200-1222`) emit nothing. Add edge-triggered Warnings
   `NodeOffline`, `NodeDegraded` and `NodeFailed`, and Normals `NodeRemoving`
   and `NodeRemoved`, action `SyncStatus`: `"node %s (worker %s) is %s: control
   plane status %q, devices %d/%d online, health %t"`. This is where the
   control-plane node `STATUS_CHANGE`, `FENCE_LOOP`, `LUN_TAKEOVER`,
   `DISTR_IO_ERROR` and JM events belong.
2. **A node that disappears from the control plane is reset silently.** It goes
   back to Pending with its UUID wiped (`:1067-1075`). Add Warning
   `BackendNodeMissing`.
3. **A failed control-plane read is swallowed** (`:1059-1061`). It returns nil,
   with no log and no event.
4. **A refused `add_node` is only logged** (`postNode`, `:821-825`). This is
   the main provisioning failure. Add Warning `NodeAddFailed / AddNode`,
   carrying the HTTP status and the detail. Also add Normal `NodeAddRequested`
   with the task ID when the add is accepted (`:826`).
5. **Operations the node raises itself are not announced.** A cordon raises a
   HostMaintenance window (`:1305`), and deletion raises a Remove (`:1397`).
   Calling a window off on uncordon (`:1350-1353`) is silent too.
6. **The wait on deletion is silent** (`:1420-1421`, `:1392-1395`).

**Inconsistencies**
1. **`fail()` (`:1856`) always uses the reason `HostUnreachable`.** That includes
   "provisioning cannot be resumed" (`:365`) and a step deadline (`:432`). Use
   `ProvisioningFailed`, and keep `HostUnreachable` for the host check (`:583`).
2. **The teardown `OperationFailed` (`:1427`) repeats every `nodeRetry`.** It
   duplicates the mirrored event from the Ops, and doesn't name the Ops.
3. **`AwaitingSlot` (`:718`, `:755`) is ordinary queueing but is a Warning**
   (through `blocked`). Its `%d of %d` counts defeat dedup.
4. **`ClusterNotReady` has different types on different kinds.** It is Normal
   here (`:352`), a Warning on StorageNodeOps (`storagenodeops_controller.go:309`)
   and Normal on StoragePool.
5. **Mirrored Ops events (`storagenodeops_controller.go:1123`) pass
   `related=nil`.** The device controller does set `related`
   (`storagedevice_controller.go:289`).

#### StorageNodeOps

**Gaps**
1. **Retryable control-plane errors are never events** (`:398-400`). This
   covers the fencing and data-path calls: removal `ShutdownNode` and
   `RemoveNode` (`remove.go:353`, `:958`), and maintenance `ShutdownNode` and
   `RestartNode` (`hostmaintenance.go:329-331`, `499-501`). The user sees only
   the eventual `StepDeadlineExceeded`. Add an edge-triggered Warning
   `ControlPlaneCallFailed`.
2. **A failed migration create is only logged, and the loop moves on**
   (`remove.go:795-797`). A volume left on the node is silent. Add Warning
   `MigrationNotCreated`, naming the volume, the PV and the target node.
3. **The first migrations are not announced.** Only retries are
   (`remove.go:799-803`). Steps advance silently (`enterStep`, `:421-433`).

**Inconsistencies**
1. **`MigrationRetried` has two types.** It is a Warning at `remove.go:800`,
   with an attempt counter in the message, and a Normal at `:1165`.
2. **A deadline produces both `StepDeadlineExceeded` (`:378`) and
   `OperationFailed` (`:560`).** Both are mirrored onto the node, so that is
   four Warnings for one failure.

#### StorageDevice

**Events today:** 14 sites: phase events (`DeviceFailed`, `DeviceDegraded`,
`DeviceOnline`, …), SMART and performance events, and `DeviceNearlyFull`.

**Gaps**
1. **Device failure doesn't reach the StorageNode** (`storagedevice_controller.go:308,314`),
   and the node's own Degraded is silent too. Mirror the failure onto the node,
   with the device as `related`.
2. **The Removed phase is not announced** (`announcePhase`, `:304-327`). It is
   reported only when the object is deleted.
3. **`DeviceHealthCheckFailed` (`health_monitor.go:492`) and `DeviceNearlyFull`
   (`collector.go:290`) have no recovery event.** The first repeats on every
   check with the error text. The second keeps its dedup state in memory, so it
   fires again after an operator restart.
4. **Control-plane device events are not mirrored.** Device `STATUS_CHANGE`,
   `DISTR_IO_ERROR` (keyed by `storage_id`) and device `CAPACITY` belong here.

**Inconsistencies**
1. **Phase messages (`:308-324`) are only `sd.Status.Message`.** They carry no
   device UUID, node UUID, PCIe address or serial, though `Status.Hardware`
   holds them.
2. **`DeviceStateUnknown` (`:317`) is a Normal.** It means the node can't be
   reached, so it should be a Warning.

#### StorageDeviceOps

1. **Gap: non-refusal step errors are returned raw** (`:236-242`). They produce
   no event, no status and no log context.
2. **Gap: waiting for the lock is silent** (`:167-170`). The other Ops kinds
   emit `OperationQueued` here.
3. **Gap: events aren't mirrored onto the StorageDevice or the StorageNode**
   (`event`, `:921-928`).
4. **Inconsistency: the reasons use a `Device` prefix**
   (`DeviceStepDeadlineGone`, `DeviceAbortRefused`, `DeviceOperation*`), where
   every other Ops kind uses `StepDeadlineExceeded`, `AbortRefused` and
   `Operation*`. The kind already scopes the reason.
5. **Inconsistency: a deadline emits twice.** It produces
   `DeviceStepDeadlineGone` and then `DeviceOperationFailed` with the same text
   (`:231` → `:837`).

#### StoragePool and StoragePoolOps

**Gaps**
1. **A limits update the control plane refuses is only logged**
   (`storagepool_controller.go:281-284`), and so is a successful one (`:803`).
   The user edits `spec.limits` and nothing appears. Add Warning
   `LimitsRefused` and Normal `LimitsApplied / UpdateLimits`.
2. **Failed allowed-hosts and node-label syncs are only logged** (`:287-293`).
   These control placement and access.
3. **A failed pool read leaves the phase stale at Ready** (`:738-741`).
4. **Smaller silent paths:**
   - losing every allowed node, which moves the pool from Ready to Pending
     (`:753-756`);
   - adopting an existing backend pool (`:393`);
   - `CapacityExhausted` (`collector.go:233`), which has no recovery event.
5. **StoragePoolOps: a missing target pool fails with no event** (`:89-91`).
   `finish` emits only on Succeeded.

**Inconsistencies**
1. **`PoolCreationFailed` drops the error on a transport failure**
   (`:416-418`), so it reads "(status 0): ".
2. **`PoolDeletionFailed` (`deletion.go:95`) has no pool UUID.**
   `VolumesStillBound` (`:141`) names only the first bound volume, and its
   message includes the count.
3. **StoragePoolOps declares `StepDeadlineExceeded` and `OperationTargetFailed`
   (`events.go:81-82`) but never emits them.** Its `Rebalance` action is
   admitted and then always fails as "not implemented" (`:170-172`). That should
   be refused at admission.

#### StretchedCluster and StorageSiteDeployment

Each has one emitter (`stretchedcluster_controller.go:354`,
`storagesitedeployment_controller.go:506`). Both use the **phase name as the
reason and as the action**. Both emit only on a phase change.

1. **A new cause inside the same phase is silent.** For example, Degraded
   because of the site record versus Degraded because the hub is unreachable
   (`stretchedcluster_controller.go:318-325`). StorageSiteDeployment has six
   causes under `Failed` (`:307-399`): ManifestWork not applied, draft
   unreadable, sizing or approval refused, draft failed, and cluster
   Unavailable.
2. **A regression (Ready→LeaderCreating, or Online→Deploying when a site's
   cluster drops) is emitted as a Normal.**
3. **Errors are only logged or returned raw:** a failed follower credential
   read (`:122-125`), and ManifestWork and view errors (`:128-131`, `:304`,
   `:368`, `:384`).
4. **Proposal: fixed reasons.** `SiteFailed`, `SiteDegraded`, `SiteRecovered`,
   `LeaderCreated`, `FollowerJoined` and `SiteClusterNotOnline`, with the cause
   and the lost site in the message.

### 4.2 Platform and deployment

Two helper packages emit events onto these CRDs without calling `Eventf`
directly:
- `internal/mdsstate/coordinator.go`: `MDSStateUnavailable`, `MDSHostNotAllowed`
  and `MDSScaleHeld`.
- `internal/mdsfailover/failover.go`: seven `MDS*` takeover reasons, as string
  literals.

#### NFSExport (data path)

**Events today:** about 25 sites, including two from `mdsfailover`.

**Gaps**
1. **Assembly failures are silent** (`nfsexport_controller.go:328`).
   `CreateExport` errors (nvme connect, mount, xfs) go to backoff only. The
   export later degrades with "assembly timed out" (`:318`), and the real error
   is lost. Add Warning `ExportAssemblyFailed / Assemble`, naming the volume and
   the MDS pod, with the error. Carry the last error into `ExportDegraded`.
2. **Grow and re-assembly failures are silent:** grow at `:375` and
   re-assembly after an MDS restart at `nfsexport_resync.go:98`. A successful
   grow has no event either. Add `ExportGrowFailed`, and `ExportGrown` with the
   new size.
3. **A starting MDS failover is invisible on the export.** `MDSFailoverHeld`
   (`failover.go:169`), `MDSStandbyMissing` (`:182`, `:213`) and `MDSFenced`
   (`:343`) go to the Driver only. A user whose pNFS mount hangs sees nothing on
   the export until `MDSPromoted`. Send these to the exports too, with the MDS
   pod as `related`.
4. **The watchdog's recreate event goes on the pod it is about to delete.**
   `MDSPodStuck` (`driver/mds_watchdog.go:184`) says "every pNFS client
   stalls", but it lands on the Pod, which is deleted at `:188`. Emit it on
   every bound export, with the pod as `related`.
5. **A blocked teardown is silent** (`:499`). A failed `DeleteExport` holds the
   finalizer with no event.
6. **A crash-looping MDS guest leaves the export Pending with status only**
   (`nfsexport_mds.go:140-143`).
7. **`MDSHostNotAllowed` names a volume but lands on the Driver**
   (`mdsstate/coordinator.go:178`). It belongs on that volume's export.

**Inconsistencies**
1. **The reason is built at runtime:** `"MDSReady"+string(status)` (`:454`).
2. **Duplicate Warnings:**
   - `AssembleTimeout` (`:316`) is followed by `ExportDegraded` (`:629`).
   - `MDSUnhealthy` (`:410`) duplicates `MDSReadyFalse`.
3. **Re-emitted on every requeue:**
   - `MDSUnhealthy` (with a changing error);
   - `NoMetadataServer` (`:232`);
   - `NoAllowedClients` (`:267`);
   - the `wait.reason` in `refreshMDS` (`nfsexport_mds.go:270`);
   - `PhaseUnrecognized` (`:195`, on backoff).
4. **`MDSUpdated` is emitted on both the export and the Driver** for the same
   StatefulSet update.
5. **Degraded is terminal (`:612-614`), but no event tells the user what to do.**

#### SimplyblockDriver

**Gaps**
1. **Apply failures are silent**
   (`simplyblockdriver_controller.go:241-249`, `:258`, `:184`). This covers the
   CSI DaemonSet, StatefulSet, RBAC, CSIDriver, the prunes, the MDS proxy and
   remote clusters. A webhook or RBAC rejection of the CSI plugins is
   invisible. Add Warning `ApplyFailed / Apply`, naming the object and the error.
2. **Degraded doesn't say which workers lack a ready node plugin.** The message
   is only "%d of %d node plugins are ready", and those workers are the ones
   that can't attach volumes.
3. **The Installing phase has no event,** including when the CSIDriver is not
   registered.
4. **The coordinator Warnings have no recovery event,** and they repeat every
   30 s (`mdsstate/coordinator.go:100,112,134,178`).

**Inconsistencies**
1. **`NoImage` has two meanings.** It covers both an unresolvable driver image
   (`:236`) and an MDS-proxy build error (`mds_proxy.go:294`).
2. **`ListenerPortsUnknown` (`mds_proxy.go:120`) fires every resync** and
   duplicates `RemoteClusterUnreachable`.
3. **Several events repeat every resync:** `AdoptionRefused` (`:202`),
   `NoImage` (`:236`), `MDSResourcesInvalid` (`:341`) and `MDSFailoverHeld`.

#### ControlPlane

**Events today:** about 19 sites.

**Gaps**
1. **The FoundationDB anti-affinity fallback is silent**
   (`fdb_placement.go:95-101`, from #1033). `decideFDBSpread` falls back from
   required to preferred anti-affinity when there are too few eligible workers
   or pods already share a worker. That leaves the condition behind the
   2026-11-18 drain outage in place, and nothing says so. Add Warning
   `FoundationDBSpreadRelaxed / PlaceFoundationDB`: `"%s processes cannot be
   kept on separate workers (%d eligible, %d needed, stacked=%v); losing one
   host can take %d of them"`. Emit it once, on the change.
2. **Loss of FoundationDB replication is silent in steady state.**
   `components.go:170-184` folds only `available` into the FDB component and
   ignores `fullReplication` (`foundationdb.go:691`). A database that has lost
   a replica stays Available. Add Warning `FoundationDBNotFullyReplicated`, and
   Normal `FoundationDBFullyReplicated` when it recovers.
3. **Apply and observe failures are only returned** (`:316-318`, `:400-402`,
   `:414-416`, `:698-701`). If admission rejects the management API Deployment,
   nothing shows it. Add Warning `ApplyFailed`, using the step name as the action.
4. **The web API watchdog's event goes on the pod it deletes**
   (`webapiwatchdog.go:199`, deleted at `:203`). Emit it on the ControlPlane,
   with the pod as `related`.
5. **Prerequisite installs and their failures are silent**
   (`prerequisites.go:91-95`). A spec that names no source (`:192-195`) and a
   reset to the first step (`:281`) are silent too.
6. **An Upgrade Ops patches `spec.source.local.image` without an event on the
   ControlPlane** (`controlplaneops_controller.go:607-609`).

**Inconsistencies**
1. **`ControlPlaneDegraded` repeats every 30 s.** When `localAccess` fails
   (`:407-411`), `announce(Degraded)` runs without writing the status, so the
   phase never becomes Degraded. `announce` gates on that phase (`:638`), so it
   emits again every 30 s.
2. **Events that repeat every pass without gating:**
   - `DuplicateControlPlane` (`:154`);
   - `EndpointUnreachable` and `CredentialsError` (`:213`; the message is only
     `err.Error()`);
   - `PrerequisiteMissing` (`:247`);
   - `StepDeadlineExceeded` (`:296`, every 15 s after the deadline);
   - `AwaitingDependency` (`:320`);
   - `ClustersStillPresent` (`:679`, a count with no names).
3. **`PrerequisiteMissing` is a Warning for an ordinary wait** (installing,
   or waiting for the issuer).
4. **Probe messages lack the endpoint URL.** `ControlPlaneDegraded` names only
   the worst component, and a change of component within Degraded is silent.

#### ControlPlaneOps (including HostMaintenance windows)

**Events today:** about 34 sites.

**Gaps**
1. **A missing ControlPlane fails the Ops silently**
   (`controlplaneops_controller.go:103-104`). `finish` emits only on Succeeded
   (`:1015-1017`).
2. **A refused abort is silent** (`:869-871`). The user's `spec.abort` is ignored
   with no event.
3. **Held steps (preflight, await, verify, awaitBackup) only write
   `status.message`** (`:287-288`). The deadline failure (`:270`) then drops
   what was awaited.
4. **Smaller silent paths:**
   - transient errors (`:284-286`);
   - a scoped Restart of a component that doesn't exist (`:553-556`);
   - a sentinel Job that can't be placed (`hostmaintenance.go:159-161`).
5. **Nothing lands on the worker Node.** `EvictionHeld`
   (`hostmaintenance.go:473`) should set the Node as `related`, or be mirrored
   onto it. An admin whose `kubectl drain` is refused sees nothing there.

**Inconsistencies**
1. **Only coordinator failures attach the `fdbcli` output**
   (`hostmaintenance_database.go:154`). `MaintenanceModeNotSet` (`:60`),
   `ProcessesNotHandedOff` (`:260`), `ProcessesLeftExcluded` (`:294`) and
   `MaintenanceModeLeft` (`:422`, `:451`) cite only the Job name.
2. **Failure reasons use six different endings:** `NotSet`, `NotMoved`,
   `NotHandedOff`, `LeftExcluded`, `Left` and `MarkersLeft`. `MaintenanceModeLeft`
   reads like a success.
3. **These repeat every retry:** `OperationQueued` (`:154`), `MoveQueued`
   (`:307`) and `OperationsInFlight` (`:439`).

#### ClusterDeploymentConfig

**Gaps**
1. **Step errors are only logged** (`clusterdeploymentconfig_controller.go:279-282`).
   This covers failed StorageCluster and StorageNode creates, and the
   activation Ops create (`expansion.go:298-300`).
2. **`fail()` never emits** (`:546-550`). An unresumable deployment (`:210`) and
   a `nextStep` error (`:306`) fail silently. Add Warning `ExpansionFailed`.
3. **The activation outcome isn't followed.** After `ActivationRequested` the
   document ends Expanded. A failed activation, which is on the owned
   StorageClusterOps, never reaches it (`expansion.go:307`). Watch the owned Ops,
   and mirror its failure with the Ops as `related`.
4. **Waiting is silent:**
   - AwaitingCluster (`expansion.go:545-560`), where a refused cluster create
     shows nothing;
   - the late activation path (`:532-543`);
   - approval itself (`:569`).

**Inconsistencies**
1. **Success is reported as `NodesCreated`** (`:477`), and the late path emits
   it again although no nodes were created. Use `Expanded`.
2. **`AwaitingNodes` (`expansion.go:274`, `:612`) repeats every retry.** It
   doesn't set the StorageNode as `related` and doesn't say why the node is
   waiting. `ControlPlaneNotReady` (`:186`) also repeats every retry.
3. **`StretchedRoleCarried` (`:711`) is a literal outside `events.go`.** It
   patches the StorageCluster without an event on the cluster.

#### OperatorOps (discovery)

1. **Gap: a failed probe loses its cause** (`operatorops_controller.go:576`).
   `"the probe on %s failed"` gives no Job name and no pod failure reason
   (eviction, image pull, OOM).
2. **Gap: a probing timeout doesn't name the workers that never reported**
   (`:567`, `operatorops_graphs.go:128`).
3. **Gap: transient errors such as a forbidden Job create are silent** (`:268`).
4. **Inconsistency: one failure produces two or three events with the same
   text.** Refusals are emitted as `OperationFailed` (`:539`, `:563`, `:638`,
   `:650`, `:665`), then `fail()` emits `OperationFailed` again (`:985`), and the
   write path adds `ConfigRefused`. Give refusals their own reasons.
5. **Inconsistency: the action is the step state** (`:1050`, Inspecting or
   Probing), not a verb.
6. **Inconsistency: `ReportUnreadable` (`:911`) is `err.Error()` only.** It
   gives no ConfigMap name and repeats on every pass.

#### Bootstrap (events on the chart ConfigMap)

1. **A server-side apply with force ownership rewrites ControlPlane and Driver
   specs on a chart upgrade with no event on those objects** (`bootstrap.go:249-256`).
   Add Normal `AppliedFromChart` on the target, with the ConfigMap as `related`.
2. **Admission rejections of an existing target go on the ConfigMap only**
   (`:163`).
3. **`BootstrapApplyFailed` is a Warning on every retry during a fresh install**
   ("not served yet", `:252-253`). That is an expected wait.

#### ObjectStore and S3Bucket

**Gaps**
1. **ObjectStore: apply failures are silent and retried forever**
   (`objectstore_controller.go:179-181`, `:204-206`, `:262-264`). An example is
   cert-manager kinds not being served.
2. **ObjectStore: the Pending→Provisioning change and the provisioning waits are
   silent.** The timeout messages (`:609-616`) omit the Deployment's or the
   Certificate's own reason (ImagePullBackOff, Unschedulable, an issuer error).
3. **S3Bucket: mount delivery failures are silent**
   (`s3bucket_delivery.go:196`, `:204`). A Ready bucket that isn't mounted on a
   gateway node is invisible. Add Warning `MountDeliveryFailed / Deliver`, naming
   the node, the bucket and the volume, and add an event for recovery.
4. **S3Bucket: an NFSExport that vanished, the wait on the export, and failed
   withdraws on delete are all silent** (`:152-158`, `:270-283`, `:549`).

**Inconsistencies**
1. **ObjectStore uses two reasons for the same condition:**
   `DeploymentUnavailable` (`:300`) and `DeploymentNotAvailable` (`:610`).
2. **ObjectStore misattributes Deployment errors to `CertificateNotReady`**
   (`:609`).
3. **S3Bucket emits `ObjectStoreNotFound` twice with different texts**
   (`:260`, `:361`).
4. **These repeat every pass:** `PersistentVolumeClaimNotBound` (a Warning for a
   normal wait) and `CapacityExpansionRefused`.
5. **Degraded is terminal on both, with no event giving the remedy.**

#### Task (v1alpha1)

Task is still registered (`cmd/main.go:964-970`) and emits no events. An
unresolved cluster, a 404 and API or parse errors are only logged
(`simplyblocktask_controller.go:108-156`).

### 4.3 Volumes and data protection

#### PersistentVolumeOps (Migrate, Relocate, JoinConsistencyGroup)

**Controllers:** `internal/controllers/volume/` (`persistentvolumeops_controller.go`,
`steps.go`, `jobs.go`, `relocate.go`, `pin.go`, `subject.go`, `join*.go`).
The kind is cluster-scoped, so its events land in `default`.

**Events today:** about 45 sites. The shared `Operation*` family, plus
step-specific reasons (`TargetNodeNotReady`, `MigrationCreated`,
`WaitingForConsumer`, `CutoverWithoutPaths`, `ConsistencyGroup*`,
`SubsystemSwap*`, …). The join paths also emit on the PVC (`claimEvent`).

**Gaps**
1. **Host I/O left suspended is only logged.** `resumeEveryHost`
   (`join_swap.go:796`) logs "a host could not be resumed; its watchdog resumes
   it". The application's I/O stays held until the watchdog fires. Add Warning
   `HostIOResumeFailed / ResumeIO` on the Ops and the PVC: `"Host %s could not be
   resumed on %s (%v); its I/O stays held until the watchdog deadline %s"`.
2. **A subsystem move that can't be settled is retried forever with only a
   status note.** This happens in `failJoin` (`join.go:898-912`), `beginRollback`
   (`join_swap.go:725-728`, `759-761`), and in JoinCommitting past its deadline
   (`join.go:252-256`). Add Warning `SubsystemMoveUnsettled /
   CommitMove|RollbackMove`, naming the move, the group UUID and the target NQN,
   with the control-plane error. Emit it once per distinct error.
3. **Retryable step errors are silent until the deadline**
   (`persistentvolumeops_controller.go:414-417`, `join.go:289-291`). This
   includes `ErrMigrationBlocked`, which the controller waits on deliberately
   (`steps.go:507`). The `StepDeadlineExceeded` that follows (387) drops the
   cause. The legacy VolumeMigration emitted `MigrationDeferred` here, so this
   is a regression. Add a Warning `StepRetrying`, and a Normal
   `MigrationDeferred` for the blocked case.
4. **Migrate and Relocate never report on the PVC.** `claimEvent` is used only on
   the join paths. These outcomes are on the Ops only:
   - `CutoverWithoutPaths` (`relocate.go:517`: "their pods lose the volume until
     restarted");
   - a validation failure (`jobs.go:288-303`);
   - `OperationFailed` and `OperationSucceeded`.

   Mirror them onto every affected claim, with the Ops as `related`.
5. **Some terminal failures are silent.** `finish()` (616-634) emits nothing,
   and the "cannot be resumed" failure (357-359, `join.go:232-234`) goes
   straight to it.
6. **A stuck abort, unwind or delete is only noted in status**
   (`unwind` 502, `withdraw` 542, `abandon` 556, `unwindJoin`, `abortChild`).
   Add Warning `AbortBlocked / Abort`.
7. **No event when the I/O suspend window opens** (`join_swap.go:450-458`).
   Add Normal `SubsystemSwapStarted`: `"Holding I/O on hosts %s until %s while
   namespaces move to %s"`.

**Inconsistencies**
1. **Reason constants used as message prefixes.** `relocate.go:766` and `800` put
   `ReasonCutoverWithoutPaths` and `ReasonHandleUnresolved` at the start of the
   message, while the event's reason is `OperationFailed`.
2. **`ClusterUnresolvable` covers unrelated refusals.** It is used for every
   `resolve` refusal at 276: not a CSI volume, a foreign driver, pNFS, a bad
   handle, an invalid target node. It is also not followed by `OperationFailed`.
   Split it into `VolumeNotMovable` and `TargetNodeInvalid`.
3. **`SubsystemSwapDeferred` has two meanings.** At `join.go:754` it is a Normal
   lock wait. At `join_swap.go:731` it is a Warning roll-forward. Rename the
   second `SubsystemSwapRolledForward`.
4. **`CleanupBlocked` has two meanings.** It is used both for a held delete and
   for a reap failure after cutover (`jobs.go:495`).
5. **These fire on every 15 s pass:** `OperationQueued`, `TargetNodeNotReady`
   (Warning), `WaitingForConsumer`, and `ConsistencyGroupPending` (on both the
   Ops and the PVC).
6. **Thin messages:**
   - `StepDeadlineExceeded` has no deadline and no last error.
   - A validation failure doesn't name the Job to run `kubectl logs` against.
   - `"the migration failed: %s"` (`steps.go:308`) has no migration ID.
   - `OperationSucceeded` names no migration or subsystem.

#### StorageBackupOps (single and group restore)

**Events today:** 14 sites. These use the `Operation*` family plus
`GroupRestoreStarted`, `GroupRestored`, `GroupRestoreFailed`, `PoolNotFound` and
`ClaimExists`.

**Gaps**
1. **Retryable step errors are silent** (`storagebackupops_controller.go:258-263`).
   This includes RestoreBackup and RestoreGroupBackup API errors, volume reads,
   and cluster resolution. The deadline event (248) loses the control-plane
   error.
2. **No start event for a single restore** (`restore_steps.go:300-306`); the
   group path has one. Add Normal `RestoreStarted / Restore`, naming the backup,
   the volume, the pool and the cluster.
3. **An abort because the StorageBackup is gone is silent**
   (`acquireLock` 595-597; `finish` emits nothing for Aborted).
4. **A blocked delete is only logged** (`teardown` 557-561), while
   PersistentVolumeOps emits `CleanupBlocked` for the same case.

**Inconsistencies**
1. **`OperationStarted` is wrong for a group restore.** Its message (299)
   says "acquired the lock on backup %s", but a group restore has no backupRef
   and holds no lock, so the message reads "lock on backup  and started".
2. **Success has three names across the band:** `OperationSucceeded`,
   `GroupRestored`, and `RestoreComplete` (VolumeGroupSnapshotOps).
3. **The success message (271) names only the claim:** no PV, no lvol, no
   backup ID.
4. **`OperationQueued` (604) fires every 15 s** while the lock is held.

#### StorageBackup (mirrored and on-demand)

**Events today:** 8 sites: `BackupDiscovered`, `BackupAvailable`, `BackupFailed`,
`BackupGone`, `BackupRequestBlocked`.

**Gaps**
1. **Reasons declared but never emitted:** `StoreUnreachable`, `BackupPruned`
   and `BackupTargetMissing` (`backup/events.go:79-97`). An unsynced backup
   stream holds silently (`storagebackup_controller.go:726-727`, 436-438), and a
   retention prune can't be told apart from a loss.
2. **On-demand request:**
   - Acceptance by the control plane is silent (`storagebackuprequest_controller.go:223-237`).
   - Retryable errors are silent (286-287).
   - The 5-minute wait for the stream is silent (146-149).

   Add Normal `BackupStarted`, carrying the backup ID, the lvol and the cluster.
3. **Failure messages (260, 671) lack identifiers.** They leave out the lvol,
   node, snapshot and cluster IDs, although the DTO carries them. The stream DTO
   has no error field, so the control plane's failure cause can't be shown at
   all (a backend gap).

**Inconsistencies**
1. **`BackupGone` has two types.** It is a Warning on the request (359) and a
   Normal on the cluster (738). The cluster variant fires on routine retention
   pruning, which is what `BackupPruned` was declared for.
2. **`BackupDiscovered` (451) fires on the StorageCluster for every scheduled
   backup.** It is noise there; it belongs on the policy.
3. **`BackupFailed` has two meanings.** It covers both a permanent spec refusal
   (183-192) and a control-plane failure. Add `BackupRequestRefused` for the
   first.

#### StorageGroupBackup

**Events today:** 3 sites: `GroupBackupAvailable`, `GroupBackupFailed`,
`BackupRequestBlocked`.

1. **Gap: progress is silent.** Taking a generation and creating the group backup
   (215-268) emit nothing. Add Normal `GroupBackupStarted`, naming the
   generation, the group and the member count.
2. **Gap: retryable errors are silent** (396-397).
3. **Gap: the failure message doesn't say which claim failed.** The member
   failure (316) names no claim or lvol, though `membersFrom` resolves both.
4. **Inconsistency: `GroupBackupFailed` has two meanings.** It is used both for a
   spec refusal (410-411) and for a member failing in the control plane (334).

#### StorageBackupPolicy

**Events today:** 4 sites: `SelectorEmpty`, `ClaimAttached`, `ClaimDetached`,
`ClaimNotEligible`.

**Gaps**
1. **A failed claim attach or detach is only logged** (380, 401). A matching
   claim can silently go without backups. Add Warning `ClaimAttachFailed`
   and `ClaimDetachFailed / AttachPolicy`, naming the claim, the lvol and the
   cluster.
2. **`fail()` emits nothing** (643-652), so "the control plane of cluster %s
   refused the policy" (163) is silent. Add Warning `PolicyRefused`, with the
   HTTP status and the response body.
3. **`hold()` emits nothing** (629-640). That covers an unresolved cluster, a
   membership error, a failed consistency-group lookup or attach, and a group
   that doesn't exist yet.
4. **A blocked delete is only logged** (595, 614).

**Inconsistencies**
1. **`SelectorEmpty` (185, Warning) and `ClaimNotEligible` (458) fire on every
   reconcile,** including on every PVC change in the namespace.
   `ClaimNotEligible` also names `spec.ClusterRef` even when the policy fans out
   to supercluster members.
2. **Claim events stay on the policy.** None are mirrored onto the PVC, and the
   PVC isn't set as `related`.

#### VolumeGroupSnapshotOps

**Events today:** 3 sites: `RestoreBlocked` (twice) and `RestoreComplete`.

1. **Gap: a partial restore (`enablePartialRestore`) goes ahead with no event**
   (around 176-181). Add Warning `PartialRestore`, naming the missing members.
2. **Gap: `waitForBind` (270-313) has no deadline, and no event names the stuck
   claim.**
3. **Gap: there is no start event.**
4. **Inconsistency: the terminal failure uses the non-terminal reason.**
   `fail()` (468) emits the same `RestoreBlocked` that `block()` (453) emits. The
   constant names (`eventReasonGroupRestore*`) don't match their values
   (`Restore*`), and neither matches the backup band's `GroupRestored` and
   `GroupRestoreFailed`.

#### PersistentVolumeClaim (events users see on their claim)

**Events today:** 4 inline reasons: `NotSimplyblockVolume`, `NoStorageCluster`,
`MigrationRequested`, `InvalidPinTarget`.

- **`MigrationRequested` (168) doesn't name the Ops it created.** Whether the
  move then succeeds or fails is never reported on the claim, except on the
  join paths.
- **Backend errors are only logged:** GetStorageNodes (around 118) and GetVolume
  (around 127).
- **`NoStorageCluster` (149) repeats every 15 s.**
- **Backup coverage and backup failures never reach the claim.**

#### Legacy v1alpha1: VolumeMigration, BackupImport, BackupPolicy, BackupRestore

- **VolumeMigration** runs only with `--legacy-volume-migration`.
  `MigrationStuck` (1155-1158) fires on every 10 s poll after 30 minutes; its
  sibling in `volumerebalancer_controller.go:345` guards with a `StuckWarned`
  flag. Paths that are only logged: target paths left connected (636, 645) and
  cancel failures (507, 1229).
- **BackupImport, BackupPolicy and BackupRestore** are still registered
  unconditionally (`cmd/main.go:1043-1066`) and carry no deprecation marker.
  - They emit 31 sites, all Warnings: no progress or success events at all.
  - A backend `restore_failed` (469-472) is silent.
  - `legacy_backuppolicy_controller.go:155` passes a dynamic message as the
    format string.
  - Recommendation: mark them deprecated rather than improve their events.

### 4.4 Replication and disaster recovery

The v1alpha1 replication controllers (ReplicationPolicy, ReplicationPair,
ReplicationSlot, ReplicationOps) are still registered in `cmd/main.go`
(1353–1405, webhook 1575) and carry no deprecation marker, so they are covered,
more briefly.

#### Sync forced promotion (`cmd/main.go` → `atlas-lib/switchover/switchover.go`)

**Events today:** 1. `SyncPeerSiteOffline` (Warning) is emitted on every
StorageCluster in the operator namespace.

**Gaps**
1. **The event fires before the promotion is attempted.** `switchover.go:122`
   calls `OnForced`, and the forced `SyncPromoteVolume` runs only at `:125`. If
   that promote fails (`:126-136`), the Warning still says the volume "was
   promoted on site %s by force". Move the hook after a successful promote, and
   add Warning `SyncForcedPromoteFailed / Promote / "forced promote of volume %s
   to site %s failed after site %s went offline: %v"`.
2. **A successful planned move is only logged** (`switchover.go:141`). Add
   Normal `SyncVolumeMoved / Promote / "volume %s moved from site %s to site
   %s"`.
3. **A demote the old site cannot be reached for is only logged**
   (`switchover.go:112`, `ErrSyncPeerSiteOffline`). This is the first sign of
   site loss. Add Warning `SyncDemoteSkipped / Demote`.
4. **The event is dropped without a log line** when listing StorageClusters
   fails (`main.go:1767-1768`).

**Inconsistencies**
1. **Wrong regarding object** (`main.go:1770`). The event goes on every
   StorageCluster in the namespace, with no `related`. Put it on the one
   stretched StorageCluster (`spec.stretched.site`), and set the VRG or PV as
   `related`.
2. **The reason is a literal and names the cause.** Move it to a constant named
   after the outcome (`SyncForcedPromote`). Action should be `Promote`, not the
   reason.

#### Site link and SiteService (not CRDs, but failover outcomes)
1. **A pod deleted by the peer site leaves no record.** When the peer site
   deletes a storage-node pod on this site (`sitesvc.go:107-111`), nothing is
   recorded here. Add Normal `NodeRefreshedByPeer / RefreshNode` on the local
   StorageNode.
2. **`RefreshNode` discards the peer's message** (`sitelink.go:205-211`). NOT_FOUND
   ("node runs on no worker of site X") is even counted as refreshed. Return the
   message, and put it in the StorageClusterOps event and status
   (`rollingrestart.go:563`).
3. **The `SiteLinkChanged` warning omits the peer and the cause.** It
   (`cluster/stretched.go:333-338`) names neither the peer nor the cause, which
   is only logged at `:300-301`. Use the message `"the site link does not reach
   the operator of %s: %v"`.

#### VolumeReplicationGroup (Ramen) — `vrgfollow`

**Events today:** 1. `SyncMoveRefused` (Warning, action `Move`, line 141).

**Gaps**
1. **The VRG never shows a forced move.** `MoveResponse` has no `forced` or
   `from`, and on MOVED `LedFrom` is the new site (`switchover.go:162`). Add both
   fields to the response, and emit Warning `SyncForcedPromote / Promote` on the
   VRG, carrying the PVC namespace/name.
2. **A completed move is silent** (`vrgfollow.go:126`, `:154`). The user sees
   Ramen go primary, but not that storage leadership followed. Add Normal
   `SyncVolumesMoved / Move / "%d volume(s) of VRG now led from site %s: %s"`.
   It is also the recovery counterpart to `SyncMoveRefused`.
3. **A Move transport error aborts the pass with no event**
   (`vrgfollow.go:121-123`). Add Warning `SyncMoveFailed / Move`.
4. **An in-progress move is only logged, with no time bound** (`:142-144`,
   requeued every 10 s). Add Normal `SyncMoveInProgress`, once per volume.
5. **A primary sync VRG with no stretched StorageCluster is silently ignored**
   (no StorageCluster, or no `status.uuid`, `:101-104`). Add Warning
   `SyncSiteUnknown`.
6. **Skipped claims and selector errors are silent** (`:180-208`).
7. The refusal message names only the volume handle, not the PVC.

#### VolumeGroupReplicationOps

**Events today:** 3: `GroupFenced`, `FenceRetrying`, `FenceFailed`.

**Gaps**
1. **Start and validation are silent** (`validate()` 128-140). Add Normal
   `FenceStarted / Fence`, naming the group, the VGR, the content and the
   deadline.
2. **Success and the member report are silent** (`report()` 233-263). When the
   members can't be read (245-247), the reason goes only into `status.message`.
   Add Normal `FenceReported`, and Warning `FencedMembersUnknown`.
3. **The VolumeGroupReplication is never set as `related`** (208, 223, 269),
   although it is read at 148-150.

**Inconsistencies**
1. **`FenceFailed` covers unrelated failures:** spec rejection (105, 116),
   validation (126, 151-170), the deadline (196), and a backend 4xx (219). Split
   it into `ValidationFailed`, `FenceTimedOut` and `FenceRefused`, keeping
   `FenceFailed` for the rest.
2. **Emitted before the status write.** `fail()` (269) emits before its status
   write (271), so a failed write re-emits it.
3. **The HTTP status code is missing** at 219 and 221; add it.

#### TestFailover

**Events today:** 8: `SourceResolved`, `DrillStarted`, `DrillFailed`,
`ReclaimPending`, `RecoveryPointResolved`, `CloneBuilt`, `BubbleReady`,
`InvariantViolated`.

**Gaps**
1. **`InvariantsHeld=true` can be reported without being checked.**
   `sourceUnchanged` and `groupMembersUnchanged` return true on every read
   error (682-718). Add Warning `InvariantUnverified / Verify / "could not
   re-read source %s on cluster %s: %v; non-disruptiveness not proven"`.
2. **Placing never reads the ManifestWork conditions** (`placeBubble`
   1089-1090, `boundBubblePVCs` 1268-1281). An apply error or RBAC denial looks
   like "0 of N bound" until the step deadline. Add Warning
   `BubblePlacementFailed / Place`, carrying the failing condition.
3. **The deadline failure loses its cause** (line 183, `"step X exceeded its
   deadline"`). Add what it was waiting on, which is in the previous status
   message.
4. **Waiting is recorded only in `status.message`** (`hold()` 515-521, 7 call
   sites). Add a Normal `Waiting` event for the first hold of each step.
5. **Backend errors are returned raw, with no event** (282-298, 793, 993, 1063-1079).
   Add Warning `BackendCallFailed / <Resolve|Clone|Place>`, naming the cluster.
6. **A missing cluster credential Secret is swallowed** (277, 643, 702, 787,
   842, 970). The 401 that follows surfaces only as an error. Add Warning
   `ClusterSecretMissing`.
7. **Teardown is silent** (551-555, 591-594). No event records which backend
   clone IDs were reclaimed, which matters for auditing orphaned storage.

**Inconsistencies**
1. **`InvariantViolated` (1116) fails the drill without a `DrillFailed`**, and
   it has no expected or observed handles.
2. **Messages lack identifiers.** `DrillStarted` (484) names no source, bubble
   cluster or scope. `CloneBuilt` (1011) has no clone IDs. `BubbleReady` (1113)
   has no PVC. `RecoveryPointResolved` (822) has no point-in-time.
3. **`DrillFailed` with `"internal: …"`** (779, 834, 966, 982, 1060) marks a
   controller bug. Give it its own reason (`DrillInternalError`).
4. **The `ReclaimPending` message changes on every retry**, which defeats dedup.

#### ReplicationOps (v1alpha1)

**Events today:** 12 sites.

**Gaps**
1. **Per-volume failback failures are only logged** (517-583). The final
   `failOps` says "see results for details" (611), but `Status.Results` is never
   filled. Fill it, and emit Warning `FailbackFailed`, naming each failed volume
   and the HTTP status.
2. **A slot patch failure after a successful backend failover is only logged**
   (333, 454, 599, 606, migration 435). The Ops says Succeeded while the slot
   still says replicating.
3. **Waiting on another Ops's lock is only logged** (128-130, 207-209). Add
   Normal `WaitingForLock`.
4. **There is no start event** (148, 227), and an unreadable migration plan
   (migration 345, 350) is retried forever with no event.

**Inconsistencies**
1. **The reason `Failed` is generic** (810, migration 952). Use `FailoverFailed`,
   `FailbackFailed`, `MigrationFailed` and so on.
2. **`MigrationComplete` (Normal) can be followed by `Failed`** (migration
   372-374 → 920). Emit it only when nothing failed.
3. **`FailoverSucceeded` counts `len(slots)`, not the backend results** (342,
   463). An unmarshal error is ignored at 301 and 395, so it is read as zero
   failures.

#### ReplicationSlot (v1alpha1)

**Events today:** 13 sites.

**Gaps**
1. **A failed cutover-proceed POST is only logged, and is never retried.** The
   slot is marked as signalled before the POST (843-851), and line 700 never
   re-signals. Add Warning `CutoverProceedFailed`, and clear the mark when the
   POST fails.
2. **Several transitions are only logged:** cutover done (362, 1008-1013), and
   failback detected via sync (356-360, 467-478).
3. **Errors are only logged:** backend reads (322, 443, 644, 670), preconnect
   placement (709-928), detach 409s that block deletion (525, 530).

**Inconsistencies**
1. **`Error` (561) is a catch-all.** Split it into `AttachFailed`,
   `PolicyNotFound` and `InvalidVolumeID`.
2. **Messages lack identifiers.** `FailbackComplete` (1074) and `FailedOver`
   (1021) carry no volume ID. 1074 is also emitted before the status patch.

#### ReplicationPair, ReplicationPolicy, PVC replication (v1alpha1)

These record no events at all. The main silent paths:
- ReplicationPair: a source or target cluster that cannot be resolved
  (`replicationpair_controller.go:216, 221`), peer setup (233), and backend
  target ensure and delete (245, 306).
- ReplicationPolicy: pair not found (127), and backend ensure and delete (163, 230).
- PVC replication: a volume handle that cannot be resolved (138).

---

## Appendix: method

- **Inventory.** Every `Eventf` call in `operator/` (outside `_test.go`) was
  parsed with `go/ast`. Where the reason is a parameter of the enclosing
  function, that function is treated as a wrapper and its call sites are
  resolved. This gives 452 sites, 15 wrappers and 297 resolved reasons. Helper
  packages that emit through interfaces (`internal/mdsstate`,
  `internal/mdsfailover`) were added by hand.
- **Review.** Each controller was read against the checklist in §2: coverage
  of transitions and failure paths, regarding object, type, reason, action,
  message precision, noise.
- **Spot checks.** The headline findings were re-read in code before this
  document was written:
  - the switchover ordering (`switchover.go:122`/`:125`);
  - StorageNode emitting only on entering Online (`storagenode_controller.go:1104`);
  - `fail()` using `HostUnreachable`;
  - StorageFenceRemediation emitting nothing;
  - `resumeEveryHost` only logging (`join_swap.go:796`);
  - the unused backup reasons;
  - the ControlPlane re-announce loop.
- **Findings marked "unverified"** depend on control-plane behaviour that was
  not checked.
