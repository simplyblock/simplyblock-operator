<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Test Plan: csi-addons Volume Replication

Related design: [`designs/design-csi-addons-replication.md`](../designs/design-csi-addons-replication.md)

Scope is the CSI driver's Replication service, the operator's preflight and coexistence rules, and the deployment of the csi-addons machinery. The replication engine itself (snapshot shipping, failover cloning, the cutover task runner) is the control plane's to prove and is exercised here only through the adapter's boundary. The kubernetes-csi-addons controller-manager is stock upstream and is not re-tested; what is tested is this driver's conformance to the contract it drives.

Scenario IDs are permanent and are never reused or renumbered. `U-` is unit (no cluster: mock control plane, fake `client.Client`), `I-` is integration (the sidecar and controller-manager against the driver with a mock backend), `E-` is end-to-end (two live simplyblock clusters), and `M-` is manual. Types are `Positive`, `Negative`, `Boundary`, and `Regression`. A `—` in the `Test` column means nothing implements the scenario yet, and every such row reappears in §7 with its reason.

Phase 1 (the csi-addons machinery, §4, §5.1's three verbs, and §6's steady-state contract) and Phase 2 (§5.2's lifecycle verbs and P0-3) have both landed; their unit rows below are filled in. Phase 4 (§14, `VolumeGroupReplication`) is **Planned**: the driver VolumeGroup service, the group-handle Replication routing, and the backend group-replication engine (U-62 … U-69) are not built yet, and its live group relocate is E-08. The earlier operator-owned reconciler and validator (U-57 … U-61) are retired (design §13). The operator's preflight and coexistence controllers (peerClasses, `PVCReplicationController`) remain a separate, unbuilt subsystem, and the integration and E2E tiers wait on a test bed neither phase has built yet.

---

## 1. Unit Tests

The Replication service against a mock control plane, and the operator pieces against fake clients. No Kubernetes API server. Numbering runs continuously across the groups.

### Replication Verbs: Enable, Disable, Info (design §5.1)

File: `csi-driver/internal/csi/controller/replication_test.go` (planned)

| #        | Scenario                                                                                                                                                                                                                                    | Type     | Test                                                 |
|----------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------------------------------------------------------|
| U-01     | Enable on an unattached volume: the attach call carries the class's policy, and the RPC succeeds                                                                                                                                            | Positive | `TestEnableVolumeReplication`                        |
| U-02     | Enable on a volume already attached to the same policy: success, no second attach call (idempotency)                                                                                                                                        | Boundary | `TestEnableVolumeReplicationRepeatedIsIdempotent`    |
| U-03     | Enable on a volume attached to a different policy: `FAILED_PRECONDITION` naming both policies, no attach call                                                                                                                               | Negative | —                                                    |
| U-04     | Disable on an attached volume: the detach call is made, success                                                                                                                                                                             | Positive | `TestDisableVolumeReplication`                       |
| U-05     | Disable on a non-attached volume: success without a backend call (idempotency)                                                                                                                                                              | Boundary | `TestDisableVolumeReplicationNotAttachedIsSuccess`   |
| U-06     | Disable while a cutover is in flight (backend 409): `ABORTED`, retryable                                                                                                                                                                    | Negative | `TestDisableVolumeReplicationDuringCutoverIsAborted` |
| U-07     | Info returns `lastSyncTime` from the status read (`lastSyncDuration` and `lastSyncBytes` are not part of `GetVolumeReplicationInfoResponse` in csi-addons/spec v0.2.0, the version this driver builds against)                              | Positive | `TestGetVolumeReplicationInfo`                       |
| U-08     | A malformed volume handle: `INVALID_ARGUMENT` before any backend call                                                                                                                                                                       | Negative | `TestEnableVolumeReplicationMalformedVolumeHandle`   |
| U-09     | A cluster ID with no entry in this deployment's secret: `UNAVAILABLE`, distinct from a backend-side refusal                                                                                                                                 | Negative | `TestEnableVolumeReplicationUnknownCluster`          |
| U-28     | Enable without the `VolumeReplicationClass` policy parameter: `INVALID_ARGUMENT` before any backend call                                                                                                                                    | Negative | `TestEnableVolumeReplicationMissingPolicyParam`      |
| U-29     | Enable the backend refuses (412): `FAILED_PRECONDITION` carrying the backend's own reason                                                                                                                                                   | Negative | `TestEnableVolumeReplicationBackendRefusal`          |
| U-30     | Info on a volume that never replicated: a nil `lastSyncTime`, never a `NOT_FOUND`                                                                                                                                                           | Boundary | `TestGetVolumeReplicationInfoNeverReplicated`        |
| U-31     | Info on a volume id the backend does not recognize: `NOT_FOUND`                                                                                                                                                                             | Negative | `TestGetVolumeReplicationInfoUnknownVolume`          |
| ~~U-32~~ | **Retired.** Was "the remaining verbs fall through to `UNIMPLEMENTED`"; moot now that Phase 2 implements all six `csi-addons/spec` v0.2.0 methods, so `TestUnimplementedReplicationVerbsAreUnimplemented` was deleted rather than kept red. | —        | —                                                    |

### Replication Verbs: Promote, Demote, Resync (design §5.2)

File: `csi-driver/internal/csi/controller/replication_lifecycle_test.go`

| #    | Scenario                                                                                                                                                                                                                                                                                                                                    | Type              | Test                                                                                                                                                                                                                                                                                                                       |
|------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| U-10 | Forced promote: the failover endpoint is called without `planned=true`, ignoring demote state entirely                                                                                                                                                                                                                                      | Positive          | `TestPromoteVolumeForced`                                                                                                                                                                                                                                                                                                  |
| U-11 | Forced promote repeated after completion: success without a second failover (backend idempotency honored)                                                                                                                                                                                                                                   | Boundary          | —                                                                                                                                                                                                                                                                                                                          |
| U-12 | Planned promote sends `planned=true` on the failover call                                                                                                                                                                                                                                                                                   | Positive          | `TestPromoteVolumePlannedSendsThePlannedFlag`                                                                                                                                                                                                                                                                              |
| U-13 | Planned promote with no demote ever requested: `FAILED_PRECONDITION`, the one case meant to let the vendored controller's own force-escalation take over                                                                                                                                                                                    | Negative          | `TestPromoteVolumePlannedWithNoDemoteIsFailedPrecondition`                                                                                                                                                                                                                                                                 |
| U-14 | Demote: the demote endpoint is called, and the RPC succeeds only once the backend confirms the final snapshot landed                                                                                                                                                                                                                        | Positive          | `TestDemoteVolumeDone`                                                                                                                                                                                                                                                                                                     |
| U-15 | Demote repeated on a demoted volume: success (idempotency)                                                                                                                                                                                                                                                                                  | Boundary          | `sbcli: test_demote_is_idempotent_once_done` (backend tier; the driver's `TestDemoteVolumeDone` exercises the same success path)                                                                                                                                                                                           |
| U-16 | Resync: the failback endpoint is called, forwarding the `sourceClusterID` class parameter when given                                                                                                                                                                                                                                        | Positive          | `TestResyncVolume`, `TestResyncVolumeSendsTheSourceClusterParameter`                                                                                                                                                                                                                                                       |
| U-17 | Resync's `ready` field reflects lag against budget: false while lag exceeds it, true once caught up                                                                                                                                                                                                                                         | Boundary          | `TestResyncVolumeNotReadyWhileLagExceedsBudget`, `TestResyncVolumeReadyReflectsLag`                                                                                                                                                                                                                                        |
| U-40 | Planned promote while demote is still converging: `ABORTED` (retryable) — never `FAILED_PRECONDITION`, which the vendored controller auto-escalates to a forced, lossy promote inline with no wait-and-retry grace period of its own                                                                                                        | Negative          | `TestPromoteVolumePlannedWhileDemoteConvergingIsAborted`                                                                                                                                                                                                                                                                   |
| U-41 | Demote still converging: `ABORTED` (retryable), non-blocking — the RPC never waits out the backend's own convergence loop                                                                                                                                                                                                                   | Boundary          | `TestDemoteVolumeNotYetDoneIsAborted`                                                                                                                                                                                                                                                                                      |
| U-42 | `demote_lvol` fences the source strictly before triggering the final snapshot, never after (a write landing in the gap would be silently lost)                                                                                                                                                                                              | Positive          | `sbcli: test_demote_fences_before_triggering_the_final_snapshot`                                                                                                                                                                                                                                                           |
| U-43 | `demote_lvol` re-invoked while pending: checks the marker only, never re-fences or re-triggers                                                                                                                                                                                                                                              | Boundary          | `sbcli: test_demote_does_not_refence_or_retrigger_once_pending`                                                                                                                                                                                                                                                            |
| U-44 | `demote_lvol` completes once the triggered snapshot carries the replicated marker                                                                                                                                                                                                                                                           | Positive          | `sbcli: test_demote_completes_once_the_snapshot_carries_the_replicated_marker`                                                                                                                                                                                                                                             |
| U-45 | `demote_lvol` surfaces a snapshot-creation failure without recording pending state                                                                                                                                                                                                                                                          | Negative          | `sbcli: test_demote_surfaces_a_snapshot_creation_failure`                                                                                                                                                                                                                                                                  |
| U-46 | The `failover` route's three-way planned-gate branch: demoted proceeds, converging is 409, no relationship is 412                                                                                                                                                                                                                           | Positive/Negative | `sbcli: test_planned_failover_proceeds_once_demoted`, `test_planned_failover_while_demote_is_converging_is_409`, `test_planned_failover_without_any_demote_is_412`                                                                                                                                                         |
| U-47 | Unplanned failover ignores demote state, unchanged from before P0-3                                                                                                                                                                                                                                                                         | Regression        | `sbcli: test_unplanned_failover_ignores_demote_state`                                                                                                                                                                                                                                                                      |
| U-48 | Every verb given the SOURCE side of an existing relationship resolves to the local replica (`TargetLvolId`) before acting — Ramen's S3-restore hands the destination cluster the original source's volumeHandle verbatim                                                                                                                    | Positive          | `TestEnableVolumeReplicationResolvesToTargetWhenGivenTheSourceSideOfARelationship`, `TestDisableVolumeReplicationResolvesToTargetWhenGivenTheSourceSideOfARelationship`, `TestPromoteVolumeResolvesToTargetWhenGivenTheSourceSideOfARelationship`, `TestDemoteVolumeResolvesToTargetWhenGivenTheSourceSideOfARelationship` |
| U-49 | Resync resolves the foreign source handle even after the source lvol record itself was reaped (2026-09-24-resync-foreign-handle-404: the only verb without the resolution 404ed on every reconcile and stalled the relocate back)                                                                                                           | Regression        | `TestResyncVolumeResolvesToTargetWhenGivenTheSourceSideOfARelationship`                                                                                                                                                                                                                                                    |
| U-50 | The standalone info read resolves the foreign source handle likewise, so lastSyncTime keeps flowing after the source record is reaped (2026-09-24-resync-foreign-handle-404)                                                                                                                                                                | Regression        | `TestGetVolumeReplicationInfoResolvesToTargetWhenGivenTheSourceSideOfARelationship`                                                                                                                                                                                                                                        |
| U-51 | Promote while the fail-back's first reverse-replicated snapshot is still in flight: control-plane 409 (converging, retryable), never a stack-traced 500; the same backend message with no replication configured stays 500                                                                                                                  | Regression        | `sbcli: test_failover_while_the_first_replicated_snapshot_is_in_flight_is_409`, `test_failover_with_no_snapshot_and_no_replication_configured_stays_500`                                                                                                                                                                   |
| U-52 | DeleteVolume carrying a reaped, foreign handle follows the relationship and removes the retired, non-active members (2026-09-24-delete-foreign-handle-leak); the `Relationship.ActiveLvolID` parse in atlas-lib is part of the same fix                                                                                                     | Regression        | `TestDeleteVolumeRemovesTheRetiredReplicaBehindAForeignHandle`, `atlas-lib: TestClientGetVolumeReplicationRelationshipParsesTheActiveVolume`                                                                                                                                                                               |
| U-53 | DeleteVolume never deletes the pairing's ACTIVE volume through a dead source handle — the workload is running on it                                                                                                                                                                                                                         | Negative          | `TestDeleteVolumeNeverDeletesTheActiveReplicaThroughADeadHandle`                                                                                                                                                                                                                                                           |
| U-54 | Resolution walks CHAINED pairings to the active volume: after a relocate round trip, verbs on the original handle land on the last hop's clone, never the retired middle hop (2026-09-24-chained-relationship-resolves-one-hop-short)                                                                                                       | Regression        | `TestPromoteVolumeResolvesAcrossAChainedRelationshipToTheActiveVolume`                                                                                                                                                                                                                                                     |
| U-55 | The node's deleted-volume redirect walks the same chain using each record's own target triple, never pairing active_lvol_id with another hop's cluster; the single-pairing migration case is unchanged                                                                                                                                      | Regression        | `node: TestRedirectToActiveVolumeWalksAChainedRelationship`, `TestRedirectToActiveVolumeSinglePairingIsUnchanged`                                                                                                                                                                                                          |
| U-56 | Promote does NOT attach the class's policy to the promoted volume, even when handed one (2026-09-24-promote-must-not-attach-the-policy: an attach at promote time races the fail-back's re-pointing of the same volume's replication and wedged the relocate on a wrong-LVS clone build); re-protection belongs to the planned-cutover flow | Regression        | `TestPromoteVolumeDoesNotAttachThePolicyItWasHanded`                                                                                                                                                                                                                                                                       |

### Condition Derivation (design §6.2)

File: `csi-driver/internal/csi/controller/replication_conditions_test.go` (planned)

| #    | Scenario                                                                                                        | Type     | Test |
|------|-----------------------------------------------------------------------------------------------------------------|----------|------|
| U-18 | Status `in_sync` and `replicating`: `Completed=True, Degraded=False, Resyncing=False` (lag alone trips nothing) | Positive | —    |
| U-19 | Status `degraded` (suspended tasks) and `error` (retries exhausted): `Degraded=True` with the failure detail    | Negative | —    |
| U-20 | Lag beyond the budget with healthy shipping: `Degraded=True` on the staleness rule                              | Boundary | —    |
| U-21 | Status read reports `resyncing`: `Resyncing=True`; cleared on the next read without it                          | Positive | —    |
| U-22 | Status `not_replicating`, role `none`: reported as disabled, no `Degraded`                                      | Boundary | —    |

### Operator: Preflight and Coexistence (design §7.2, §8)

Files: `operator/internal/controller/peerclasses_preflight_test.go`, `operator/internal/controller/pvcreplication_controller_test.go` (planned)

| #    | Scenario                                                                                                                                                    | Type     | Test |
|------|-------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| U-23 | Same-named classes on both clusters with mutually pointing policies: `PeerClassesVerified` on the pair                                                      | Positive | —    |
| U-24 | A replication-enabled class missing on the peer: `PeerClassesMismatch` naming the class and side                                                            | Negative | —    |
| U-25 | Named policies exist but do not point at each other's clusters: `PeerClassesMismatch`                                                                       | Negative | —    |
| U-26 | `PVCAnnotationWatcher` skips a PVC whose volume has a `VolumeReplication`: no slot is created, a skip is recorded                                           | Negative | —    |
| U-27 | Annotation added and later a `VolumeReplication` appears: the existing slot is not deleted by the adapter, and the enable is refused per the one-owner rule | Boundary | —    |

### csi-addons Identity Service (design §4)

File: `csi-driver/internal/csi/csiaddons/identity/identity_test.go`

| #    | Scenario                                                                       | Type     | Test                                             |
|------|--------------------------------------------------------------------------------|----------|--------------------------------------------------|
| U-33 | `GetIdentity` returns this driver's name and version                           | Positive | `TestGetIdentity`                                |
| U-34 | `GetCapabilities` advertises `VOLUME_REPLICATION` and `CONTROLLER_SERVICE`     | Positive | `TestGetCapabilitiesAdvertisesVolumeReplication` |
| U-35 | `Probe` reports ready (a nil `Ready` per the spec, not a stray `true`/`false`) | Positive | `TestProbeReportsReady`                          |

### Operator: Sidecar Deployment and RBAC (design §4.1)

File: `operator/internal/controllers/driver/workloads_test.go`, `operator/internal/controllers/driver/rbac_test.go`

| #    | Scenario                                                                                                                                | Type     | Test                                                          |
|------|-----------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------------|
| U-36 | The csi-addons sidecar is appended after the plugin container, never inserted, and is addressed at the plugin's own socket              | Positive | `TestCSIAddonsSidecarIsAppliedAfterThePlugin`                 |
| U-37 | The sidecar advertises its own pod (IP, name, namespace, UID) through the downward API, since the StatefulSet runs on the host network  | Positive | `TestCSIAddonsSidecarAdvertisesItsOwnPod`                     |
| U-38 | The sidecar's grant is a namespaced Role bound to the controller plugin's account, not a ClusterRole, since CSIAddonsNode is namespaced | Positive | `TestCSIAddonsRoleIsNamespacedAndBoundToTheControllerAccount` |
| U-39 | The namespaced Role's rules are scoped to the sidecar's own job: its CSIAddonsNode and its own leader-election Lease                    | Positive | `TestCSIAddonsRoleRulesAreScopedToItsOwnJob`                  |

### VolumeGroupReplication: VolumeGroup service and group-wide replication (design §14, Phase 4 — Planned)

The driver-driven, `external: false` model (design §14): the plugin's csi-addons VolumeGroup service maps a set of volume handles to the backend consistency group (§14.3), and the existing Replication verbs route a group handle to the new backend group-replication endpoints (§14.4). None of this is built yet, so every row's `Test` is `—` and reappears in §7. Files (planned): `csi-driver/internal/csi/controller/volumegroup_test.go`, `csi-driver/internal/csi/controller/replication_group_test.go`, and the backend tier in `sbcli`.

U-57 … U-61 are **retired**: they covered the earlier operator-owned `VolumeGroupReplicationReconciler`/`VolumeGroupReplicationValidator`, which design §13 removes in favor of this path. Their Go tests are deleted with the reconciler.

| #        | Scenario                                                                                                                                                           | Type     | Test |
|----------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| ~~U-57~~ | **Retired** (operator fan-in aggregation; reconciler removed, design §13)                                                                                          | —        | —    |
| ~~U-58~~ | **Retired** (operator fan-in disjunction; reconciler removed)                                                                                                      | —        | —    |
| ~~U-59~~ | **Retired** (operator oldest-`lastSyncTime`; reconciler removed)                                                                                                   | —        | —    |
| ~~U-60~~ | **Retired** (operator webhook admits a whole group; validator removed)                                                                                             | —        | —    |
| ~~U-61~~ | **Retired** (operator webhook rejects a subset/cross-group selector; validator removed)                                                                            | —        | —    |
| U-62     | `CreateVolumeGroup` over the label-formed, co-placed group resolves and returns the existing group's id (idempotent), making no second group                       | Positive | —    |
| U-63     | `CreateVolumeGroup` with a handle that resolves to no consistency group: `FAILED_PRECONDITION` (or the group's own not-found), no group created                    | Negative | —    |
| U-64     | `ModifyVolumeGroupMembership` adding a volume not co-placed on the group's node/LVS: refused (design §14.3, dynamic membership deferred)                           | Negative | —    |
| U-65     | `DeleteVolumeGroup` dissolves the grouping and leaves every member volume intact; repeating it succeeds (idempotent)                                               | Boundary | —    |
| U-66     | A group handle on `PromoteVolume`/`DemoteVolume`/`ResyncVolume` routes to the group endpoints; a per-volume handle still takes the §5 path unchanged               | Positive | —    |
| U-67     | `GetVolumeReplicationInfo` on a group handle returns the group `lastSyncTime` (newest fully replicated group generation), never `NOT_FOUND` for a real group       | Positive | —    |
| U-68     | Backend group failover clones the last group-snapshot generation for every member atomically; if one member cannot clone, the whole group operation aborts (§14.4) | Boundary | —    |
| U-69     | Backend group demote quiesces every member, ships one final group snapshot, confirms it landed, then fences every member                                           | Positive | —    |

---

## 2. Integration Tests

The csi-addons sidecar and controller-manager against the driver with a mock control plane, on a kind or envtest-backed cluster with the vendored CRDs installed.

### VolumeReplication Lifecycle (design §4, §5)

| #    | Scenario                                                                                                                                          | Type     | Test |
|------|---------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| I-01 | The sidecar probes the driver, advertises `VOLUME_REPLICATION`, and a `CSIAddonsNode` is published                                                | Positive | —    |
| I-02 | Creating a `VolumeReplication` with `replicationState: primary` enables replication and the conditions settle at `Completed=True, Degraded=False` | Positive | —    |
| I-03 | Flipping to `secondary` drives demote, and back to `primary` drives promote, each waiting on `Completed`                                          | Positive | —    |
| I-04 | Deleting the `VolumeReplication` disables replication                                                                                             | Positive | —    |
| I-05 | A `VolumeReplicationClass` naming a nonexistent policy: enable fails, the condition carries the message, and the object retries without flapping  | Negative | —    |
| I-06 | `status.lastSyncTime` advances across reconciles while the mock backend advances its newest replicated snapshot                                   | Positive | —    |
| I-07 | Driver restart mid-operation: the re-driven verb is idempotent and the conditions re-derive without manual repair                                 | Boundary | —    |

---

## 3. E2E Tests

Two live simplyblock clusters with the chart-deployed csi-addons machinery. The Ramen VRG rows are the Phase 2 acceptance gate.

### Adapter Lifecycle (design §5, §6)

| #    | Scenario                                                                                                                                  | Type       | Test |
|------|-------------------------------------------------------------------------------------------------------------------------------------------|------------|------|
| E-01 | Enable through a `VolumeReplication`, write data, and `lastSyncTime` advances at the policy cadence                                       | Positive   | —    |
| E-02 | Forced promote on the DR cluster: the clone serves with the source fenced, and data matches the last replicated generation                | Positive   | —    |
| E-03 | Resync back after a forced promote, then a planned swap (demote, then planned promote): a hashed writer proves zero loss across the swap  | Positive   | —    |
| E-04 | Planned promote refused while lagging, succeeds after `Resyncing` clears                                                                  | Negative   | —    |
| E-05 | The typed status read never 404s across the whole lifecycle (enable through swap), and the slot controller's `lastReplicatedAt` tracks it | Regression | —    |

### Ramen-Driven (design §12, Phase 2 gate)

| #    | Scenario                                                                                                                                                                                                           | Type     | Test                                                                            |
|------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------------------------------|
| E-06 | A Ramen `VolumeReplicationGroup` in async mode selects the class, creates one `VolumeReplication` per PVC, and `lastGroupSyncTime` populates                                                                       | Positive | → [`test-plan-ramen-integration.md`](test-plan-ramen-integration.md) M-01       |
| E-07 | Ramen failover (`force`) and relocate (demote plus planned promote) both complete against a live workload                                                                                                          | Positive | → [`test-plan-ramen-integration.md`](test-plan-ramen-integration.md) M-02, M-03 |
| E-08 | A Ramen VRG protects and relocates a multi-volume app through one `VolumeGroupReplication`: all members move together, none diverging, and the group's `status.lastSyncTime` tracks the oldest member (design §14) | Positive | → [`test-plan-ramen-integration.md`](test-plan-ramen-integration.md) M-05       |

---

## 4. Manual Scenarios and Test Concepts

### M-01 — Demote with writes in flight

**Design reference:** §5.2, Open Question 1

**What to verify:** the demote verb's quiesce behavior when the workload is still writing at the moment of the fence, since Ramen ordinarily unmounts first but nothing guarantees it.

**Test concept:**
1. Run a continuous writer against a replicated volume.
2. Issue demote without stopping the writer.
3. Verify the final flush lands on the peer, the writer's in-flight I/O fails cleanly (no acknowledged-but-lost write), and a subsequent planned promote on the peer serves every acknowledged write.

### M-02 — Coexistence under concurrent claims

**Design reference:** §8

**What to verify:** the one-owner rule under a race: the annotation and a `VolumeReplication` claiming the same volume in the same reconcile window must converge on one owner with the other visibly refused, never two attach calls.

**Test concept:**
1. Apply the PVC annotation and create a `VolumeReplication` for the same PVC near-simultaneously.
2. Verify exactly one path attached, the other surfaced its refusal (event or condition), and the backend saw a single policy attach.

---

## 5. Axis Coverage

| Axis              | Values covered                                                              | IDs                                                                         | Not covered                                                                                  |
|-------------------|-----------------------------------------------------------------------------|-----------------------------------------------------------------------------|----------------------------------------------------------------------------------------------|
| Verb lifecycle    | enable, disable, info, forced promote, planned promote, demote, resync      | U-01, U-02, U-04 … U-10, U-12 … U-17, U-40 … U-56, I-02 … I-04, E-01 … E-04 | —                                                                                            |
| Idempotency       | repeat enable, disable, demote; re-drive after restart                      | U-02, U-05, U-15, I-07                                                      | repeated promote (U-11), repeated resync                                                     |
| Conditions        | healthy, degraded, error, staleness, resyncing, disabled                    | U-18 … U-22, E-05                                                           | condition behavior across backend upgrade                                                    |
| Coexistence       | slot skip, one-owner refusal, concurrent claim                              | U-26, U-27, M-02                                                            | migration of an annotated volume onto a VolumeReplication                                    |
| peerClasses       | verified, missing class, mispaired policies                                 | U-23 … U-25                                                                 | drift after verification                                                                     |
| Orchestrator      | direct kubectl lifecycle, Ramen VRG async (per volume and per group)        | I-02 … I-06, E-06, E-07, E-08                                               | Ramen hub failover of multiple apps                                                          |
| Group replication | VolumeGroup service, group-handle routing, backend group ops, live relocate | U-62 … U-69, E-08                                                           | Global (multi-VRG) VGR; the controller-manager group loop at the integration tier (no I-row) |
| Cluster topology  | two clusters, one relationship addressed from both sides                    | E-01 … E-08                                                                 | three-cluster (cascaded) topologies                                                          |

---

## 6. Coverage Summary

| Class       | Scenarios | Covered | Not covered                          |
|-------------|-----------|---------|--------------------------------------|
| Unit        | 54        | 34      | U-03, U-11, U-18 … U-27, U-62 … U-69 |
| Integration | 7         | 0       | I-01 … I-07                          |
| E2E         | 8         | 0       | E-01 … E-08                          |
| Manual      | 2         | 0       | M-01, M-02                           |

Phase 1 landed the driver's Replication and Identity services, the error classifier, and the operator's sidecar and RBAC wiring, covering every Phase 1 unit scenario except U-03 (§7). Phase 2 landed P0-3 (the demote endpoint and the planned gate on `failover`, in sbcli) and the driver's `PromoteVolume`/`DemoteVolume`/`ResyncVolume`, covering every Phase 2 unit scenario except U-11 (§7). Phase 4 (group replication, §14) is Planned: U-62 … U-69 (the driver VolumeGroup service, group-handle routing, and the backend group engine) and E-08 are uncovered, and the earlier operator reconciler's rows (U-57 … U-61) are retired with it. The operator's preflight and coexistence controllers (peerClasses, `PVCReplicationController`) remain a separate, unbuilt subsystem, and neither a sidecar-and-controller-manager integration suite nor a live two-cluster E2E bed exists yet, so those tiers remain fully uncovered.

---

## 7. What Is Not Yet Covered

| #                | Gap                                                                                                               | Reason                                                                                                                                                                                                                                                                                                                 |
|------------------|-------------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| U-03             | Different-policy enable refused with `FAILED_PRECONDITION`                                                        | Not implemented: sbcli's `attach_policy` silently re-attaches onto the new policy rather than refusing, and no endpoint exposes the policy id a volume is currently attached to, for the driver to compare against before attaching (design §5.1 assumed this refusal exists; it does not against the current backend) |
| U-11             | Forced promote repeated after completion: success without a second failover                                       | Not implemented: the backend's own idempotency (`_failover_volumes`' `already failed_over` skip) is real and exercised transitively, but no driver-level test asserts it directly for `PromoteVolume`                                                                                                                  |
| U-18 … U-22      | Condition derivation (`Completed`/`Degraded`/`Resyncing`) from the status read                                    | Not implemented: `csi-addons/spec` v0.2.0's `GetVolumeReplicationInfoResponse` carries only `lastSyncTime`, with no per-condition field at all; deriving these needs either a newer spec version or belongs in the controller-manager's own reconcile, neither examined yet                                            |
| U-23 … U-27      | Preflight (`peerClasses` verification) and coexistence (`PVCReplicationController`, the one-owner rule)           | Out of Phase 1 and Phase 2's scope: the auto-adapter and preflight webhook are a separate, unbuilt subsystem                                                                                                                                                                                                           |
| I-01 … I-07      | The sidecar and controller-manager loop                                                                           | The driver's Replication and Identity services and the sidecar container now exist (Phase 1); no envtest/kind suite exercises them against the real kubernetes-csi-addons controller-manager yet                                                                                                                       |
| E-01 … E-05      | The live lifecycle (non-Ramen half)                                                                               | Needs a two-cluster live test bed. `regression_test/21/` exercises the same lifecycle by hand but is not wired as an automated E2E suite.                                                                                                                                                                              |
| E-06, E-07, E-08 | The Ramen-driven gate (per-volume and per-group)                                                                  | Detailed scenario ownership moved to [`test-plan-ramen-integration.md`](test-plan-ramen-integration.md) M-01 … M-03 (per volume) and M-05 (the `VolumeGroupReplication` group relocate), blocked there on a live OCM hub with Ramen installed (see that document's Phase 0)                                            |
| U-62 … U-69      | Group replication (§14): the driver VolumeGroup service, group-handle routing, and the backend group engine       | Phase 4 is Planned, not built. P0-6/P0-7 (the `sbcli` group-replication engine and group policy) are the blocking backend work; the driver's VolumeGroup service and group-handle routing depend on them                                                                                                               |
| —                | Repeated resync, class drift after verification, annotated-volume migration onto the adapter, cascaded topologies | Beyond the first coverage pass, recorded so the gaps are explicit rather than assumed covered                                                                                                                                                                                                                          |
| M-01, M-02       | Demote under writes; concurrent ownership race                                                                    | Need failure injection and precise timing a live two-cluster run does not automate yet                                                                                                                                                                                                                                 |
