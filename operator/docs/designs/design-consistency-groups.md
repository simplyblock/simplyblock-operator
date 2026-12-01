# Design Document: Consistency Groups

**Status:** Implementation  
**Author:** Israel Geoffrey (geoffrey1330)  
**Date:** 2026-09-09 (last updated 2026-09-15)  
**Test Plan:** [`tests/test-plan-consistency-groups.md`](../tests/test-plan-consistency-groups.md)

---

## Phasing Overview

| Phase       | Status      | Scope                                                                                                                                                                                            | Sections           |
|-------------|-------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------|
| **Phase 1** | Implemented | A standalone consistency group in the control plane: membership at provisioning, a group snapshot as one crash-consistent generation, and a listing that shows which snapshots belong to a group | §4, §5, §6, §7, §8 |
| **Phase 2** | Implemented | The Kubernetes-native surface: a `VolumeGroupSnapshot` snapshots the group through the CSI GroupController service                                                                               | §5.3, §9, §10      |
| **Phase 3** | Implemented | Single-operation group restore: a `VolumeGroupSnapshotOps` with `action: Restore` restores every member of one generation in one apply                                                           | §7.4, Appendix A   |
| **Phase 4** | Planned     | Dynamic membership: an existing volume joins its group when its PVC gains the membership label, and detaches when the label is removed                                                           | §4.5, §10          |

Phase 1 stands alone: it decouples the consistency group from the replication policy it is bolted onto today, and it makes a group snapshot and its member snapshots first-class and legible through `sbctl`. Phase 2 puts the Kubernetes `VolumeGroupSnapshot` surface on top of the same backend group. Phase 3 adds the one-apply restore on top of Phase 2's materialized member snapshots. Phase 4 lifts the read-once restriction on the membership label, which the subsystem and pool alignment now enforced by the control plane makes safe (P0-5, §4.5). Replication and backup of a consistency group are out of scope for this design and are noted as future work in §2.

---

## Phase 0 — External Prerequisites

| #    | Prerequisite                                                                                                                                                                                                          | Kind                    | Blocks             | Status                                                                                                                                                                                 |
|------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------|--------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| P0-1 | `bdev_lvol_snapshot_group`: one frozen SPDK call that snapshots every member of a logical volume store at a single point in time                                                                                      | Storage plane (SPDK)    | Phase 1            | Shipped (verified 2026-09-07)                                                                                                                                                          |
| P0-2 | A standalone consistency-group backend: a group that exists without a replication policy, with create, member-remove, snapshot take, snapshot delete, and a group-aware snapshot listing, all scoped to a cluster     | Control plane (`sbcli`) | Phase 1            | Shipped: the standalone group, its REST surface, and the `sbctl cg` commands                                                                                                           |
| P0-3 | Volume-create accepts a `consistency_group` field and, inside one atomic create, ensures the group, joins the volume, and enforces placement                                                                          | Control plane (`sbcli`) | Phase 1 membership | Shipped, on both the create and the clone paths (§7.2)                                                                                                                                 |
| P0-4 | external-snapshotter `VolumeGroupSnapshot` CRDs installed at `v1beta1`, `v1beta2`, or `v1`, and the `CSIVolumeGroupSnapshot` feature gate enabled on both the `snapshot-controller` and the `csi-snapshotter` sidecar | Ecosystem / Kubernetes  | Phase 2            | Shipped: the chart installs the CRDs where none are served, with `v1`, `v1beta2` and `v1beta1` served and `v1` stored, so a platform that owns the group at `v1` can take them over; the operator migrates the `v1beta1` CRDs of an earlier release to that (`docs/runbooks/openshift-group-snapshot-crds.md`); the operator runs the `csi-snapshotter` release that watches the served version and turns the gate off where none is |
| P0-5 | Subsystem and pool alignment: a shared NVMe subsystem belongs to exactly one storage pool, enforced at lvol placement and again inside the transactional namespace-slot claim                                         | Control plane (`sbcli`) | Phase 4            | Shipped (verified 2026-09-15)                                                                                                                                                          |

P0-1 is the one primitive the whole design rests on, and it is live. P0-2 and P0-3 are the backend work that turns the existing policy-coupled group into a standalone object and lets a volume join a group at creation. Without P0-4 the Phase 2 CSI GroupController has no Kubernetes objects to reconcile, so Phase 1 (the backend group plus `sbctl`) is the whole feature until the gate is turned on. P0-5 is what makes membership changes after provisioning safe (§4.5): with every subsystem owned by exactly one pool, a volume joined late can no longer entangle another pool's volumes in the group's subsystem-scoped operations.

---

## Table of Contents

1. [Background](#1-background)
2. [Goals and Non-Goals](#2-goals-and-non-goals)
3. [Architecture Overview](#3-architecture-overview)
4. [Group Lifecycle](#4-group-lifecycle)
5. [Snapshotting a Consistency Group](#5-snapshotting-a-consistency-group)
6. [Representing Group Snapshots in the Control Plane](#6-representing-group-snapshots-in-the-control-plane)
7. [Cloning a Consistency Group](#7-cloning-a-consistency-group)
8. [Membership Changes and Snapshot Validity](#8-membership-changes-and-snapshot-validity)
9. [CSI GroupController](#9-csi-groupcontroller)
10. [Backend API Requirements](#10-backend-api-requirements)
11. [Scenarios](#11-scenarios)
12. [Failure Modes and Fallback](#12-failure-modes-and-fallback)
13. [Observability](#13-observability)
14. [Testing Strategy](#14-testing-strategy)
15. [Migration Strategy](#15-migration-strategy)
16. [Open Questions](#16-open-questions)
17. [Appendix A: `volumegroupsnapshotops_types.go`](#appendix-a-volumegroupsnapshotops_typesgo)

---

## Overview

A consistency group is a set of volumes that snapshot as one crash-consistent unit. A single frozen backend call (`bdev_lvol_snapshot_group`) takes one snapshot of every member at the same point in time, so a database whose data and write-ahead log live on separate volumes can be restored to a state that actually existed rather than to two moments that do not agree.

This design makes the consistency group a first-class concept in its own right. A group is named by a **label on its member PVCs**, `storage.simplyblock.io/consistency-group`. The group is born from the first volume that carries the label, its members are pinned to one storage node and logical volume store so the frozen snapshot is possible, and it dies with its last member. A **`VolumeGroupSnapshot`** is the Kubernetes representation of one snapshot of the group, and each snapshot it produces is one **generation** the control plane can list, clone, and reason about by membership.

| Concern          | Mechanism                                                | Decided when                                                                                   |
|------------------|----------------------------------------------------------|------------------------------------------------------------------------------------------------|
| Group membership | PVC label `storage.simplyblock.io/consistency-group`     | Volume creation today, and a later label change once Phase 4 lands (§4.5). Epochs stay one-way |
| Group placement  | First member's node and logical volume store             | Volume creation, immutable for the group                                                       |
| A group snapshot | `VolumeGroupSnapshot` (Kubernetes) or `sbctl` (headless) | On demand                                                                                      |
| One generation   | `group_seq` on every member snapshot of that snapshot    | At snapshot time                                                                               |
| A group restore  | `VolumeGroupSnapshotOps` (Kubernetes) or `sbctl` clone   | On demand                                                                                      |

Replication and backup of a consistency group are deliberately not part of this design (§2). A reader who stops here has the model: a persistent group defined by a label, snapshotted as a `VolumeGroupSnapshot`, with each snapshot a generation the control plane represents by its membership.

---

## 1. Background

**The SPDK primitive is live.** `bdev_lvol_snapshot_group` freezes I/O across a set of volumes on one logical volume store, snapshots them all, and unfreezes, producing one crash-consistent set of snapshots (P0-1, verified on a live cluster 2026-09-07). Everything else in this design is about giving that primitive a first-class identity, a Kubernetes surface, and a legible representation.

**Consistency groups exist today only as a sub-feature of replication policies.** On the `replication-features` and `retain_source_lvolID` branches (deployed to the test cluster, not on the branch currently checked out), a `ConsistencyGroup` record is created *by* a replication policy (`create_group_for_policy`), and its snapshots are taken on the policy's replication cadence. The record already carries the shape this design needs:

- `members`, a map of lvol id to a membership epoch `{joined_seq, removed_seq}`.
- `last_group_seq`, a monotonic generation counter.
- `node_id` and `lvs_name`, the pinned placement every member shares.
- `included_in_seq(lvol_id, seq)`, which decides whether a member belongs to a generation.

But it also carries `policy_id`, and the group is created, snapshotted, and deleted through the policy. `create_group_snapshot(policy_id)` names each member snapshot `repl_cg_<group8>_<seq>_<lvol8>_<ts>` and stamps `group_id` and `group_seq` on the `SnapShot` record. This design keeps the membership and generation model and removes the policy from the middle of it.

**The representation gap.** The `SnapShot` model carries `group_id` and `group_seq`, but `list_snapshots` does not surface either. A group snapshot appears in `sbctl snapshot list` as an ordinary snapshot, and the only way to tell that a snapshot belongs to a group, or which generation it is, is to parse the `repl_cg_` name. The consistency-group regression test has to do exactly that. Making group membership legible in the listing is a first-class goal of this design (§6), because a snapshot a user cannot identify as part of a group is a snapshot they cannot safely restore as part of one.

---

## 2. Goals and Non-Goals

### Goals

- A set of volumes snapshots as one crash-consistent generation, verified by hashed cross-volume data rather than by timestamps.
- Group membership is declared by a PVC label and requires no new simplyblock CRD.
- A group is born from its first member volume and deleted with its last, with no separate create or delete step for the common Kubernetes path.
- Members are colocated on one storage node and logical volume store, which the frozen group snapshot requires, and a volume that cannot be colocated fails creation loudly.
- Membership is one-way: a volume's membership window opens once, at creation or at a later join (§4.5), and closes permanently on removal, so generation math never reasons about gaps in one volume's history.
- The control plane represents a group snapshot as a listable generation, and every member snapshot names its group and generation, so a snapshot's group membership is answerable without parsing a name (§6).
- A group snapshot is restorable per member, and the restored set is crash-consistent because the source generation was frozen (§7).
- A member that leaves the group does not invalidate the generations that already contain it (§8).

### Non-Goals

- **Replication of a consistency group.** Cross-cluster replication and fail-over of a group are future work. This design leaves the `ConsistencyGroup` record independent of any replication policy so that work can attach later without re-shaping the group.
- **Backup of a consistency group.** S3 or object backup of a group's generations is future work, on the same independent record.
- **Per-member snapshot policies.** A generation is a property of the whole group, not of any single member.
- **A group-restore verb in the CSI driver.** The CSI specification has no group-restore verb, so the driver restores per member (§7.1). The single-operation restore is Kubernetes-native instead: a `VolumeGroupSnapshotOps` the operator reconciles into per-member restores (§7.4).
- **Ad-hoc groups over arbitrary volumes.** A group's members must share one logical volume store, so a label applied to volumes scattered across nodes cannot form a group. Placement is decided at provisioning (§4.2).
- **A simplyblock ConsistencyGroup CRD.** The group's Kubernetes identity is the label, and its lifecycle is driven by volume creation and deletion. A CRD would add a second source of truth for membership that the label already owns.

---

## 3. Architecture Overview

```
┌──────────────────────────────────────────────────────────────────────────┐
│                        Kubernetes Control Plane                           │
│                                                                           │
│   ┌──────────────────────────────┐   ┌─────────────────────────────────┐ │
│   │   CSI provisioner (spdkcsi)  │   │  CSI GroupController (spdkcsi)   │ │
│   │  1. read PVC label           │   │  advertises                     │ │
│   │     storage.simplyblock.io/  │   │  GROUP_CONTROLLER_SERVICE        │ │
│   │     consistency-group        │   │  CreateVolumeGroupSnapshot       │ │
│   │  2. pass consistency_group   │   │  DeleteVolumeGroupSnapshot       │ │
│   │     to volume create         │   │  GetVolumeGroupSnapshot          │ │
│   └──────────────────────────────┘   └─────────────────────────────────┘ │
│                                          ▲ driven by the csi-snapshotter  │
│                                          │ sidecar + VolumeGroupSnapshot   │
│  PVC label  storage.simplyblock.io/consistency-group                      │
│  VolumeGroupSnapshot / VolumeGroupSnapshotContent   (Phase 2)             │
│  materialized VolumeSnapshot per member, backref to the VolumeGroupSnapshot│
└──────────────────────────────────────────────────────────────────────────┘
              │ HTTP (webapi client, service-account bearer token)
┌─────────────▼──────────────────────────────────────────────────────────┐
│                        simplyblock Backend API                          │
│  POST   /api/v2/clusters/{id}/storage-pools/{pid}/volumes                │
│           body carries consistency_group  (ensure group, join, place)   │
│  POST   /api/v2/clusters/{id}/consistency-groups/{gid}/snapshots         │
│  GET    /api/v2/clusters/{id}/consistency-groups/{gid}/snapshots         │
│  DELETE /api/v2/clusters/{id}/consistency-groups/{gid}/snapshots/{seq}   │
│  GET    /api/v2/clusters/{id}/snapshots?consistency_group={gid}          │
└──────────────────────────────────────────────────────────────────────────┘
              │ JSON-RPC
┌─────────────▼──────────────────────────────────────────────────────────┐
│                        Storage node (SPDK)                              │
│  bdev_lvol_snapshot_group   one frozen snapshot per member (P0-1)       │
└──────────────────────────────────────────────────────────────────────────┘
```

**The label is the only membership source of truth.** The CSI provisioner reads it and passes it to the backend, which decides the group. Nothing in Kubernetes stores group membership separately, so there is no second source of truth to disagree with the backend.

**The operator serves two validating webhooks and reconciles one kind.** Membership is set by the provisioner at volume creation, and snapshots are taken by the CSI GroupController driven by the csi-snapshotter sidecar. One webhook on `VolumeGroupSnapshot` (§9.4) rejects, at admission, a selector which does not resolve to exactly one group's current membership. One webhook on `VolumeMigration` (§9.5) rejects, at admission, an attempt to migrate a consistency-group member off the group's pinned store, which the frozen group snapshot requires every member to share. The one kind the operator reconciles is `VolumeGroupSnapshotOps` (§7.4, Phase 3), which composes per-member restores into one apply. It creates PersistentVolumeClaims and is not in the snapshot data path.

**The persistent group versus the ephemeral VolumeGroupSnapshot.** Upstream Kubernetes has no persistent group: a `VolumeGroupSnapshot` selects PVCs by label at snapshot time, and the "group" is whatever the selector matched. simplyblock needs a *persistent* backend group, because `bdev_lvol_snapshot_group` requires every member on one logical volume store, and that placement must be arranged at provisioning, not discovered at snapshot time. So a `VolumeGroupSnapshot` in this design snapshots an *existing* backend group, and its selector must resolve to exactly the group's current membership (§9). This is the one place the design departs from the upstream model, and §11 plays the consequence through.

---

## 4. Group Lifecycle

### 4.1 Birth and membership at provisioning

A group is born from the first volume that carries the `storage.simplyblock.io/consistency-group` label. The CSI provisioner reads the label with the volume context that `--extra-create-metadata` already supplies, and passes `consistency_group=<name>` to the backend volume-create call (P0-3). Inside one atomic create the backend ensures the group exists, joins the volume, and enforces placement:

```
PVC labeled storage.simplyblock.io/consistency-group: db-group
   │ CSI CreateVolume, provisioner reads the label
   ▼
volume-create REST call carries consistency_group=db-group
   │
   ▼
backend, atomically inside volume create:
   first labeled volume  ← create the group, pin it to this volume's node
                           and logical volume store, open the member epoch
   later labeled volume  ← place on the pinned node (mandatory), share the
                           NVMe subsystem when possible (best effort),
                           open the member epoch
```

**Membership is established at creation.** As implemented today, a label added to a PVC after its volume exists does not join the volume to the group, because the join happens only in the create path. Phase 4 lifts this restriction: §4.5 specifies the later join and the label-removal detach, and what made them safe. Until it lands, the create path is the only join.

**A group is capped at 20 members.** The group snapshot freezes I/O across every member for one `bdev_lvol_snapshot_group` call, so an unbounded group would freeze arbitrarily many volumes at once and widen the all-or-nothing rollback surface. The backend caps a group at 20 open-epoch members (`MAX_CONSISTENCY_GROUP_MEMBERS`): a volume-create that would be the 21st member fails loudly, before the volume is created, rather than joining unbounded. A detached member frees its slot, since the cap counts only open epochs. The check runs at join, so it is enforced identically for the label path and the legacy policy path.

**Concurrent first volumes converge on one group.** Two volumes created at the same time with the same label must not create two groups. Ensure-group is idempotent by cluster and name (§10), and the volume that loses the race joins the group the winner created, under the winner's placement pin.

### 4.2 Placement is two-tier

The frozen group snapshot operates on one logical volume store, so every member must live on one lvstore on one node.

- **Node and logical volume store colocation is mandatory.** The first member pins the group. A later labeled volume is placed on the pinned node, and if it cannot be placed there the volume create fails. It does not join the group unpinned, and it does not land on another node, because the frozen group snapshot operates on one store and cannot reach a member placed off it.
- **NVMe subsystem colocation is best effort.** A member shares the group's subsystem when the StorageClass is namespaced (`max_namespace_per_subsys` greater than one) and the subsystem has a free namespace slot. When it does not, the member is placed on the pinned node in its own subsystem. Subsystem sharing is an efficiency, not a correctness requirement.

Every key this feature reads or writes uses the `storage.simplyblock.io/` prefix: the `storage.simplyblock.io/consistency-group` membership label and the node and logical volume store placement-pin annotations alike, so all of them sit in one family. Re-seating the existing `simplyblock.io/`-prefixed placement pins onto it is a deliberate one-time break of any manifest that sets the old keys.

### 4.3 Membership is one-way

A member's epoch opens at join, at creation today and additionally at a later label add once Phase 4 lands (§4.5), and closes permanently when the volume leaves the group. The same volume never rejoins. The backend records membership as `{joined_seq, removed_seq}` per volume, and `included_in_seq(lvol_id, seq)` decides whether a member belongs to a generation: `joined_seq <= seq` and (`removed_seq == 0` or `seq <= removed_seq`). A one-way rule keeps those windows unambiguous, and no member has more than one window to reason about.

Re-establishing a member is done by creating a new volume that carries the label, for example, a clone of the removed one. It joins as a new member with a fresh epoch under its own logical volume identity, at `last_group_seq + 1`, so earlier generations do not contain it. The generation math never sees a volume leave and return.

### 4.4 Death with the last member

A group lives exactly as long as its members. Removing the last member deletes the group record. What happens to the group's generations when a member leaves is the subject of §8, and it is the one place where a volume operation can widen into snapshot deletion, so the backend logs and events it.

### 4.5 Membership after provisioning (Phase 4 — Planned)

> **Update 2026-10-03 (co-location).** Group-wide migration, the pre-join
> live migration of a late joiner, create-time subsystem forcing and namespace
> moves between subsystems are specified in sbcli
> `docs/consistency-group-colocation.md`. In short: the control plane refuses a
> migration that would split a group and migrates a group's whole scope (every
> subsystem holding a member) through `.../consistency-groups/{g}/migration`;
> the CSI watcher turns a join refused for placement into a VolumeMigration to
> the pin and joins afterwards; the rebalancer skips group members; namespace
> moves and the node's dm-linear indirection are behind flags.


Phase 4 makes the membership label live for the volume's whole life rather than read once at creation. Adding `storage.simplyblock.io/consistency-group` to an existing PVC joins its volume to the named group, and removing the label detaches the volume in §8.2's sense: the epoch closes and every generation that contains the member stays restorable.

**What made this safe.** The group's subsystem-scoped operations reach every volume that shares a member's NVMe subsystem: a migration moves the whole subsystem (§9.5), and the frozen cut stalls a shared subsystem's I/O path as one unit. While a subsystem could hold volumes of more than one storage pool, only the create path could guarantee that a member's subsystem held nothing those operations must not touch, which is why membership was fixed at creation. The control plane now enforces subsystem and pool alignment as an invariant (P0-5): a shared subsystem belongs to exactly one pool, checked at lvol placement and again inside the transactional namespace-slot claim, so any volume in the group's pool sits in a subsystem wholly owned by that pool. A late join can therefore no longer entangle another pool's volumes in the group's freeze or migration scope, and the join reduces to the epoch bookkeeping the backend already has.

**A late join passes exactly the checks the create path enforces, and it moves nothing.**

- The volume must already be on the group's pinned node and logical volume store (§4.2). A volume placed elsewhere is refused, and a join never migrates a volume to satisfy the pin.
- The volume must be in the group's storage pool.
- The group must be below its 20-member cap (§4.1).
- The volume must have no closed epoch in this group: the one-way rule (§4.3) holds, a removed member is refused, and re-establishment stays the labeled-clone path.

The epoch opens at `last_group_seq + 1`, so generations taken before the join do not contain the volume, the same arithmetic as a labeled clone joining (§4.3).

**The CSI driver relays the label, and the backend decides.** The CSI controller, which already reads the label at provisioning, gains a PVC watcher that reconciles label state to backend membership through the members endpoint (§10): label present and the volume not a member means join, and label absent and the volume a current member means detach. The CSI specification has no verb for a label change, so the watcher is a Kubernetes informer in the driver's controller process, beside the provisioner, not a new CSI RPC. The label remains the only membership source of truth (§3). The watcher never writes the label, and it holds no membership state of its own. A refused join leaves the label in place and surfaces the reason as a Warning event on the PVC, repeated on each reconcile while the mismatch stands, because a label that silently does nothing is indistinguishable from a stalled controller.

**Interplay with the selector checks.** As implemented today, a label added late is permanent drift and §11.6's refusal is the end state. Under Phase 4 the same situation is transient reconciliation lag: the webhook (§9.4) and GroupController (§9.2) checks are unchanged, a snapshot taken inside the lag window is still refused, and it succeeds once the watcher has converged membership to the labels.

---

## 5. Snapshotting a Consistency Group

### 5.1 A snapshot is one generation

A group snapshot freezes I/O across every current member, snapshots them all with one `bdev_lvol_snapshot_group` call, and unfreezes. It produces one **generation**: a `group_seq` value stamped on every member snapshot taken, so the set is identifiable and mutually crash-consistent. The operation is all-or-nothing: a failure anywhere unfreezes and rolls back the partial snapshots, and the generation counter does not advance.

The generation is identified as `{group_uuid}:{group_seq}`. Each member snapshot carries `group_id` (the group) and `group_seq` (the generation), which is what §6 surfaces.

**Preconditions, checked before the freeze.** A group snapshot first verifies that every current member is online and on the pinned store. If any member is offline, in an error state, or off the store, the snapshot is refused with an error naming the members at fault, and no generation is taken. Prechecking is better than leaning on the all-or-nothing rollback: it avoids freezing I/O across the healthy members for a snapshot that one unhealthy member had already doomed, and it produces a precise error rather than a mid-sequence RPC failure. This check runs at snapshot time, not at `VolumeGroupSnapshot` admission, because member health is volatile: a member can go offline between admission and the snapshot, so health is the backend's to verify when it acts, unlike the more stable membership the webhook checks at creation (§9.4).

### 5.2 Membership at snapshot time

A snapshot includes exactly the members whose epoch is open at the current `group_seq`. A late joiner that joined at generation 5 is absent from generations 1 through 4, and a member removed at generation 7 is absent from generation 8 onward. The snapshot is a faithful cut of the membership as it stands, no more and no less.

### 5.3 The Kubernetes path (Phase 2)

A `VolumeGroupSnapshot` is the Kubernetes representation of one group snapshot:

1. The user creates a `VolumeGroupSnapshot` naming a class and a label selector on `storage.simplyblock.io/consistency-group`.
2. The snapshot-controller resolves the selector to bound PVCs, creates a `VolumeGroupSnapshotContent` with the resolved volume handles, and binds the two.
3. The csi-snapshotter sidecar calls the CSI `CreateVolumeGroupSnapshot` with the handles.
4. The CSI GroupController verifies the handle set equals the group's current membership, takes one generation through the backend (§9, §10), and returns `group_snapshot_id = {group_uuid}:{group_seq}` together with one `{snapshot_id, source_volume_id, ready}` per member.
5. The sidecar writes that response into the `VolumeGroupSnapshotContent` **status**, which is where the generation first appears: `status.volumeGroupSnapshotHandle = {group_uuid}:{group_seq}` is the durable record of which generation this snapshot represents, and `status.volumeSnapshotHandlePairList` records each member's snapshot handle against its source volume handle. At creation (step 2) the content held only the source volume handles, because the generation did not exist yet; it is assigned by the backend during the take (step 4) and lands here. This is the field a later `Get` or `Delete` reads to name the generation (§9.3).
6. The snapshot-controller materializes one `VolumeSnapshot` and `VolumeSnapshotContent` per member from those handle pairs, each carrying `status.volumeGroupSnapshotName` back to the group snapshot.

The result is one `VolumeGroupSnapshot` that stores its generation in `status.volumeGroupSnapshotHandle` once the take completes, one backend generation, and one `VolumeSnapshot` per member. The materialized per-member `VolumeSnapshot` objects are what a restore consumes (§7).

---

## 6. Representing Group Snapshots in the Control Plane

This is the section the current code does not address, and the one a user feels first.

### 6.1 The gap today

The `SnapShot` model carries `group_id` and `group_seq`, and `create_group_snapshot` stamps both. But `list_snapshots` builds a display dict with `UUID`, `Name`, `LVol ID`, `Base Snapshot`, `Clones`, `Status`, and a few more, and **neither `group_id` nor `group_seq` is among them**. In `sbctl snapshot list`, a group snapshot is indistinguishable from an ordinary one, and the only signal of membership is the `repl_cg_<group8>_<seq>_<lvol8>_<ts>` name. A representation that requires parsing a name is a representation that breaks the moment the name format changes, and it is invisible to `--json` consumers that read fields.

### 6.2 Surface the group on every snapshot

`list_snapshots` and `snapshot get` gain the group fields the model already holds:

- `group_id`: the consistency group the snapshot belongs to, empty for an ordinary snapshot.
- `group_seq`: the generation, zero for an ordinary snapshot.

In the human table these render as one `Group` column (the group's short id or name) and one `Gen` column, shown only when any snapshot in the listing carries a group. In `--json` they are always present, so a consumer reads a field rather than a name. `snapshot list` gains a `--consistency-group <id>` filter, so a caller can list exactly one group's snapshots without client-side name matching.

### 6.3 Represent the generation, not only the member snapshot

A per-snapshot `group_seq` answers "which generation is this member snapshot," but an operator also asks "what generations does this group have, and is each one complete." A group-scoped listing answers that:

`GET /api/v2/clusters/{id}/consistency-groups/{gid}/snapshots` returns one row per generation: the `group_seq`, the creation time, the expected member count (from `included_in_seq` over the membership at that `group_seq`), the present member count, and per-member `{lvol_id, snapshot_id, ready}`. A generation whose present count is below its expected count is incomplete (a member snapshot was pruned or its volume hard-deleted, §8), and the listing says so rather than leaving it to be discovered at restore time.

This is the *historical* view, one entry per generation. Its live counterpart is the current-membership listing, `GET /api/v2/clusters/{id}/consistency-groups/{gid}/members` (§10), which returns the volumes that are members right now, each with its epoch and placement. The two answer different questions: the generation listing says which members a past snapshot contains, and the member listing says which volumes a new snapshot would contain. Together, they are what a restore or a fresh snapshot is planned against.

### 6.4 The Kubernetes representation

On the Kubernetes side, one generation is one `VolumeGroupSnapshot`, and `status.volumeGroupSnapshotHandle` on its `VolumeGroupSnapshotContent` is `{group_uuid}:{group_seq}` once the take completes (it is empty at creation, before the generation exists). The per-member `VolumeSnapshotContent` objects carry each member's snapshot handle, and `status.volumeSnapshotHandlePairList` maps each source volume handle to its member snapshot. A user reading `kubectl get volumegroupsnapshot` sees the generation as one object, and `kubectl get volumesnapshot -l ...` sees its members, each backref'd by `status.volumeGroupSnapshotName`. The Kubernetes and control-plane representations agree by construction, because both are derived from the same `group_id` and `group_seq`.

---

## 7. Cloning a Consistency Group

### 7.1 Restore is per member

The CSI specification has no group-restore verb. A `VolumeGroupSnapshot` materializes one `VolumeSnapshot` per member (§5.3), and each is an ordinary `dataSource` for a new PVC. Cloning a group is therefore N per-member clones, one for each member snapshot of one generation. Restoring a group's members individually is what the CSI specification defines, and it is the primitive every other restore path composes. The single-operation form is `VolumeGroupSnapshotOps` (§7.4), which drives exactly these per-member restores from one applied object.

The restored set is crash-consistent without any group machinery, because the source generation was one frozen cut. The clones do not need to be a group to be mutually consistent. They need to be a group only if the user intends to keep snapshotting them together going forward.

### 7.2 The clones form a new group only if labeled

If the restore PVCs carry `storage.simplyblock.io/consistency-group: <new-name>`, they birth a new group at provisioning (§4.1), pinned to wherever the first restored volume lands, with fresh epochs. If they are unlabeled, they are independent volumes that happen to be mutually consistent. The design does not couple the two: restoring the data and forming a new group are separate decisions.

A subtlety the user must know: a *new* group must satisfy the mandatory placement rule (§4.2), so a group-forming restore has to place all its clones on one node and store. A restore that only wants the consistent data, with no intent to re-snapshot as a group, should leave the PVCs unlabeled and avoid that constraint.

### 7.3 The headless convenience

Because the group is a first-class control-plane object, `sbctl` offers a single-call group clone: `sbctl consistency-group clone <gid> <seq> --into <new-name>` loops over the generation's member snapshots, clones each into a new volume, and optionally forms a new group from the clones. It operates on backend volumes directly, with no Kubernetes objects involved. Its Kubernetes counterpart is the `VolumeGroupSnapshotOps` restore (§7.4), which produces PersistentVolumeClaims instead.

### 7.4 Single-operation restore: `VolumeGroupSnapshotOps` (Phase 3)

`VolumeGroupSnapshotOps` is the Ops kind for a `VolumeGroupSnapshot`: a one-shot, namespaced operation that names one group snapshot in its own namespace and an action to perform on it. The one action this design defines is `Restore`. The operator reconciles the object to completion and records the result, after which the object is inert, in the way of every other `Ops` kind in this API group. The full type is Appendix A. The fields the mechanism turns on are:

```yaml
apiVersion: storage.simplyblock.io/v1alpha2
kind: VolumeGroupSnapshotOps
metadata:
  name: restore-db-gen4
  namespace: prod
spec:
  volumeGroupSnapshotRef: db-group-gen4
  action: Restore
  restore:
    namePrefix: restored
    consistencyGroup: db-group-restored
```

**The restore composes §7.1, and adds nothing beneath it.** The controller resolves the target `VolumeGroupSnapshot`, enumerates the member `VolumeSnapshot` objects backref'd to it (§5.3), and creates one PersistentVolumeClaim per member, each with that member's snapshot as its `dataSource`. It then waits for every claim to bind and reports the outcome. There is no new CSI verb and no new backend endpoint: the backend sees N ordinary per-member clones, and the restored set is crash-consistent for the §7.1 reason, because the source generation was one frozen cut.

**Claim naming is derived, not enumerated.** Each restored claim is named `<namePrefix>-<source PVC name>`, with the source name read from the member snapshot's `spec.source.persistentVolumeClaimName`. `namePrefix` defaults to the operation's own name. Every restored claim carries `storage.simplyblock.io/volume-group-snapshot-ops: <operation name>`: the ownership mark is what distinguishes an idempotent re-create on a later pass from a collision with a claim the operation does not own, and it is the key the controller's claim watch maps bind events back through. A derived name that collides with a foreign claim fails the operation, naming the claim, and leaves the claims already created in place: claims are user-visible objects, and a half-restore the user can see and delete is better than one silently retried into a different shape.

**Group formation stays a separate decision (§7.2).** When `spec.restore.consistencyGroup` is set, every restored claim carries `storage.simplyblock.io/consistency-group: <value>`, so the clones birth a new group at provisioning under the mandatory placement rule. When it is empty, the clones are independent, mutually consistent volumes. The field changes only the labels the controller stamps on the claims it creates. The group mechanics are §4.1's, unchanged.

**An incomplete generation fails the restore by default.** The controller compares the member snapshots it found against the generation's expected count (§6.3, read through the group-scoped listing) and fails the operation naming the missing members, because a partial set restored silently is the failure §8.3 exists to prevent. Setting `spec.restore.enablePartialRestore` restores the members the generation still has, and the status reports how many of the expected members were produced.

**Existence is admission's, readiness is the controller's.** A validating webhook on create resolves `volumeGroupSnapshotRef` and rejects the object when no such `VolumeGroupSnapshot` exists in the namespace, since the reference is immutable and an unresolvable one would park the object in a terminal error for its whole life. A target that exists but is not yet `ReadyToUse` is admitted, and the controller holds in `Pending` with an event until it becomes ready.

**The spec is immutable in its entirety**, target, action, and parameters, enforced by CEL rather than by comment: the object is a request, and a request that can be rewritten while it runs is a different request. The target is an external kind, so the `activeOpsRef` lock the entity-paired `Ops` kinds use has no status to live in. Two concurrent restores of one generation are independent by construction, since clones share nothing, and a claim-name collision fails the later operation.

---

## 8. Membership Changes and Snapshot Validity

This section answers the question directly: does a volume leaving the group invalidate the snapshots that already contain it? The answer is no, with one action that is the exception, and the section is precise about which.

### 8.1 Prior generations are immutable cuts

A generation is a snapshot of the membership as it stood at that `group_seq`. When member V leaves at generation k (`removed_seq = k`), `included_in_seq` still reports V as present in generations 1 through k and absent from k+1 onward. Generations 1 through k remain valid, immutable, crash-consistent cuts that include V. Restoring generation 3 recreates every member the group had at generation 3, V among them. Leaving does not reach back and alter history.

### 8.2 Detach preserves history; delete is the exception

The one action that can invalidate a prior generation is deleting the member's snapshot data, and that turns on how the volume leaves:

- **Detach (leave the group, keep the volume).** The member's epoch closes, and its snapshots in prior generations are untouched. Every generation that contained the member stays fully restorable. This is the history-preserving exit, and it is what "a volume leaves the group" should mean by default.
- **Delete the volume.** Deleting a member volume must not silently delete the group snapshots that prior generations depend on. In SPDK a snapshot is a read-only blob with its own identity, so the member's group snapshots can outlive the volume, and prior generations stay restorable. The backend must therefore preserve a member's group snapshots when the volume is deleted, and only a deliberate delete of the generation itself (§10) removes them. A volume delete that also destroyed its group snapshots would silently invalidate every prior generation the member belonged to, which is the one data-loss path this section exists to forbid.

### 8.3 Incomplete generations are reported, not hidden

If a member's snapshot in some generation is gone (pruned, or its volume hard-deleted under a policy that did not preserve it), that generation is incomplete: restoring it produces fewer volumes than the membership at that `group_seq` calls for. The group-scoped listing (§6.3) reports the present count against the expected count, and a restore of an incomplete generation warns rather than silently returning a partial set. The membership epochs are what make "expected" computable: the listing knows exactly which members a generation should have.

### 8.4 Members are excluded from migration

> **Update 2026-10-03: superseded for whole groups.** Group-wide migration, the pre-join
> live migration of a late joiner, create-time subsystem forcing and namespace
> moves between subsystems are specified in sbcli
> `docs/consistency-group-colocation.md`. In short: the control plane refuses a
> migration that would split a group and migrates a group's whole scope (every
> subsystem holding a member) through `.../consistency-groups/{g}/migration`;
> the CSI watcher turns a join refused for placement into a VolumeMigration to
> the pin and joins afterwards; the rebalancer skips group members; namespace
> moves and the node's dm-linear indirection are behind flags.


A group's members are pinned to one logical volume store (§4.2), so a member that moved off the store would break the frozen group snapshot. For now, the design excludes consistency-group members from volume migration entirely, and it does so at two layers. The operator's validating webhook on `VolumeMigration` (§9.5) declines the request at `kubectl apply` when the target PV's backing volume is a group member, so the operator never even starts the migration. The backend refusing to migrate a group member is the last line of defense behind it, catching any migration reached by a path the webhook does not cover. Between the two, a group's placement stays fixed for its life and the frozen-snapshot invariant holds by construction rather than being checked after the fact. This is the conservative first cut, and it keeps the feature simple while the group model settles.

Migrating a whole group as a unit, moving the shared placement pin together so every member stays colocated, is a later option and is Open Question 2. The §12 failure path, a member found off the pinned store at snapshot time, stays as defense in depth against a member moved by some path other than migration (a node-failure recovery, say), because a group snapshot must fail loudly rather than freeze an inconsistent subset.

### 8.5 Orphaned Kubernetes snapshots

When a member PVC is deleted, the materialized `VolumeSnapshot` objects that reference it in prior generations are orphaned from their source PVC but remain valid, pre-provisioned snapshot objects, and they stay restorable. This mirrors ordinary `VolumeSnapshot` behavior, where a snapshot outlives its source claim.

---

## 9. CSI GroupController

### 9.1 The service

`spdkcsi` gains the CSI GroupController service, advertising `GROUP_CONTROLLER_SERVICE` and the `CREATE_DELETE_GET_VOLUME_GROUP_SNAPSHOT` capability, and implementing `CreateVolumeGroupSnapshot`, `DeleteVolumeGroupSnapshot`, and `GetVolumeGroupSnapshot`. The driver advertises no group capability today (`ControllerGetCapabilities` returns the per-volume set), so this is new.

### 9.2 Selector must equal membership

`CreateVolumeGroupSnapshot` receives the volume handles the snapshot-controller resolved from the label selector. Because the backend group is persistent and placement-pinned (§3), the driver does not snapshot whatever the selector matched. It resolves the group from the handles, and it verifies the handle set equals the group's current membership. A selector that resolves to a set differing from the membership is refused with `FAILED_PRECONDITION`, because snapshotting a set the group does not represent would produce a generation that is not a faithful cut of the group. This is the last line of defense, not the first: the admission webhook (§9.4) already validates membership at `kubectl apply`, so most bad selectors never reach here. What reaches this check is the narrow window the webhook admitted through: the backend was unreachable at admission and the webhook failed open, or the membership changed between admission and the snapshot (a member removed in the interim). The GroupController re-checks authoritatively at snapshot time because membership is mutable (§4.1), and Open Question 1 is whether `FAILED_PRECONDITION` is the desired handling for that residue.

### 9.3 The mapping

`CreateVolumeGroupSnapshot` maps to the backend take-generation call and returns `group_snapshot_id = {group_uuid}:{group_seq}` plus one `{snapshot_id, source_volume_id, ready, creation_time}` per member. `DeleteVolumeGroupSnapshot` maps to the delete-generation call. `GetVolumeGroupSnapshot` maps to the group-scoped generation read (§6.3). Delete must treat a missing group or generation as success, because a group deleted with its last member leaves `VolumeGroupSnapshot` objects that later delete against nothing.

### 9.4 Admission webhook: fail fast at creation

The GroupController check in §9.2 runs after the snapshot-controller has resolved the selector and bound a `VolumeGroupSnapshotContent`, so a `VolumeGroupSnapshot` that can never be snapshotted still gets created and then sits in an error state a user has to notice. A validating webhook on `VolumeGroupSnapshot` create, served by the operator, moves the verdict to `kubectl apply`, so an object that cannot be snapshotted is never created. It makes two checks, with two dispositions.

**The label check, static and fail-closed.** The webhook resolves the selector to the PVCs in the namespace and rejects the object unless every one carries the same non-empty `storage.simplyblock.io/consistency-group` value. This is a pure Kubernetes read of PVC labels, with no backend dependency, so it fails closed: a selector that spans groups, matches an unlabeled PVC, or matches nothing is rejected outright, naming the offending PVCs.

**The membership check, backend and fail-open.** The webhook then resolves the group by its label value (`GET .../consistency-groups?name={name}`), reads its current members (`GET .../consistency-groups/{gid}/members`, §10), maps each selected bound PVC to its lvol through the volume handle on its `PersistentVolume`, and rejects the object unless the selected set equals the group's current membership exactly. This is what lets the webhook refuse a snapshot that would fail in the GroupController, at creation instead of after. It fails open: when it cannot determine membership (the backend is unreachable, or a selected PVC is not yet bound so its lvol is unknown), it admits the object rather than blocking every `VolumeGroupSnapshot` on a backend blip, and the GroupController is the backstop.

**Why the GroupController check remains (§9.2).** Membership is mutable and point-in-time (§4.1), so a member can be removed between admission and the actual snapshot, and the webhook can fail open. The GroupController therefore re-checks the handle set against the group's membership authoritatively at snapshot time. The webhook is the fast path that catches the common mistake at `kubectl apply`, and the GroupController is the last line that catches the narrow window the webhook admitted through.

The webhook needs `list` on `persistentvolumeclaims`, `get` on `persistentvolumes`, a `ValidatingWebhookConfiguration` targeting `volumegroupsnapshots`, and the operator's existing serving certificate. The operator serves this webhook but reconciles nothing in this design (§3): it is admission-only and not in the snapshot data path.

### 9.5 Admission webhook: a consistency-group member cannot be migrated

Migration excludes group members (§8.4), and the operator enforces that at admission rather than leaving it to the backend alone. A validating webhook on `VolumeMigration` create resolves the object's `spec.pvName` to its backing lvol through the volume handle on the `PersistentVolume`, asks the backend whether that lvol is a consistency-group member (`GET .../volumes/{id}` returns its `group_id`), and rejects the create when it is, naming the volume and its group. The operator therefore never starts a migration that would move a member off its group's pinned store, so a doomed `VolumeMigration` is refused at `kubectl apply` instead of running until the backend aborts it partway.

Because a migration moves the whole NVMe subsystem, every sibling volume sharing it moves too (§10 status `memberCount`), so the webhook rejects the create when the named volume or any sibling in its subsystem is a group member. It fails open the same way §9.4 does: when it cannot determine membership because the backend is unreachable, it admits the object, and the backend refusal is the backstop.

The webhook needs `get` on `persistentvolumes`, a `ValidatingWebhookConfiguration` targeting `volumemigrations`, and the operator's existing serving certificate. Migrating a whole group as a unit, moving the shared pin together so every member stays colocated, is a later option and is Open Question 2, at which point this webhook admits a group migration that keeps the members colocated rather than refusing it outright.

---

## 10. Backend API Requirements

The driver and `sbctl` reach the backend over HTTP. Every endpoint is scoped to a cluster.

| Method   | Endpoint                                                         | Notes                                                                                                                                                                                                                               |
|----------|------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `POST`   | `/api/v2/clusters/{id}/storage-pools/{pid}/volumes`              | Existing create, extended with a `consistency_group` field: ensure the group, join the volume, enforce placement, all atomically. Ensure-group is idempotent by cluster and name.                                                   |
| `GET`    | `/api/v2/clusters/{id}/consistency-groups?name={name}`           | Resolve a group by name. Returns the group summary: its id, its pinned placement, and its current member count, or empty when no such group exists. The full member list is the `/members` endpoint below.                          |
| `GET`    | `/api/v2/clusters/{id}/consistency-groups/{gid}/members`         | List the group's current member volumes: per member the `lvol_id`, its epoch `{joined_seq, removed_seq}`, its node and store, and its online status. The live-membership counterpart of the per-generation snapshot listing (§6.3). |
| `GET`    | `/api/v2/clusters/{id}/storage-pools/{pid}/volumes/{vid}`        | Existing volume read, extended to surface `group_id` (and `group_seq`) on the volume record. The migration webhook (§9.5) uses it to decide whether a volume is a consistency-group member.                                         |
| `POST`   | `/api/v2/clusters/{id}/consistency-groups/{gid}/snapshots`       | Take one generation. Returns `{group_seq, members: [{lvol_id, snapshot_id}]}`. Idempotent by an external snapshot name the sidecar supplies: a retry returns the existing generation.                                               |
| `GET`    | `/api/v2/clusters/{id}/consistency-groups/{gid}/snapshots`       | List generations: per generation the `group_seq`, creation time, expected and present member counts, and per-member `{lvol_id, snapshot_id, ready}` (§6.3).                                                                         |
| `GET`    | `/api/v2/clusters/{id}/consistency-groups/{gid}/snapshots/{seq}` | Read one generation's readiness and member snapshot handles.                                                                                                                                                                        |
| `DELETE` | `/api/v2/clusters/{id}/consistency-groups/{gid}/snapshots/{seq}` | Delete one generation and all its member snapshots atomically. Never deletes the group.                                                                                                                                             |
| `DELETE` | `/api/v2/clusters/{id}/consistency-groups/{gid}/members/{lvid}`  | Detach a member, closing its epoch one-way. Preserves the member's snapshots in prior generations (§8.2).                                                                                                                           |
| `POST`   | `/api/v2/clusters/{id}/consistency-groups/{gid}/members`         | Phase 4, not yet provided: join an existing volume, body `{lvol_id}`. Validates the pinned placement, the pool, the member cap, and the one-way rule (§4.5). Idempotent: joining a current member returns success.                  |
| `GET`    | `/api/v2/clusters/{id}/snapshots?consistency_group={gid}`        | The per-snapshot listing (§6.2), extended with `group_id` and `group_seq` on every row and a group filter.                                                                                                                          |

The group-birth path is the volume-create field, not a separate call, so a volume joins its group in the same operation that creates it. Ensure-group idempotency by cluster and name is what lets concurrent first volumes converge (§4.1). The member-add endpoint is the one Phase 4 addition, and it is this design's external blocker for §4.5: the detach endpoint already exists, so the label watcher's remove path has a surface today while its join path does not.

---

## 11. Scenarios

Each scenario is played through against the model above. Where another implementation informs the design, it is named.

### 11.1 Snapshot a healthy group

A `db-group` has three members on one store, all online. A `VolumeGroupSnapshot` selects them. The GroupController verifies the three handles equal the membership, the backend precheck (§5.1) confirms all three are healthy, and it takes generation 4, returning three member snapshots stamped `group_seq = 4`. The snapshot-controller materializes three `VolumeSnapshot` objects. `sbctl snapshot list --consistency-group db-group` shows three rows at `Gen 4`, and the group-scoped listing shows generation 4 with present three of expected three. This is the happy path, and it is what the regression test's hashed writer verifies for crash consistency. Its negative counterpart, an unhealthy member, is §11.8.

### 11.2 Clone the group from generation 4

The user creates three PVCs, each `dataSource` a member `VolumeSnapshot` of generation 4. The three clones are mutually crash-consistent because generation 4 was one frozen cut. If the PVCs are labeled `db-group-restored`, they form a new group pinned wherever the first clone lands; if unlabeled, they are three consistent but independent volumes. There is no single group-restore call in Kubernetes, per the CSI specification. The headless `sbctl consistency-group clone db-group 4 --into db-group-restored` is the one-call alternative.

### 11.3 A member leaves after generation 4

Member V is detached at generation 5 (`removed_seq = 5`). Generation 4 still lists three members including V and stays fully restorable. Generation 6, taken after the detach, lists two members. Nothing about generation 4 changed. If instead V's volume is deleted, V's generation-4 snapshot is preserved (§8.2), so generation 4 remains complete and restorable. The group-scoped listing shows generation 6 with expected two, present two, and generation 4 with expected three, present three.

### 11.4 A member is hard-deleted without preserving its snapshots

This is the forbidden path (§8.2), included to show what the design prevents. If a volume delete also destroyed the member's group snapshots, generation 4 would drop to present two of expected three, and a restore of generation 4 would silently return two volumes for a three-volume application. The design forbids the volume delete from destroying group snapshots, and the group-scoped listing reports any incompleteness that arises another way rather than hiding it.

### 11.5 Partial failure during a group snapshot

`bdev_lvol_snapshot_group` fails on the third member. The backend unfreezes, rolls back the two snapshots already taken, and does not advance `group_seq`. No partial generation exists, and the `VolumeGroupSnapshot` reports not-ready with the error. This all-or-nothing contract is what the CSI group-snapshot requirement demands, and the existing `create_group_snapshot` already implements the rollback.

### 11.6 Selector drift

A user labels a fourth PVC `db-group` after its volume was created. Because membership is established only at creation today (§4.1), the volume is not a group member, but the `VolumeGroupSnapshot` selector now matches four PVCs. The GroupController finds the handle set does not equal the three-member group and refuses with `FAILED_PRECONDITION` (§9.2) rather than snapshotting a four-way set the group does not represent. The fix is to remove the stray label, or to have created the fourth volume with the label so it is a real member. Under Phase 4 this scenario converges instead of standing: the label watcher joins the fourth volume when it passes the §4.5 checks, and the refusal only covers the reconciliation lag window (§11.9).

### 11.9 A volume joins and leaves after provisioning (Phase 4)

A `db-group` has three members. A fourth volume, created earlier without the label in the same pool and on the pinned node, gains the label. The watcher joins it, the epoch opens at `last_group_seq + 1`, and the next generation contains four members while every earlier generation still lists three. Later the label is removed from one member: the watcher detaches it, the epoch closes, the next generation contains three members, and every generation taken while it was a member stays complete and restorable (§8.2). If the label is then re-added to the detached volume, the join is refused under the one-way rule (§4.3), the Warning event on the PVC names the closed epoch, and re-establishment is a labeled clone. If instead the label is added to a volume on another node, the join is refused naming the pinned placement, and the volume is never moved to satisfy it.

### 11.7 A member cannot be migrated

An operator applies a `VolumeMigration` to move member V to another node. The operator's admission webhook (§9.5) resolves V to its backing lvol, finds it is a consistency-group member, and rejects the create at `kubectl apply`, naming V and its group, so no `VolumeMigration` object is created and the operator never starts the move. Were the request to reach the backend by some path the webhook does not cover, the backend refusing to migrate a group member is the last line of defense behind it (§8.4). Either way the group's placement stays fixed, so every generation can always be frozen on one store. Migrating a whole group as a unit is a later option (Open Question 2).

### 11.8 An unhealthy member blocks the snapshot

One member of `db-group` is offline: its node is down, or its lvol is in an error state. A `VolumeGroupSnapshot` is created, and its selector still matches the three member PVCs, so the membership check passes. The backend precheck (§5.1) then finds the offline member, refuses the snapshot with an error naming it, and takes no generation. Crucially, no I/O is frozen across the two healthy members, because the check runs before the freeze, so a doomed snapshot never disturbs a running application. The `VolumeGroupSnapshot` reports not-ready with the error, and a retry succeeds once the member is back online. This is the negative counterpart of §11.1, and it is where the health precheck earns its place: without it, the snapshot would freeze all three members, fail on the offline one mid-sequence, and roll back, having stalled I/O on the healthy two for nothing.

---

## 12. Failure Modes and Fallback

| Failure                                                                                                               | Detection                                 | Behavior                                                                                                                                                                                                                                       |
|-----------------------------------------------------------------------------------------------------------------------|-------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| A labeled volume cannot be placed on the group's pinned node                                                          | Backend rejects the volume create         | The `CreateVolume` fails, the PVC stays Pending with the backend error surfaced through the provisioner. The volume does not join the group unpinned.                                                                                          |
| A labeled volume would exceed the group's 20-member cap                                                               | Backend rejects the volume create         | The `CreateVolume` fails before the volume is created, the PVC stays Pending with the cap error; the group stays at its cap (§4.1).                                                                                                            |
| A `VolumeGroupSnapshot` selector does not resolve to one group's current membership                                   | Admission webhook, at creation            | Rejected at `kubectl apply` (§9.4): the label check fails closed, the membership check fails open. No `VolumeGroupSnapshotContent` is created.                                                                                                 |
| The webhook admitted (backend down at admission, or membership changed after) and the set no longer equals membership | GroupController, at snapshot time         | `FAILED_PRECONDITION`, the snapshot is refused. No partial generation is taken (§9.2).                                                                                                                                                         |
| A member is off the pinned store at snapshot time                                                                     | Backend finds a member on another store   | The group snapshot fails loudly. No generation is taken (§8.4).                                                                                                                                                                                |
| A member is offline or in an error state at snapshot time                                                             | Backend health precheck before the freeze | The snapshot is refused with an error naming the unhealthy member. No I/O is frozen and no generation is taken (§5.1). A retry succeeds once it recovers.                                                                                      |
| `bdev_lvol_snapshot_group` fails mid-group                                                                            | The RPC returns an error                  | Unfreeze, roll back partial snapshots, do not advance `group_seq`. All-or-nothing (§11.5).                                                                                                                                                     |
| A generation is incomplete (a member snapshot is gone)                                                                | Present count below expected count        | The group-scoped listing reports it, and a restore of that generation warns rather than returning a partial set (§8.3).                                                                                                                        |
| A `VolumeGroupSnapshot` is deleted after its group is gone                                                            | GroupController resolves no group         | Delete returns success. A missing handle is not an error, matching CSI snapshot-delete semantics.                                                                                                                                              |
| An operator applies a `VolumeMigration` that would move a consistency-group member                                    | Admission webhook, at creation            | Rejected at `kubectl apply` (§9.5): the webhook resolves the PV to a group member and declines, naming the volume and its group. No `VolumeMigration` is created. The backend refusal is the backstop for any path the webhook does not cover. |
| Phase 4: a label is added to a volume off the pinned store, in another pool, over the cap, or with a closed epoch     | Backend rejects the member add            | The join is refused and the volume is never moved (§4.5). The label stays, and the watcher emits a Warning event on the PVC on each reconcile until the label is removed or the precondition clears.                                           |
| Phase 4: the backend is unreachable while the watcher reconciles a label change                                       | HTTP error from the members endpoint      | Requeue with backoff. Join and detach are idempotent (§10), so a retry after a partial success converges, and the selector checks refuse any snapshot taken before convergence (§4.5).                                                         |

Every path degrades to a defined state: a failed create leaves a Pending PVC, a refused snapshot leaves no generation, and an incomplete generation is reported rather than silently restored short.

---

## 13. Observability

**Baseline.** Group snapshots are a control-plane operation, and the group metrics below are the backend's to export. The one operator reconciler in this design is the `VolumeGroupSnapshotOps` controller (§7.4), whose events and metric follow.

### Kubernetes Events

The Kubernetes-visible object of a snapshot is the `VolumeGroupSnapshot`, and the snapshot-controller and csi-snapshotter already emit the standard snapshot events on it (creating, ready, error). The one event worth ensuring the driver surfaces is the selector-mismatch refusal, so a `FAILED_PRECONDITION` is legible on the `VolumeGroupSnapshot` rather than only in the sidecar log.

The restore controller's events land on the `VolumeGroupSnapshotOps` object, one reason per condition, with the message naming the specifics:

| Event             | Type    | Emitted when                                                                                                                                            |
|-------------------|---------|---------------------------------------------------------------------------------------------------------------------------------------------------------|
| `RestoreBlocked`  | Warning | The restore cannot proceed and the reason is actionable: the target is not `ReadyToUse`, the generation is incomplete, or a derived claim name collides |
| `RestoreComplete` | Normal  | Every restored claim is bound and the phase is `Succeeded`                                                                                              |

### Prometheus Metrics

| Metric                                                 | Labels              | Description                                                                                                                                                               |
|--------------------------------------------------------|---------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `simplyblock_consistency_group_members`                | `cluster`, `group`  | Gauge of current member count per group.                                                                                                                                  |
| `simplyblock_consistency_group_generation`             | `cluster`, `group`  | Gauge of the latest `group_seq` per group.                                                                                                                                |
| `simplyblock_consistency_group_snapshot_total`         | `cluster`, `result` | Counter of group snapshot outcomes, `result` one of `taken`, `precondition_failed`, `rolled_back`.                                                                        |
| `simplyblock_consistency_group_incomplete_generations` | `cluster`, `group`  | Gauge of generations whose present member count is below their expected count.                                                                                            |
| `simplyblock_operator_group_restore_total`             | `result`            | Counter of `VolumeGroupSnapshotOps` restore outcomes, `result` one of `succeeded`, `failed`. Operator-exported (§7.4). Every other metric in this table is the backend's. |

`simplyblock_consistency_group_incomplete_generations` is the load-bearing one: a value above zero is a generation that will restore short, which is the silent failure §8 exists to prevent, so it is the alert. The `precondition_failed` result on the snapshot counter is the second signal, catching selector drift and migration hazards before a user notices a refused snapshot.

---

## 14. Testing Strategy

Full scenario matrix, coverage status, and hand-off test concepts: [`tests/test-plan-consistency-groups.md`](../tests/test-plan-consistency-groups.md)

- **Unit:** the membership epoch math (`included_in_seq` over join and remove at various generations), the group-scoped listing's expected-versus-present computation, the GroupController's selector-equals-membership check, and the `VolumeGroupSnapshotOps` controller's claim derivation (naming, labels, and the incomplete-generation gate) against a fake client, all without a cluster.
- **Integration:** the CSI GroupController against a mock backend and the snapshot-controller under `envtest`, asserting a `VolumeGroupSnapshot` materializes one `VolumeSnapshot` per member and that a drifted selector is refused.
- **E2E:** the cross-volume consistency claim, which only a live cluster proves: provision labeled members, run a hashed round-robin writer across them, take generations, restore every member from one generation, and assert the group prefix property and a passing negative control against a mixed-generation restore. This mirrors the existing consistency-group regression script and is where the crash-consistency guarantee is actually verified.
- **Load / long-running:** group snapshot cadence under sustained write load, asserting the generation counter advances and no member's snapshot diverges by more than one write from the others.
- **Dynamic membership (Phase 4):** the backend join guards as unit tests (pinned placement, pool, cap, and the one-way refusal), the CSI label watcher's reconcile as an integration test against a mock backend, and the label add and remove round trip live: a labeled existing volume appears in the next generation, a de-labeled member disappears from it, and every earlier generation stays complete.

The risk concentrates in the E2E cross-volume assertion, the placement failure path (a member that cannot colocate must fail creation), and the delete-preserves-snapshots rule (§8.2), which is the one data-loss path. Those must not be cut if the schedule slips. Phase 2 scenarios (`VolumeGroupSnapshot` create, clone, and delete-after-group-gone) become testable only once P0-4 enables the group feature gate.

---

## 15. Migration Strategy

The consistency group exists today only as a sub-feature of a replication policy (§1). This design makes it standalone.

- **Today (backend, `replication-features` branch):** a `ReplicationPolicy` with a consistency-group flag creates and owns a `ConsistencyGroup` (`policy_id` set), and snapshots are taken on the policy's replication cadence.
- **Target:** a `ConsistencyGroup` is a first-class record born from its first labeled volume, snapshotted on demand through a `VolumeGroupSnapshot` or `sbctl`, with `policy_id` unset. Replication, if it is added later, attaches to the standalone group rather than owning it.

The backend work (P0-2, P0-3) makes `policy_id` optional on the group record, adds the standalone create through the volume-create field, adds the group-scoped snapshot listing, and surfaces `group_id` and `group_seq` in the per-snapshot listing. The membership epoch model and `bdev_lvol_snapshot_group` are unchanged, so a group created either way snapshots identically. Existing policy-coupled groups keep working as the compatible special case until the policy coupling is removed in a later change.

---

## 16. Open Questions

| #   | Question                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | Owner                         |
|-----|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------|
| 1   | **Selector versus fixed membership.** The handling is two-layer: the admission webhook validates membership at creation (label check fail-closed, membership check fail-open, §9.4), and the GroupController re-checks authoritatively at snapshot time for the fail-open window and for membership that changed after admission (§9.2). Confirm this split and the webhook fail-open disposition, rather than snapshotting the selector's set or failing closed on a backend blip. | CSI / Operator / Backend team |
| 2   | ~~**Migration of a group member.**~~ **Resolved for now:** consistency-group members are excluded from volume migration, so a group's placement stays fixed (§8.4). Open for later: whether to support migrating a whole group as a unit, moving the shared pin together, rather than refusing migration outright.                                                                                                                                                                  | Backend team                  |
| 3   | **Deleting a member volume with group snapshots.** §8.2 requires a volume delete to preserve the member's group snapshots. Confirm the backend delete path preserves them rather than cascading, since this is the one data-loss path in the design.                                                                                                                                                                                                                                | Backend team                  |
| 4   | ~~**Single-operation group restore.**~~ **Resolved:** a dedicated `VolumeGroupSnapshotOps` kind with `action: Restore` (§7.4, Appendix A, Phase 3). It composes the per-member restores of §7.1 into one apply and optionally forms a new group from the clones. The CSI driver and the backend are unchanged.                                                                                                                                                                      | Operator team                 |
| 5   | **Rejoin under a mutable label.** Phase 4 keeps the one-way rule: a label re-added to a detached volume is refused, and re-establishment is a labeled clone (§4.3, §4.5). The legacy policy attach path instead replaces a closed epoch with a fresh one, which drops the old window from the generation math. Confirm the one-way refusal for the label path, and whether the policy path's replacement behavior should be retired with it.                                        | Backend team                  |

---

## Appendix A: `volumegroupsnapshotops_types.go`

The `VolumeGroupSnapshotOps` kind as it is to be written, in file order. The argument for each field is §7.4. The file carries only what the type reader needs.

```go
// volumegroupsnapshotops_types.go declares VolumeGroupSnapshotOps, the one-shot
// operation on a VolumeGroupSnapshot (design-consistency-groups.md §7.4). Its one
// action, Restore, creates one PersistentVolumeClaim per member snapshot of the
// target's generation and waits for every claim to bind.

package v1alpha2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VolumeGroupSnapshotOpsAction is the operation to perform on the target.
// +kubebuilder:validation:Enum=Restore
type VolumeGroupSnapshotOpsAction string

const (
	// VolumeGroupSnapshotOpsActionRestore restores every member of the target's
	// generation into a new PersistentVolumeClaim.
	VolumeGroupSnapshotOpsActionRestore VolumeGroupSnapshotOpsAction = "Restore"
)

// VolumeGroupSnapshotOpsPhase is the lifecycle phase of the operation.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type VolumeGroupSnapshotOpsPhase string

const (
	VolumeGroupSnapshotOpsPhasePending   VolumeGroupSnapshotOpsPhase = "Pending"
	VolumeGroupSnapshotOpsPhaseRunning   VolumeGroupSnapshotOpsPhase = "Running"
	VolumeGroupSnapshotOpsPhaseSucceeded VolumeGroupSnapshotOpsPhase = "Succeeded"
	VolumeGroupSnapshotOpsPhaseFailed    VolumeGroupSnapshotOpsPhase = "Failed"
)

// VolumeGroupSnapshotOpsStep is one step of a running operation. The enum is the
// union of every action's steps. Which steps belong to which action is declared
// by the action's state-machine graph rather than by this type.
// +kubebuilder:validation:Enum=Validating;CreatingClaims;WaitingForBind
type VolumeGroupSnapshotOpsStep string

const (
	VolumeGroupSnapshotOpsStepValidating     VolumeGroupSnapshotOpsStep = "Validating"
	VolumeGroupSnapshotOpsStepCreatingClaims VolumeGroupSnapshotOpsStep = "CreatingClaims"
	VolumeGroupSnapshotOpsStepWaitingForBind VolumeGroupSnapshotOpsStep = "WaitingForBind"
)

// VolumeGroupSnapshotOpsStepSnapshot is the durable position of the action's
// state machine: the step and the deadline it expires at.
type VolumeGroupSnapshotOpsStepSnapshot struct {
	// +optional
	State VolumeGroupSnapshotOpsStep `json:"state,omitempty"`
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty"`
}

// RestoreOpsSpec carries the parameters of the Restore action.
type RestoreOpsSpec struct {
	// NamePrefix prefixes every restored claim's name:
	// <namePrefix>-<source PVC name>, the source name read from the member
	// snapshot's spec.source.persistentVolumeClaimName. Defaults to the
	// operation's own name.
	// +k8s:immutable
	// +optional
	NamePrefix string `json:"namePrefix,omitempty"`

	// StorageClassName is the class every restored claim requests. When empty,
	// each claim inherits the class of its member snapshot's source claim, and
	// the restore fails for a member whose source claim no longer exists.
	// +k8s:immutable
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// ConsistencyGroup labels every restored claim with
	// storage.simplyblock.io/consistency-group: <value>, so the clones form a
	// new group at provisioning under the mandatory placement rule. Empty
	// leaves the clones as independent, mutually consistent volumes.
	// +k8s:immutable
	// +optional
	ConsistencyGroup string `json:"consistencyGroup,omitempty"`

	// EnablePartialRestore restores the members an incomplete generation still
	// has instead of failing the operation. Off by default: an incomplete
	// generation fails, naming the missing members.
	// +k8s:immutable
	// +optional
	EnablePartialRestore bool `json:"enablePartialRestore,omitempty"`
}

// VolumeGroupSnapshotOpsSpec defines the requested operation. The whole spec is
// immutable: the object is a request.
type VolumeGroupSnapshotOpsSpec struct {
	// VolumeGroupSnapshotRef names the VolumeGroupSnapshot, in this namespace,
	// the operation acts on. Resolved at admission: a create naming a
	// VolumeGroupSnapshot that does not exist is rejected.
	// +k8s:immutable
	// +kubebuilder:validation:Required
	VolumeGroupSnapshotRef string `json:"volumeGroupSnapshotRef"`

	// Action is the operation to perform.
	// +k8s:immutable
	// +kubebuilder:validation:Required
	Action VolumeGroupSnapshotOpsAction `json:"action"`

	// Restore carries the parameters of the Restore action. Ignored for any
	// other action.
	// +k8s:immutable
	// +optional
	Restore *RestoreOpsSpec `json:"restore,omitempty"`
}

// RestoredMemberStatus records one member snapshot and the claim restored
// from it.
type RestoredMemberStatus struct {
	// VolumeSnapshotName is the member VolumeSnapshot the claim restores from.
	VolumeSnapshotName string `json:"volumeSnapshotName"`

	// PersistentVolumeClaimName is the restored claim.
	PersistentVolumeClaimName string `json:"persistentVolumeClaimName"`

	// Bound reports whether the restored claim has bound.
	// +optional
	Bound bool `json:"bound,omitempty"`
}

// VolumeGroupSnapshotOpsStatus holds the observed state of the operation.
type VolumeGroupSnapshotOpsStatus struct {
	// Phase is the high-level lifecycle phase.
	// +optional
	Phase VolumeGroupSnapshotOpsPhase `json:"phase,omitempty"`

	// Step is the durable position of the action's state machine.
	// +optional
	Step VolumeGroupSnapshotOpsStepSnapshot `json:"step,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the phase moves.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the spec generation this status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// MembersExpected is the member count of the target generation.
	// +optional
	MembersExpected int `json:"membersExpected,omitempty"`

	// MembersBound is how many restored claims have bound.
	// +optional
	MembersBound int `json:"membersBound,omitempty"`

	// Members records each member snapshot and its restored claim.
	// +optional
	Members []RestoredMemberStatus `json:"members,omitempty"`

	// StartedAt is when the operation began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt is when the operation finished, successfully or not.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=vgsops
// +kubebuilder:printcolumn:name="GroupSnapshot",type=string,JSONPath=".spec.volumeGroupSnapshotRef"
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=".spec.action"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Bound",type=integer,JSONPath=".status.membersBound"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// VolumeGroupSnapshotOps is a one-shot operation on a VolumeGroupSnapshot,
// analogous to a Kubernetes Job: it drives its action to completion, records
// the result, and is then inert. The Restore action creates one
// PersistentVolumeClaim per member snapshot of the target's generation and
// waits for every claim to bind.
type VolumeGroupSnapshotOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VolumeGroupSnapshotOpsSpec   `json:"spec,omitempty"`
	Status VolumeGroupSnapshotOpsStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VolumeGroupSnapshotOpsList contains a list of VolumeGroupSnapshotOps.
type VolumeGroupSnapshotOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VolumeGroupSnapshotOps `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VolumeGroupSnapshotOps{}, &VolumeGroupSnapshotOpsList{})
}
```



