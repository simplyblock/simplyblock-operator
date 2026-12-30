<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Design Document: The StorageCluster and Its Operations

**Status:** Implemented, with the exceptions §12.1 records  
**Authors:** Christoph Engelbert (noctarius), Israel Geoffrey (`StorageClusterOps`)  
**Date:** 2026-08-28 (last updated 2026-12-09)  
**Supersedes:** `design-storageclusterops.md`, removed in the same change  
**Test Plan:** [`tests/test-plan-storagecluster.md`](../../tests/test-plan-storagecluster.md)

This document specifies the model both kinds now carry. Both moved to
`storage.simplyblock.io/v1alpha2` with a `v1alpha1` spoke and a conversion
between them, and both controllers were rewritten against this specification in
`operator/internal/controllers/cluster/`. §12 remains the record of what the
rework changed, and §12.1 is what it did not reach.

---

## Table of Contents

1. [Background](#1-background)
2. [Goals and Non-Goals](#2-goals-and-non-goals)
3. [StorageCluster: API](#3-storagecluster-api)
4. [StorageCluster: Controller](#4-storagecluster-controller)
5. [StorageClusterOps: API](#5-storageclusterops-api)
6. [StorageClusterOps: Controller](#6-storageclusterops-controller)
7. [Rolling Restart](#7-rolling-restart)
8. [Mutual Exclusion](#8-mutual-exclusion)
9. [Backend API Requirements](#9-backend-api-requirements)
10. [Observability](#10-observability)
11. [Testing Strategy](#11-testing-strategy)
12. [Migration from the Registered API](#12-migration-from-the-registered-api)
13. [Open Questions](#13-open-questions)

Appendices:

- [Appendix A: `storagecluster_types.go`](#appendix-a-storagecluster_typesgo)
- [Appendix B: `storageclusterops_types.go`](#appendix-b-storageclusterops_typesgo)

---

## Overview

`StorageCluster` is one simplyblock backend cluster expressed as a Kubernetes
resource, and `StorageClusterOps` is a single operation performed against one of
them. They are specified together because they are one decision split across two
kinds: the entity declares a layout that mostly cannot change under a live
cluster, and the operation is how the things that can change are asked for. Which
half a given field belongs on is the question this document answers most often.

The pairing is the convention stated in
[`design-crd-model.md`](design-crd-model.md) §3. That document is the map of the
whole API group and the categories a kind belongs to. This one is the
specification of one level of its spine.

---

## 1. Background

A cluster-level operation touches every node beneath it. Activating a cluster,
expanding it, shutting it down, and rolling its nodes one at a time are all
multi-step, all destructive if repeated, and all long enough to outlive the process
that started them. None of that is expressible as desired state, which is why the
operation is a resource of its own and why most of this document is about how one
survives an operator restart without repeating a side effect.

The entity carries the other half of the risk. `StorageClusterSpec` has twenty
fields governing erasure coding, the fabric, port ranges, huge pages, core counts,
capacity thresholds, backup targets, key storage, and two separate migration
policies. Eight describe on-disk or on-wire layout that a live cluster cannot
tolerate changing, and the rest are mutable in the sense that the API server
accepts the edit, which is not the same as the cluster tolerating it.

---

## 2. Goals and Non-Goals

### Goals

- Specify `StorageCluster`'s spec and status, and state for every field whether a
  live cluster tolerates a change to it, by which mechanism, and with what
  semantics (§3).
- Specify the entity controller's four paths, meaning creation, adoption,
  steady-state synchronization, and deletion, including the optimistic-lock patch
  that prevents two reconcilers from creating two backend clusters (§4).
- Specify `StorageClusterOps`, its six actions, and the write-ahead discipline
  that makes each of them safe to retry (§5, §6).
- Specify the per-node rolling restart state machine, which is the only action
  that persists progress across an operator restart (§7).
- Specify the lock that keeps cluster-wide operations serialized, and the paths
  that release it (§8).
- Record where the two kinds do not meet the conventions of
  [`design-crd-model.md`](design-crd-model.md), as findings rather than as
  intentions (§12).

### Non-Goals

- **Not the storage node or the pool.** `StorageNode`, `StorageNodeOps`, and the
  Kubernetes workload the storage nodes run as are specified in
  [`design-storagenode.md`](design-storagenode.md), whose §5.1 adds a
  `spec.storageNodes` group to this kind. `StoragePool` has its own document to
  be written.
- **Not the rebalancing algorithm.** `spec.volumeAutoPlacement` configures the
  auto-rebalancer, whose scoring, candidate selection, and migration policy are
  specified in [`design-auto-rebalancing.md`](../design-auto-rebalancing.md). This
  document covers the fields and their defaults, not what reads them.
- **Not the API group's conventions.** The entity and action split, the naming
  rule, the ownership spine, and the annotation key prefix belong to
  [`design-crd-model.md`](design-crd-model.md) and are cited rather than
  restated.
- **Not the ownership edges the target model adds.** That a `StorageCluster`
  should own its pools and its tasks by controller reference, and what deleting
  one ought to do to a pool with bound volumes, is
  [`design-crd-model.md`](design-crd-model.md) §9.3 and its open question.

---

## 3. StorageCluster: API

Declared in `operator/api/v1alpha2/storagecluster_types.go`, short name `stc`.
**The type is Appendix A**, whole and as it is to be written. What follows quotes
the field an argument turns on and no more, so that one copy of each type exists
and it is the one an implementation is written against.

**The short name is `stc` because `sc` is `StorageClass`'s.** Two kinds may declare
the same short name and the RESTMapper resolves it by discovery order, so
`kubectl get sc` reaches `storageclasses.storage.k8s.io` and never this kind. The
operator writes one `StorageClass` per pool
([`design-storagepool.md`](design-storagepool.md) §5), which puts both kinds in
every cluster this runs in. `scops` is unaffected and stays as it is
([`design-crd-model.md`](design-crd-model.md) §7.11).

### 3.1 Spec

The spec divides into five groups by what a change to each costs.

**On-disk and on-wire layout, which a live cluster cannot tolerate changing.**
`stripe` carries the erasure-coding data and parity chunk counts, `fabricType`
the storage fabric, and `nvmfBasePort`, `rpcBasePort`, and `snodeApiPort` the
port ranges every node binds. `kms` names the key management service holding the
cluster's volume encryption keys, and is a block rather than a field, which is
the last part of this section. `enableFailureDomains` opts the cluster into
failure-domain mode, where every node must label the fault group it belongs to
("rack-b") so the control plane can spread chunks across independent ones
([`design-storagenode.md`](design-storagenode.md) §3.1). `enableNodeAffinity` has the data
plane serve an erasure-coded volume's I/O from the local node's own devices
before crossing the network, and is not Kubernetes affinity
([`design-primary-node-placement.md`](../design-primary-node-placement.md)
§`EnableNodeAffinity` is unrelated to Tier 1). `deviceClass` names the one class
of backend storage the cluster is built out of, and `flexGeometry` fixes the
cluster size every lvstore allocates in. `raidDevices` declares that every
data device is protected below simplyblock, by a hardware RAID LUN or an md or dm
array, so that a disk failure is absorbed under the device and never costs a
stripe a chunk; it lowers the data-device floor the stripe needs from
`ndcs+2*npcs` to `ndcs+npcs` and is sent to the control plane as `raid_devices`
on the create. All eleven are enforced immutable, in two spellings that mean the
same thing (§3.2).

**`stripe` is one of seven schemes, and the schema is what says so.** simplyblock
supports 1+0, 1+1, 2+1, 4+1, 1+2, 2+2, and 4+2, which is the set the control
plane holds in `SUPPORTED_ERASURE_CODING_SCHEMES` and refuses a cluster create
outside of. A type-level CEL rule on `StripeSpec` states the same set, so the
refusal arrives at the apply rather than from a cluster create that runs several
steps — and, for a cluster a deployment config produced, one irreversible
approval — later
([`design-clusterdeploymentconfig.md`](design-clusterdeploymentconfig.md) §5.1).
An unstated half is 1, which is what the control plane defaults each field to.

**Each scheme also has a storage-node count below which it must not be used, and
the activation gate is where that is enforced.** The minimum is `ndcs+npcs` nodes
to place a stripe across plus one spare per tolerated failure to rebuild onto: 1
for 1+0, 3 for 1+1, 4 for 2+1, 6 for 4+1, 5 for 1+2, 6 for 2+2, and 8 for 4+2.
Nothing below the operator enforces it — the control plane's own activation gate
counts devices, `ndcs+npcs+1` of them, and never nodes — so a cluster of four
nodes configured 4+2 activates today and loses data on the second failure it was
configured to survive. It cannot be a rule on this type, because the nodes are
objects of their own and a cluster is created before any of them exists, so
`Activate` holds on it instead and says why under `StripeNodesNotReady` (§6.3).
The hold is placed after the "already active" check, so a re-activation of a
cluster that is already serving is never held: the gate exists to stop a layout
being brought up wrong, and a live cluster's layout is already a fact.

The node count is one of five floors a scheme sets, and the other four are
answered against the deployment document that produces the cluster
([`design-clusterdeploymentconfig.md`](design-clusterdeploymentconfig.md) §5.1):
every storage node hands over at least one data device; the cluster has
`ndcs+2*npcs` data devices, or `ndcs+npcs` when `raidDevices` is set; where the
nodes declare failure domains there are `ndcs+npcs` distinct ones; and a device
dedicated to the journal counts toward none of these. The rules themselves live
in `internal/erasurecoding` (`MinimumNodes`, `MinimumDevicesPerNode`,
`MinimumDataDevices`, `MinimumFailureDomains`), so the document's validation,
its approval webhook, and this gate cannot disagree about them.

**A cluster is built out of one class of device, and `deviceClass` is which.**
NVMe devices are the class simplyblock has always accepted and logical block
devices are the class 26.4 adds, and a cluster uses one of them. The two differ in
latency and in failure behavior, and an erasure-coding stripe is placed across
whatever devices the layout finds, so a cluster holding both writes single stripes
across two performance classes and rebuilds them at the slower one's rate. That is
a property of the cluster's layout rather than of any node, which is what puts the
field here and keeps it in the immutable group: the class cannot change under data
already written with it.

```go
// DeviceClass is the class of backend storage every node in this cluster hands
// over. It describes on-disk layout, so it cannot change under a live cluster.
// +kubebuilder:validation:Enum=NVMe;LogicalBlock
// +kubebuilder:default=NVMe
// +k8s:immutable
DeviceClass StorageClusterDeviceClass `json:"deviceClass,omitempty"`
```

**The default is what every cluster that exists already is.** `NVMe` is the only
class the backend accepted before 26.4, so a defaulted field reads the registered
fleet correctly without anybody editing it, and a deployment that wants the other
class says so once. Defaulting also makes the field never absent, which is what
lets the immutability rule apply from creation (§3.2).

Everything below the cluster is checked against it. A `StorageNode` whose
`config.deviceNames` names a device of the other class is rejected at admission,
and the PCI filters are rejected outright on a `LogicalBlock` cluster, because a
logical block device has no PCI address to match
([`design-storagenode.md`](design-storagenode.md) §3.4). A deployment config
states the class in its groups' device lists rather than in a field of its own,
and the expansion stamps what those lists say onto the cluster it creates
([`design-clusterdeploymentconfig.md`](design-clusterdeploymentconfig.md) §3.1).

**`flexGeometry` fixes the size of the cluster an lvstore allocates in.** An
lvstore hands out a volume's capacity in clusters, and every lvstore on a node
sits on a raid0 across that node's distribs. With the field off, which is the
default, the cluster is one 2 MiB page per data chunk of the stripe, so a
one-cluster allocation fills whole stripes. With it on, every lvstore of the
cluster uses 8 MiB, whatever the scheme.

| `flexGeometry`        | 1+x   | 2+x   | 4+x   |
|-----------------------|-------|-------|-------|
| `false` (the default) | 2 MiB | 4 MiB | 8 MiB |
| `true`                | 8 MiB | 8 MiB | 8 MiB |

The raid0 strip under an lvstore is its cluster size in both cases, so each
cluster lies on exactly one distrib. That holds for every lvstore the control
plane creates from sbcli#1708 on. An lvstore created before keeps the strip its
stack recorded, `(ndcs + npcs) × 2 MiB` rounded up to a power of two, because
changing it would move data that is already written.

**The fixed size is for volumes that do not share the cluster's scheme.** The
control plane can create a volume with its own data and parity chunk counts
(`ndcs` and `npcs` on volume create), and on a flex cluster every volume and
snapshot keeps the same 8 MiB cluster size whatever scheme it is placed with.
Neither the operator nor the CSI driver sets a per-volume scheme: every volume
they provision takes the cluster's `stripe`. On a cluster provisioned only
through them, the field changes the cluster size and strip of a 1+x or 2+x
cluster's lvstores and nothing else, and on a 4+x cluster it changes nothing.

```go
// FlexGeometry gives every lvstore of the cluster an 8 MiB cluster size,
// whatever the erasure-coding scheme of its volumes.
// +kubebuilder:default=false
// +optional
// +k8s:immutable
FlexGeometry *bool `json:"flexGeometry,omitempty"`
```

```yaml
spec:
  stripe:
    dataChunks: 1
    parityChunks: 1
  flexGeometry: true   # 8 MiB lvstore clusters rather than 2 MiB
  maxSubsystemCount: 20
  vcpuCount: 8
```

**The control plane accepts the value at cluster create only**, because every
lvstore is laid out with the size it implies. The field is therefore immutable
and defaults to `false` (§3.2), and a cluster created without it cannot be
converted. The control plane also refuses flex geometry unless its page size
divides 8 MiB. The
operator never sets the page size, so the control plane's default of 2 MiB
applies and the condition always holds. The create body carries `flex_geometry`
only when the field is `true`, so a control plane that predates the setting is
never sent it (§9). `v1alpha1` has no such field, and a `v1alpha2` value
survives a trip through it in the `storage.simplyblock.io/conversion-spec.flexGeometry`
annotation.

Two properties of the setting are not established. sbcli#1708 changed the strip
without a performance run of either geometry and lists one as outstanding before
release. Whether replication and cross-cluster migration
accept a pair of lvstores with different cluster sizes, which a flex and a
non-flex cluster produce, is not verified, and §13, Q5 owns it.

**Uniform SPDK sizing, required and cluster-scoped on purpose.**

```go
// MaxSubsystemCount is the maximum number of NVMe-oF subsystems per storage
// node. Applies to every storage node in the cluster, and no node carries a copy
// of it. Required: it sizes huge pages, and a node that receives no value fails
// config generation outright rather than falling back to a default.
// +kubebuilder:validation:Required
// +kubebuilder:validation:Minimum=10
// +kubebuilder:validation:Maximum=75
MaxSubsystemCount *int32 `json:"maxSubsystemCount"`

// VCPUCount is the number of vCPUs allocated to SPDK on each worker, divided
// across its sockets and then between the storage nodes on each socket.
// This is an explicit core count, not a percentage. Required: the core layout
// it produces must match across the cluster, so it is stated rather than left
// to a per-node heuristic.
//
// The floor is 4 rather than a hardware limit: a node must carry one core
// beyond this budget for the system, and the control plane's core layout
// assigns no NVMe-oF poller core at all for a 2-vCPU budget.
// +kubebuilder:validation:Required
// +kubebuilder:validation:Minimum=4
VCPUCount *int32 `json:"vcpuCount"`
```

These live on the cluster because the control plane assumes them uniform. Huge
pages are sized from `maxSubsystemCount` together with the isolated core count,
and a node that disagrees with its peers ends up with a huge-page and core layout
the cluster cannot place erasure-coding chunks across evenly. Both are `Required`
rather than defaulted, because a node receiving no value fails config generation
instead of quietly running a different shape from its peers.

**The two are read differently, and which of them a node copies follows from what
each describes.** `vcpuCount` describes the host a node runs on, so each
`StorageNode` carries its own in `spec.config.sizing`, stamped from here when the
node is created ([`design-storagenode.md`](design-storagenode.md) §3.1).
`maxSubsystemCount` describes the cluster: it bounds how many volumes any node can
serve, which is an input to where volumes can be placed, so no node carries a copy
and every node's configuration is generated from this field
([`design-storagenode.md`](design-storagenode.md) §5.3). A copy of it could only
repeat the cluster's value, and the one thing it could do beyond that is disagree.

**Both are stated here and nowhere else.** A deployment config carries all three
sizing values in its cluster block and gives a node set none of its own
([`design-clusterdeploymentconfig.md`](design-clusterdeploymentconfig.md) §3.1),
so a fleet whose nodes disagree is a fleet the operator is part-way through
re-sizing rather than one a document described.

**What is stamped is equal across the fleet in steady state, and a rolling
hardware upgrade is what makes two nodes differ.** Replacing a fleet with larger
machines is done one node at a time, and a node moved to a host with more cores is
re-sized when it moves, so for the duration of the roll the cluster's nodes
genuinely differ. A model that could not express that would force the whole fleet
to be re-sized at once or not at all. `maxSubsystemCount` is outside that, because
a larger host does not change how many subsystems the cluster gives a node.

Uniformity is therefore enforced rather than assumed. A node's sizing is immutable
to users and writable only by the operator, so unmanaged divergence, which is what
actually breaks chunk placement, is rejected at admission, while managed
divergence is an operation. What drives the operator's own re-size is
[`design-storagenode.md`](design-storagenode.md) §16, Q8.

**`minHugePagesSize` is the third member of the group, and it is a floor.** The
effective allocation is the larger of this value and the minimum the node's device
and subsystem count requires. Raising it reserves more huge pages than simplyblock
needs, lowering it below the computed minimum changes nothing, and omitting it
uses the computed minimum. A bare number is read as gigabytes.

```go
// MinHugePagesSize is the smallest huge-page allocation each storage node makes,
// as a size string ("100G", "1T"; a bare number is gigabytes). It is a floor and
// not a limit: the effective allocation is the larger of this value and the
// minimum the node's device and subsystem count requires, so simplyblock takes
// more when it needs more. Omitted, the computed minimum is used.
// +optional
MinHugePagesSize string `json:"minHugePagesSize,omitempty"`
```

The value is forwarded to the control plane as `hugepages_mem` and written into
each node's configuration as `MAX_HUGE_PAGES_SIZE`. Nothing compares an allocation
against it, which is what makes it a floor rather than a limit (§12).

**Capacity thresholds.** `warningThreshold` and `criticalThreshold` each carry an
absolute `capacity` and a `provisionedCapacity` value, passed to the backend at
creation as four separate parameters.

**Operational policy, freely mutable.** `maxConcurrentWorkerRestarts` caps how
many Kubernetes worker nodes may be in maintenance at once, with a minimum of 1
and no default. It is the owner's cap, for the sake of whatever else runs on the
workers, and it is counted in workers on every cluster. A cluster that states
none has none.

It is one of two limits, and the maintenance gate applies them apart
([`design-storagenode.md`](design-storagenode.md) §10). The other is what the
storage can afford, `status.maxFaultTolerance`, which is not configurable and is
counted in failure domains on a cluster whose remaining failure domains keep the
control plane's floor (`domains - tolerance >= ndcs + npcs`), and in workers
everywhere else. The cap is applied on top of that
limit and cannot widen it. `status.maxConcurrentWorkerRestarts` publishes the cap
as stated, and is absent when none is.

The field had a default of 1 and its effective value was the smaller of it and
the fault tolerance. On a cluster in failure-domain mode that made one worker at
a time the behavior nobody had asked for, and the smaller of a count of workers
and a count of failure domains is a number of neither. A cluster created while
the default existed has 1 stored, and keeps one worker at a time until the field
is cleared.

**Two separate migration policies, deliberately not one.**
`volumeMigrationSettings` controls manual migration and the post-migration data
realignment. `volumeAutoPlacement` configures automatic latency-driven
rebalancing. They are separate because realignment applies to every volume move,
whether it came from the auto-rebalancer, a manual migration, or a drain, so it
cannot sit under the rebalancing policy that is only one of its three sources.

**`spec.backup` is where the cluster's backups live, and setting it is what makes
them visible.** It names an S3 endpoint, a bucket, and the Secret
holding the credentials, and it is the one location the control plane writes copies to
and the operator reads them from. Setting it at creation and setting it later are the
same operation: a cluster that has never had a store gains one by acquiring the field,
and every backup already in that bucket becomes a `StorageBackup`
([`design-storagebackup.md`](design-storagebackup.md) §5.1).

**The control plane accepts this once per cluster, and the field cannot be cleared
afterward.** Unlike most of this type's once-set fields, that acceptance is not
something the CRD can decide on its own: whether a given `spec.backup` would still be
accepted depends on whether the control plane already holds one, which is a fact about
the control plane's own record rather than about this object. `spec.backup` therefore
carries a CEL rule for only the half CEL can answer -- it cannot be cleared once set
(`!has(oldSelf.backup) || has(self.backup)`) -- and a validating webhook for the other
half: a content change (bucket, endpoint, credentials) asks the control plane whether
this cluster's reading already says `backup_enabled`, and refuses the write at admission
if it does. A cluster with no backend record yet (no `status.uuid`) needs no such read,
because there is nothing yet for the control plane to have accepted. Setting the field
from none always reaches this far unobstructed; the steady-state send itself
(`StorageClusterReconciler.recordBackupConfig`) tells a benign repeat (the control plane
already holds this value, reported as 409) apart from a genuine refusal (400, reported as
a `BackupConfigRefused` Warning event) by status code alone, never by matching the
control plane's wording.

**Each policy's on-off switch is a field of the spec, and there are two of them.**
`spec.disableDataRealignment` and `spec.enableVolumeAutoPlacement` sit beside the blocks
they govern rather than inside them, because a toggle named for its subject repeats
itself when the subject is also its parent:
`spec.volumeAutoPlacement.enableVolumeAutoPlacement` says the same word twice. Only the
switches move up. Each block keeps its tuning fields, so the grouping §3.1 is built on
survives and the thing a reader turns on is one field at the top rather than one buried
in each block.

**The two are spelled differently because their defaults differ**, and
[`design-crd-model.md`](design-crd-model.md) §7.5 makes the form follow the default.
Auto-placement is off until a cluster asks for it, so it is `enable`-formed. Realignment
is on until a cluster refuses it, so it is `disable`-formed: realignment restores the
fault-tolerance and node-affinity guarantees every volume move invalidates, and a cluster
that never says the word should get them back rather than accumulate unaligned structures
it never agreed to. Turning it off is for a cluster that migrates continuously, where a
run that blocks migrations for tens of minutes costs more than the delay in realigning,
and `minMoves` below is the gentler answer to that same problem.

**There is no switch for volume migration, because migration cannot be turned off.**
The registered `volumeMigrationSettings.enabled` implies a cluster that refuses to move
a volume, and that cluster cannot drain a node, cannot rebalance, and cannot replace a
device: migration is how those are performed rather than a feature layered on top of
them. So the field is removed rather than renamed, and what remains under
`volumeMigrationSettings` is how migration behaves, not whether it happens.

`volumeMigrationSettings.dataRealignment` carries the interaction that most
affects a busy cluster. A realignment blocks all volume migrations for as long as
the control plane needs, measured at tens of minutes on a loaded cluster, so
`interval` is a floor on the spacing between realignment *requests* and not a
ceiling on how long one takes. `minMoves` defaults to 1, which makes migration
and realignment alternate, and is the field to raise in order to batch. The
`storage.simplyblock.io/trigger-realignment` annotation bypasses both.

#### Key management is a block, not a field

`spec.kms` selects where the cluster stores volume encryption keys, with one member
per provider.

```go
// KMS selects where the cluster stores volume encryption keys.
// +optional
KMS *KMSSpec `json:"kms,omitempty"`
```

**The provider is not the concern, key management is.** A field named for
HashiCorp forecloses the shape a second provider needs. Adding one to the flat
form means a second top-level field beside the first, and then nothing in the API
says the two are alternatives, that setting both is meaningless, or which one a
cluster is actually using. Under `kms` they are siblings, so the mutual exclusion
becomes one CEL rule on the block when the second provider arrives, and a reader
sees a choice rather than two unrelated settings. The `Settings` suffix goes with
the move, because `spec.kms.vault.baseURL` says what it is without it.

One provider needs no exclusion rule, so `kms` carries none. What it does carry is
the immutability that `hashicorpVaultSettings` carries now, moved up
to the block: `!has(oldSelf.kms) || self.kms == oldSelf.kms` (§3.2). Keeping the
rule on the block rather than on `vault` is deliberate, since switching providers
on a live cluster is at least as unsupportable as changing one provider's endpoint.

The backend is unaffected. `hashicorp_vault_settings.base_url` is the control
plane's name for the same value, and the operator's request builder maps to it
from wherever the field sits, so this is a Kubernetes-side regrouping only.

### 3.2 Immutability

Twelve spec fields are enforced immutable. Ten of them are optional, and the
enforcement is immutable once set: the field may be filled in later, and from that
point it can be neither changed nor removed.

| Spelling                                         | Fields                                                                                                                                                  |
|--------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------|
| `+k8s:immutable` on the field                    | `enableNodeAffinity`, `enableFailureDomains`, `deviceClass`, `flexGeometry`, `raidDevices`, `storageNodes.mgmtInterface`, `storageNodes.dataInterfaces` |
| Type-level `+kubebuilder:validation:XValidation` | `fabricType`, `kms`, `stripe`, `nvmfBasePort`, `rpcBasePort`, `snodeApiPort`                                                                            |

**The two node-facing interface fields are immutable because the control plane
spends them once.** `storageNodes.mgmtInterface` and `storageNodes.dataInterfaces`
are the node-add's `interface_name` and `data_nics`, and the control plane resolves
both into the node's own record at that point. Nothing re-reads the cluster field
afterward, so an edit reconfigures no node that already joined and leaves the
object describing a network no node is on.
[`design-storagenode.md`](design-storagenode.md) §5.1 states the pair against the
group they live in.

**`clientDataIfname` is not one of them, although it reads like one.** It is a
client-side knob rather than a node-side one: the control plane keeps it on the
cluster record and renders it as `--host-iface=` into every `nvme connect` the CSI
driver runs, for the whole life of the cluster. Editing it is how a fleet is moved
onto a different client data network, and it takes effect on the next attach.

`+k8s:immutable` generates two rules. controller-gen v0.21.0 emits a field-level
`self == oldSelf`, and for a field outside `required` a parent-level
`!has(oldSelf.X) || has(self.X)`. The field rule rejects a change of value. The
parent rule rejects removal, covering the case the field rule cannot: a field-level
transition rule is evaluated only where the field is present, so a cleared field
would otherwise be re-settable to any value. A first assignment matches neither
rule, which is the once-set semantics.

On a `Required` field the parent rule is omitted and the field rule applies from
creation, since the field is never absent. `StorageClusterOps.spec.clusterRef` and
`spec.action` are that case (§5.1).

**`deviceClass` and `flexGeometry` are the two fields that are defaulted rather
than optional** (§3.1). A defaulted field is never absent either, so it takes the
same form as a `Required` one: the field rule applies from creation, and there is
no first assignment to allow because `NVMe` or `false` is written the moment the
object is. Leaving either out of a later update does not clear it, because the API
server defaults the field again before the rules run, so the update reads as a
change back to the default and is refused unless the stored value is the default.

The type-level CEL form expresses the same intent at greater length and guards
only the value, so the six fields carrying it take `+k8s:immutable` on the next
change to each.

Everything outside that table is mutable, including the sizing group, and the two
sizing fields behave differently when they are edited. Changing `vcpuCount` on a
live cluster is accepted by the API server and changes what the next node created
is stamped with, rather than re-sizing the nodes that exist (§3.1). Re-sizing
those is an operation, because a node's layout is generated from its own copy and
changing it under a running node is restart-shaped rather than declarative.
Changing `maxSubsystemCount` reaches every node instead, since no node holds a
copy: the next pass rewrites each node's configuration entry and each node picks
the new cap up when it next restarts
([`design-storagenode.md`](design-storagenode.md) §5.3). The edit is declarative
and its effect is not immediate, which is the shape of every value a node reads at
start.

### 3.3 Status

`status.uuid` is the backend cluster UUID and the field the controller branches
on: empty means the cluster has not been created, non-empty means steady state
(§4.1). `status.clusterName` is the resolved backend name, `status.nqn` the
cluster subsystem qualified name, and `status.erasureCodingScheme` the active
layout rendered as `"<ndcs>x<npcs>"`. `status.status` is the backend-reported
lifecycle status, and `status.configured` records that initial setup completed.

`status.maxFaultTolerance` is the backend-reported number of nodes that may be
simultaneously offline without violating redundancy, and it is the limit the
maintenance gate applies beside the cap `status.maxConcurrentWorkerRestarts`
publishes.

`status.activeOpsRef` is the operation lock (§8). `status.rebalancingMetrics` is
written by the auto-rebalancer each evaluation cycle and is specified in
[`design-auto-rebalancing.md`](../design-auto-rebalancing.md).

Two counters track realignment debt. `status.volumeMoveGeneration` is incremented
by every migration reaching `Completed` and by nothing else, so it only grows.
`status.realignedGeneration` is the generation the last successfully requested
realignment covers, and a realignment is outstanding while the former exceeds the
latter. The recorded value is the one read *before* the request was sent, which
is what the realignment can actually account for: a migration completing while
the request is in flight raises `volumeMoveGeneration` past it and correctly
leaves another realignment outstanding, rather than being swallowed by the run
already in progress.

`status.phase` is the cluster's lifecycle phase and `status.step` the creation
machine's position, both specified with the creation lock in §4.2.

`status.tasks` is what the backend is currently busy with, specified in §3.4.

`status.failureDomains` maps each failure-domain label the cluster's nodes declare
to the integer the control plane identifies that domain by. The labels are this
API's (`rack-b`), and the control plane's field is an index. A
`ClusterDeploymentConfig` writes the mapping in `CreatingNodes`, for the cluster it
creates and for the one it grows
([`design-clusterdeploymentconfig.md`](design-clusterdeploymentconfig.md) §4.2).
An entry is never changed or removed once written, because the control plane has
placed nodes under that index. New labels are indexed in name order from the
lowest free index, except that a numeric label claims its own number when the
number is free: before the mapping existed a numeric label was sent as that
number, and a cluster built then already has nodes under it. The list holds at
most 256 entries, and a deployment that would exceed it is refused at validation.

**Four registered status fields are removed rather than carried forward.**
`mgmtNodes`, `storageNodes`, `lastUpdated`, and `created` are declared on the
registered kind, carry `FIXME` comments naming a possible API dependency, and are never
written. A field that is declared and never written reports a definite-looking zero
instead of nothing, which is worse than its absence
([`design-crd-model.md`](design-crd-model.md) §7.9), and removing one is cheap only
while the group is at `v1alpha1`.

### 3.4 The Tasks the Backend Is Running

The control plane runs asynchronous work of its own: migrations, rebalances, and
health jobs, none of which `kubectl` shows. What an administrator wants at that moment is
the answer to "what is this cluster doing," which is a property of the cluster and
belongs in its status.

**`status.tasks` holds the running and pending tasks, and never more than twenty.**

```go
// Tasks are the control plane's own asynchronous jobs, as of the last stream
// frame: running and pending only, capped, and in the order the control plane
// reports them. It is a window on the backend rather than a record: a task that
// finishes leaves the list, and what remains of it is the event that says it
// did (§10.1).
// +kubebuilder:validation:MaxItems=20
// +optional
Tasks []ClusterTask `json:"tasks,omitempty"`
```

**Twenty is a window onto a cluster's work.** A busy cluster runs more than twenty
tasks, and the field shows what fits in a status somebody reads. The cap is what
keeps an object bounded whose subject is not, which is the constraint any status
list has to answer to ([`design-crd-model.md`](design-crd-model.md) §3.1).

**The window's order is the control plane's own**, because ordering it is not
something this operator can do. The `TaskDTO` carries no creation date and no
progress figure, so a newest-first window cannot be built from what is on the
wire, and `ClusterTask` declares neither `createdAt` nor `progress` rather than
declaring fields nothing can write
([`design-crd-model.md`](design-crd-model.md) §7.9). What it carries instead is
`retry`, which the schema does report and which is the one number separating a
task that is slow from one that is failing.

**Only running and pending tasks appear.** A completed or canceled task is not
current state, so it leaves the list, and the object stops describing it. That is what
makes the cap safe: the list's length tracks concurrency rather than history, and a
cluster that has run ten thousand tasks has as short a list as one that has run ten.

**What happens to a task is an event, which is where the history lives.** A task
reaching a terminal outcome emits on the `StorageCluster`: `TaskCompleted` or
`TaskCanceled` (§10.1). Events expire and the list is capped, so neither is an audit
log, and neither claims to be. The control plane holds the record, `kubectl describe`
shows the recent past, and `status.tasks` shows the present.

**A task is addressed by its control-plane ID, not by its position.** `ClusterTask.id`
is what `StorageClusterOps` with `action: CancelTask` names (§6.3), so an operation
against a task survives the list being reordered by a later frame. That is the property
a list in status has to provide before anything can act on one of its entries.

### 3.5 Examples

The smallest valid `StorageCluster` is the two required sizing fields and nothing
else. Everything the control plane can default, it defaults.

```yaml
apiVersion: storage.simplyblock.io/v1alpha2
kind: StorageCluster
metadata:
  name: production
  namespace: simplyblock
spec:
  maxSubsystemCount: 20
  vcpuCount: 8
```

A cluster that sets the layout, the tenancy thresholds, key storage, and both
migration policies:

```yaml
apiVersion: storage.simplyblock.io/v1alpha2
kind: StorageCluster
metadata:
  name: production
  namespace: simplyblock
spec:
  # Layout. Immutable once set (§3.2).
  stripe:
    dataChunks: 2
    parityChunks: 1
  fabricType: tcp
  clientDataIfname: eth1
  nvmfBasePort: 4420
  rpcBasePort: 8080
  snodeApiPort: 50001
  enableFailureDomains: true
  enableNodeAffinity: true
  deviceClass: NVMe
  kms:
    vault:
      baseURL: https://vault.example.com:8200

  # Uniform SPDK sizing. Required, and a floor rather than a cap (§3.1).
  maxSubsystemCount: 20
  vcpuCount: 8
  minHugePagesSize: 100G

  # Tenancy thresholds, in percent.
  warningThreshold:
    capacity: 75
    provisionedCapacity: 150
  criticalThreshold:
    capacity: 90
    provisionedCapacity: 200

  maxConcurrentWorkerRestarts: 2

  backup:
    endpoint: https://s3.example.com
    bucket: simplyblock-backups
    credentialsSecretRef:
      name: backup-credentials

  enableVolumeAutoPlacement: true

  volumeMigrationSettings:
    rebalancerImage: quay.io/simplyblock-io/rebalancer:26.2.2
    dataRealignment:
      interval: 10m
      minMoves: 4

  volumeAutoPlacement:
    evaluationInterval: 60s
    imbalanceThreshold: 80
    minHotColdDifferencePct: 20
    maxVolumeMigrationsPerCycle: 10
    metricsBackend: prometheus
    prometheusURL: http://prometheus.monitoring:9090
    enableLatencyBenchmark: true
    latencyBenchmarkInterval: 5m
```

Both switches are shown set, which is not their default: each is `enable`-formed, so
each is off unless a spec asks for it (§3.1).

A status on a running cluster with no operation in flight:

```yaml
status:
  phase: Online
  uuid: 8f3c1e70-9a2b-4d51-b1c7-2f6e0d9a4c88
  clusterName: production
  nqn: nqn.2023-02.io.simplyblock:8f3c1e70
  status: active
  erasureCodingScheme: 2x1
  configured: true
  maxFaultTolerance: 1
  maxConcurrentWorkerRestarts: 2
  rebalancing: false
  volumeMoveGeneration: 412
  realignedGeneration: 412
  lastDataRealignmentAt: "2026-08-28T09:14:02Z"
  observedGeneration: 7
```

`status.step` is absent because the creation machine is terminal, and
`status.activeOpsRef` is absent because no operation holds the lock.
`maxConcurrentWorkerRestarts` reads the 2 the spec states. It is the cap in
workers, beside `maxFaultTolerance` and not clamped to it (§3.1).

---

## 4. StorageCluster: Controller

`StorageClusterReconciler`, in
`operator/internal/controllers/cluster/storagecluster_controller.go`. Since
`StorageClusterOps` took over the imperative work, this reconciler is
steady-state only.

### 4.1 Reconcile

```
┌──────────────────────────────────────────────────────────────┐
│                  Kubernetes Control Plane                    │
│   ┌──────────────────────────────────────────────────────┐   │
│   │              StorageClusterReconciler                │   │
│   │  1. Get the CR through the manager's cache           │   │
│   │  2. Deletion: backend DELETE, then finalizer         │   │
│   │  3. Ensure the finalizer                             │   │
│   │  4. status.uuid != ""  → syncStatus                  │   │
│   │  5. status.uuid == ""  → reconcileCreate             │   │
│   └──────────────────────────────────────────────────────┘   │
│  StorageCluster CR   spec.*   status.uuid   status.phase     │
└──────────────────────────────────────────────────────────────┘
              │ HTTP (webapi client, service-account bearer token)
┌─────────────▼────────────────────────────────────────────────┐
│                  Simplyblock Control Plane                   │
│  GET    /api/v2/_meta/ready                                  │
│  POST   /api/v2/clusters/                                    │
│  GET    /api/v2/clusters/{cluster}                           │
│  DELETE /api/v2/clusters/{cluster}                           │
└──────────────────────────────────────────────────────────────┘
```

The CR is read through the manager's cache, so a reconcile can observe
`status.uuid == ""` immediately after `Status().Patch` has persisted a UUID. What
keeps that from becoming a second `POST` and a second backend cluster is the claim
rather than the read. §4.2's optimistic-lock patch returns 409 to a reconciler
holding a stale `resourceVersion`, and a pass that does get through re-enters
adoption, which finds the cluster by name and is idempotent. A direct read would
narrow the window without closing it, because the gap between reading and posting
is not the part that races.

### 4.2 Creation, and the lock that makes it single-shot

Creating a backend cluster is not idempotent, and two reconcilers that both
observe a cluster with no UUID would both create one. The claim is therefore made
in Kubernetes before the backend is touched, as the machine's first transition:

```
  no status.uuid
    │
    ▼
  Claiming              ← Status().Patch with MergeFromWithOptimisticLock
    │  409 Conflict → another reconciler owns the claim, requeue
    │  patched
    ▼
  CheckingControlPlane  ← GET /_meta/ready, emitting FDBNotReady on failure
    │  ready
    ▼
  Adoption?             ← Secret "simplyblock-{name}-upgrade" present?
    │  no                                    │ yes → Adopting (§4.3)
    ▼
  ResolvingConfig       ← backup credentials Secret, Vault URL, huge-page size
    │  valid
    ▼
  Creating              ← POST /clusters/; on failure look the cluster up by
    │  created            name and divert to Adopting
    ▼
  Persisting            ← CSI credentials Secret, then status.uuid and the rest
    │
    ▼
  phase: Online
```

**The mutex is the optimistic-lock patch, not the value it writes.**
`Status().Patch` with `MergeFromWithOptimisticLock` succeeds for exactly one
reconciler at a given `resourceVersion` and returns 409 to the rest, so persisting
the transition into `Claiming` is what makes creation single-shot. Any persisted
field would serve as the token. Making it the step means the field also says
something.

A failed `POST` is treated as a possible race rather than as a failure. The
controller looks the cluster up by name and adopts it if it is there, which covers
two reconciles that both passed the claim on different `resourceVersion`s, and a
response lost after the backend committed.

#### The phase and the step

```go
// StorageClusterPhase is where the operator has got to with this cluster.
// +kubebuilder:validation:Enum=Pending;Creating;Provisioning;Activating;Online;Shrinking;Rebalancing;Degraded;Unavailable;Suspended
type StorageClusterPhase string

// StorageClusterStep is one step of the creation path. There is one graph rather
// than a MultiConfig, because an entity has no spec.action to key one on.
// +kubebuilder:validation:Enum=Claiming;CheckingControlPlane;ResolvingConfig;Creating;Adopting;Persisting
type StorageClusterStep string
```

**The phase is the operator's creation path until the cluster exists, and the
control plane's lifecycle afterward.** `Pending` and `Creating` are the operator's
own. Every other value is a reading of the string the control plane reports, and
the mapping is stated once rather than left to be inferred from a switch:

| Control plane reports                                 | Phase          |
|-------------------------------------------------------|----------------|
| nothing yet                                           | `Pending`      |
| `in_creation`, `in_expansion`, `unready`              | `Provisioning` |
| `in_activation`                                       | `Activating`   |
| `active`                                              | `Online`       |
| `active`, `degraded`, or `read_only` with a removal   | `Shrinking`    |
| `active`, `degraded`, or `read_only` with a rebalance | `Rebalancing`  |
| `degraded`, `read_only`                               | `Degraded`     |
| `suspended`                                           | `Suspended`    |
| anything else                                         | `Unavailable`  |

**`Rebalancing` is read from the flag, over the serving statuses only.** The
control plane reports a rebalance as `is_re_balancing` beside the status rather
than as a status, because a cluster is active and rebalancing, or degraded and
rebalancing, at once. The phase reads the flag over `active`, `degraded`, and
`read_only`, since a rebalance is what makes most operations on the cluster
unavailable and the phase is the one column `kubectl get` shows. It never
replaces a phase that is not serving: a suspended cluster with a rebalance task
still queued is suspended first. `status.status` keeps the control plane's own
word beside it, and `status.rebalancing` the flag, which is how a rebalance on a
degraded cluster is told from one on an active cluster.

**`Shrinking` is read the same way, and over the rebalance.** The control plane
reports a removal in progress as `is_shrinking`, set while any node is in
`pending_removal`, `migrating_devices`, `migrating_lvols`, or `in_removal`. While
it runs the control plane degrades the cluster for the departing node and
rebalances that node's data onto the peers, so `Degraded` and `Rebalancing` are
both what a removal looks like, and the removal is what the phase names. Like
`Rebalancing`, it never replaces a phase that is not serving.

`Provisioning` and `Activating` exist because a cluster being built is not a
cluster that is broken. Without them `unready` and `in_activation` both read as
`Unavailable`, which reports a fault for the ordinary course of a deployment and
leaves the phase unable to say that the control plane was asked for something and
is doing it. `Activating` is separate from `Provisioning` rather than its last
step, because an expansion ends in an activation and so does recovery from a
suspension, long after anything was being built. `Unavailable` keeps its meaning
as the residue: a status this operator has no reading for, rather than every
cluster that is not currently serving.

`Adopting` is reached from two states rather than one: the upgrade Secret diverts
before any `POST`, and a `POST` that failed against an existing cluster diverts
after (§4.3). Both converge on `Persisting`. Declaring both edges makes that a
graph a reader can check rather than two `adoptExistingCluster` calls in unrelated
branches.

Each step carries a bound through `status.step.deadline`, so a control plane that
never becomes ready is a step that expires rather than a reconcile that repeats
forever, and a cluster stuck in `CheckingControlPlane` is distinguishable from one
still coming up.

### 4.3 Adoption

Adoption is how a backend cluster the operator did not create becomes a managed
one. Three paths reach it: an explicit upgrade Secret, a `POST` that failed
against a cluster which already exists, and a name lookup that finds one.

The upgrade path is the migration route off a Helm deployment. An operator finds
a Secret named `simplyblock-{clusterName}-upgrade` carrying `uuid` and `secret`,
fetches that cluster, and populates status from the response without posting
anything.

Adoption writes a Secret named `simplyblock-cluster-{name}` holding the UUID and
the cluster secret, owned by the CR through a controller reference.

Adoption copies the stripe and the fault tolerance from the cluster record into
`status`, and checks two create-time settings against what the object states.
A stretched follower is refused a cluster without sync replication.

**Every route refuses a cluster whose flex geometry the spec does not state.**
`flexGeometry` is fixed at create on the backend cluster and immutable on the
object, so an object adopted across a mismatch would misstate the cluster's
lvstore cluster size for the rest of its life, with nothing able to correct it.
The record's `flex_geometry` is compared with `spec.flexGeometry`, an unstated
field and a record that predates the setting both reading as off, and a
mismatch holds the cluster in `Adopting` with a `FlexGeometryMismatch` event
naming both values. The refusal comes before the cluster Secret is written, so
deleting the object leaves the backend cluster alone, and recreating it with
the record's value adopts it.

Nothing else of the create-time layout is read back or compared with the spec.

### 4.4 Steady-state synchronization

With a UUID present, the controller reads the cluster from the control-plane store
rather than from the HTTP API. An `updated` event on the cluster stream enqueues a
reconcile, which writes `status` from the streamed object
([`design-crd-model.md`](design-crd-model.md) §7.7). When `status`, `nqn`, and
`rebalancing` all match what is already recorded the reconcile returns without
patching, so a cluster whose state has not moved produces no writes.

The cluster stream is scoped to the API root rather than per cluster, so one
subscription serves every `StorageCluster` in every namespace. The rolling
restart's per-node reads come from the storage-node stream, which is scoped per
cluster (§7).

Two reads stay direct, because the control plane streams neither. The readiness
probe of §4.2 is a one-shot `GET /_meta/ready` per cluster creation, and the
DaemonSet pod readiness of §7.2 is a Kubernetes object rather than a control-plane
one. A `RequeueAfter` survives for those and as a slow backstop for a stream the
subscription manager has not yet noticed is dead. It is never how a change is
discovered.

The same reconcile re-upserts the CSI credentials Secret, reading the per-cluster
Secret and writing the aggregate entry the CSI driver consumes, which is how an
entry deleted or corrupted out of band is restored without intervention.

### 4.5 Deletion

The finalizer is `storage.simplyblock.io/storagecluster-finalizer`, which is the
group's `<lowercased kind>-finalizer` spelling and a rename of the one that ships
(§12). On deletion the
controller issues `DELETE /clusters/{cluster}?force=true`, and on any non-2xx
response requeues after 20 seconds and retries rather than removing the
finalizer, so a backend that is unreachable blocks the object instead of
orphaning the cluster behind it.

**Deleting a cluster brings it down completely.** Without `force` the control
plane refuses a cluster that still has storage nodes or pools, and its node
removal is an online drain onto the other nodes, which a cluster being deleted
has no use for and the one node of a single-node cluster cannot do. So the
delete is forced: the control plane shuts down and deletes every node without
migration and deletes every pool with its volumes. The cluster's `StorageNode`
objects are deleted after it, by their owner reference, and release without a
removal (design-storagenode.md §4.5). Its pools are deleted the same way, and a
pool still holds while a class is assigned or a claim is bound, though the data
behind it is gone.

**A cluster already gone is a cluster deleted.** A forced delete shuts every node
down before it removes the cluster, which can outlast the client's timeout. The
retry then finds the cluster gone: answered 404, or 401, because it authenticates
with the cluster's own secret, which went with the cluster. So a delete that is
refused is followed by a read of the control plane's cluster list as the
operator, and a cluster the list no longer carries releases the object. A list
that cannot be read says nothing, and the delete is retried.
The CSI credentials entry is removed next, and the finalizer last.

A CR with no `status.uuid` has nothing to delete, and its finalizer is removed
immediately.

---

## 5. StorageClusterOps: API

Declared in `operator/api/v1alpha2/storageclusterops_types.go`, short name
`scops`. The type is Appendix B.

### 5.1 Spec

```go
// StorageClusterOpsAction is the operation a StorageClusterOps performs.
// +kubebuilder:validation:Enum=Activate;Expand;Shutdown;Start;Restart;RollingRestart;CancelTask
type StorageClusterOpsAction string
```

`clusterRef` and `action` are `Required` as well as `+k8s:immutable`, so they are
immutable from creation rather than once set (§3.2). That is the correct strength:
an operation is the record of one thing done to one target, and re-pointing either
after the fact would make the record describe something that never happened. The
target is named rather than owned, because deleting the record of an operation must
never delete the cluster it operated on
([`design-crd-model.md`](design-crd-model.md) §3).

`refreshSNodeAPI` keeps a verb rather than taking an `enable` prefix: it
parameterizes one operation rather than turning a cluster capability on, which is
the class [`design-crd-model.md`](design-crd-model.md) §7.5 leaves outside the
`enableXyz`/`disableXyz` rule.

```yaml
apiVersion: storage.simplyblock.io/v1alpha2
kind: StorageClusterOps
metadata:
  name: roll-the-fleet
  namespace: simplyblock
spec:
  clusterRef: production
  action: RollingRestart
  rollingRestart:
    refreshSNodeAPI: true
```

### 5.2 Status

```go
// StorageClusterOpsPhase is the operation's own progress.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed;Aborted
type StorageClusterOpsPhase string
```

`Pending` means the operation holds no lock and has issued nothing. `Running` means
it holds the lock and its first side effect may have been issued (§6.2).
`Succeeded` and `Failed` are the terminal outcomes, and `Aborted` is the third:
a rolling restart holding on a degraded cluster is the one operation an
administrator has a reason to call off, and a called-off operation did not go
wrong.

`status.phase` and `status.step.state` each carry a `+kubebuilder:printcolumn`, so
`kubectl get scops` answers where an operation is without a `describe`.

#### Examples

An operation that is one call and one wait, in flight:

```yaml
apiVersion: storage.simplyblock.io/v1alpha2
kind: StorageClusterOps
metadata:
  name: activate-production
  namespace: simplyblock
spec:
  clusterRef: production
  action: Activate
status:
  phase: Running
  step:
    state: Awaiting
    deadline: "2026-08-28T09:25:00Z"
  message: waiting for the cluster to report active
  startedAt: "2026-08-28T09:20:11Z"
  observedGeneration: 1
```

A rolling restart part-way through its walk. This is the status worth reading
twice, because the position is split across two fields on purpose: `step` is where
the machine has got to within one node, and `rollingRestart` is which node that is
(§7).

```yaml
apiVersion: storage.simplyblock.io/v1alpha2
kind: StorageClusterOps
metadata:
  name: roll-the-fleet
  namespace: simplyblock
spec:
  clusterRef: production
  action: RollingRestart
  rollingRestart:
    refreshSNodeAPI: true
status:
  phase: Running
  step:
    state: RestartingNode
    deadline: "2026-08-28T09:41:30Z"
  rollingRestart:
    nodes:
      - 1a4f7c22-0e6b-4a19-9c33-b8d2e5f10477
      - 7b90d3e4-52a1-4f0c-8d76-3ca9017be255
      - c2e58f16-9d47-4b83-a015-6f4b8e2d3901
    nodeIndex: 1
  message: "Node 2/3 (7b90d3e4-52a1-4f0c-8d76-3ca9017be255): RestartingNode"
  startedAt: "2026-08-28T09:31:44Z"
  observedGeneration: 1
```

The same operation holding because a peer is down, which is the state §7.2 exists
to make legible:

```yaml
status:
  phase: Running
  step:
    state: CheckingPeers
    deadline: "2026-08-28T10:05:00Z"
  rollingRestart:
    nodes: [1a4f7c22-…, 7b90d3e4-…, c2e58f16-…]
    nodeIndex: 2
  message: "Node 3/3 (c2e58f16-9d47-4b83-a015-6f4b8e2d3901): waiting for peer nodes"
```

`nodeIndex` is 2 with three nodes, so two are done and the walk is holding before
touching the third. Nothing has been sent to that node: `CheckingPeers` performs no
side effect, and its deadline is what turns an indefinite hold into a step the
controller can report on (§7.2).

A terminal operation, which stays as the audit record:

```yaml
status:
  phase: Succeeded
  step:
    state: Rebalancing
  rollingRestart:
    nodes: [1a4f7c22-…, 7b90d3e4-…, c2e58f16-…]
    nodeIndex: 3
  message: all 3 nodes restarted
  startedAt: "2026-08-28T09:31:44Z"
  completedAt: "2026-08-28T09:58:02Z"
  observedGeneration: 1
```

`nodeIndex` equals `len(nodes)`, which is what completion means (§7.1). `step.state`
holds the last node's terminal step and carries no deadline, because `Rebalancing`
completed rather than expiring.

### 5.3 The step machine

[`design-crd-model.md`](design-crd-model.md) §3.1 requires every `Ops` kind to
carry a `status.step` holding the serialized snapshot of a declared
`atlas-lib/statemachine` graph, rather than a position the reconciler decides
inline. `StorageClusterOps` serves seven actions, so it takes the `MultiConfig` form:
one graph per action over one step type.

```go
// StorageClusterOpsStep is the union of every action's steps; which steps belong
// to which action is declared by the graph rather than by this type.
// +kubebuilder:validation:Enum=Requesting;Awaiting;ShuttingDown;Starting;CheckingPeers;ShuttingDownNode;RefreshingPod;AwaitingPod;RestartingNode;Rebalancing
type StorageClusterOpsStep string
```

**Every value is PascalCase**, which is the rule for an enum this API group defines
rather than a choice this kind makes: it matches `status.phase` beside it, and it
matches every enum core Kubernetes owns
([`design-crd-model.md`](design-crd-model.md) §7.8). §12 is what the rename
costs.

**The stored form is `statemachine.KubeSnapshot`, shared with every other `Ops`
kind rather than declared here** ([`design-crd-model.md`](design-crd-model.md)
§3.1). The enum above types the step in Go and constrains the `MultiConfig`, and the
same values appear once more as a CEL rule on `status.step`, which is what an
`Enum` marker would do if a marker could reach a field of a type another module
declares. Those two lists and the graphs are kept level by a test over
`statemachine.DeclaredMultiStates`, not by review.

**A stored step the graph does not declare fails the operation.**
`MultiConfig.FromSnapshot` returns `ErrUnknownState` naming the value and the
states that were declared, and the controller records that as `Failed` rather
than requeuing: an unrecognized step is a downgrade, a hand-edited resource, or a
rename that shipped without a conversion, and none of those resolve by trying
again. A step belonging to a different action is the case the CEL rule cannot
catch, because the rule is the union over the kind and the graph is per action.

Each action's graph is specified with that action: §6.3 for the four that are one
call and one wait, §6.4 for `Restart`, and §7 for `RollingRestart`. Two properties
hold across all of them.

**The union stops being a union.** One `status.step` field serves all six actions,
so nothing in the type prevents an `Activate` from reporting `Rebalancing`. The
per-action graph makes that an `IllegalTransitionError` at the point of the write.

**Every graph is validated, not only the one in hand.** `MultiConfig` checks all
six whenever a machine is built for any of them, so a bad edge in
`RollingRestart`, which is the action least often exercised and the most expensive
to exercise, is caught by any test that builds a machine at all.

---

## 6. StorageClusterOps: Controller

`StorageClusterOpsReconciler`, in `controllers/cluster/storageclusterops_controller.go` and
`controllers/cluster/rollingrestart.go`.

### 6.1 Reconcile

```
  CR observed
    │
    ▼
  Deleting?          ← release the lock, remove the finalizer, stop
    │  no
    ▼
  Finalizer present? ← add it and return, so the lock can always be released
    │  yes
    ▼
  Terminal phase?    ← release the lock again best-effort, remove the finalizer
    │  no
    ▼
  Get the cluster    ← not found → Failed
    │  found
    ▼
  Lock free?         ← held by another ops → stay Pending, requeue after 10s
    │  free or ours
    ▼
  Acquire the lock   ← optimistic-lock patch; 409 → requeue after 5s
    │
    ▼
  Pending → Running  ← stamp startedAt
    │
    ▼
  Dispatch on spec.action
```

The terminal-phase branch releases the lock a second time on purpose. A crash
between persisting `Succeeded` and clearing `activeOpsRef` would otherwise leave
the cluster locked by a finished operation forever, and the release is idempotent
(§8).

Watching only `StorageClusterOps` would leave a queued operation waiting up to
its 10-second requeue after the lock frees. `clusterToOpsRequests` maps a
`StorageCluster` event back to every operation targeting it, so a release wakes
the queue immediately.

**The two unsuccessful outcomes of an acquisition are waited on differently, and
neither wait is zero.** A lock another operation visibly holds frees when that
operation's work finishes, which is what the 10-second backstop is sized for. A
409 is not that: the object moved between this pass's read and its write, so who
holds the lock now is one read away, and the pass backs off by 5 seconds instead.
Requeueing a refused patch immediately would be a spin — it burns a pass to
re-read a value that has not settled, and it does so fastest exactly when
contention is highest. The creation claim of §4.2 backs off by the same 5 seconds
and for the same reason, since it is the same kind of refusal on a different
object.

### 6.2 The persisted position is the write-ahead record

A side effect is preceded by a write, so that a process dying between the two
restarts into a state saying the call may already have landed. Two levels carry
that, and neither needs a flag beside it.

`status.phase` carries the outer one. `Pending` means the operation holds no lock
and has issued nothing. `Running` means it holds the lock and its first side effect
may have been issued. The transition is persisted before dispatch, so a restart
never re-enters an action believing nothing has happened.

`status.step` carries the per-step one. A step is persisted before the side effect
that step performs, so a restart finds the step recorded rather than deciding
afresh whether to make the call.

**A recorded step whose side effect never fired is indistinguishable from one whose
did, and that is safe rather than merely tolerated.** Every step's completion
condition is a predicate over current state rather than an observation of a
transition (`design-crd-model.md` §7.7), and every call a step makes is skipped
when its target is
already at or past the state that call would produce, so a node already `offline`
receives no second shutdown. The question a `triggered` flag answers is therefore
one this controller never asks: it reads the state and either acts or advances.

No `status.triggered` and no per-step equivalent appear anywhere in §5, because
neither would carry information the position does not.

### 6.3 Actions

Five of the seven are one call and one wait, and share a two-step graph:

```
Activate, Expand, Shutdown, Start, CancelTask
    Requesting ──► Awaiting
      ← POST the action        ← wait for the completion condition below
```

The completion condition is evaluated against streamed state in the target model,
against the streamed cluster object (§4.4).

| Action           | Backend call                                          | Completion condition                  |
|------------------|-------------------------------------------------------|---------------------------------------|
| `Activate`       | `POST /api/v2/clusters/{cluster}/activate`            | `status == active`                    |
| `Expand`         | `POST /api/v2/clusters/{cluster}/expand`              | `status == active`                    |
| `Shutdown`       | `POST /api/v2/clusters/{cluster}/shutdown`            | `status != active`                    |
| `Start`          | `POST /api/v2/clusters/{cluster}/start`               | `status == active`                    |
| `CancelTask`     | `POST /api/v2/clusters/{cluster}/tasks/{task}/cancel` | The task leaves `status.tasks` (§3.4) |
| `Restart`        | `Shutdown`, then `Start` (§6.4)                       | `status == active`                    |
| `RollingRestart` | A per-node state machine (§7)                         | Every node processed                  |

**`CancelTask` is the one action with nothing to call yet.** The v2 API lists tasks
and reads one by ID, and offers no cancel for them (§9), so the action is specified
and blocked rather than specified and buildable. Its completion condition needs the
task stream either way, since a cancel the control plane accepted is one it finishes
in its own time.

The endpoint column keeps the control plane's own lowercase paths. A URL segment
is the control plane's vocabulary rather than this group's, which is the same
distinction that keeps `status == active` lowercase: only a value this API defines
is PascalCase.

**`CancelTask` is the only action whose target is inside the cluster rather than the
cluster itself.** `spec.cancelTask.taskID` names one entry of `status.tasks` by its
control-plane ID, which is why §3.4 makes the ID the address: an index would name a
different task after the next stream frame reordered the list. The operation is
otherwise an ordinary one, taking the cluster's lock like every other, because a
cancellation and a shutdown arriving together are two things the cluster should not be
doing at once.

**Its completion condition is the task leaving the list.** A cancel the control plane
accepted is a cancel it has started, and it finishes the stopping in its own time, so `Awaiting` waits for the stream to report the task gone from the running and
pending set, and `TaskCanceled` is emitted then (§10.1). That is the same rule §7.7 of
[`design-crd-model.md`](design-crd-model.md) states for every step in the group, and
the same reason it is stated.

**Canceling a task that is already gone succeeds.** The task finished on its own
between the operation being written and its `Requesting` step, which is the outcome the
operation asked for reached by another route. A 404 from the cancel endpoint is
therefore success, and the distinction between "canceled" and "finished first" is in
the events rather than in the operation's phase.

### 6.4 Restart is a client-side sequence

The control plane has no cluster restart endpoint, so `Restart` sequences a
shutdown and a start. That makes it the one action with two side effects. Each
call is a step of its own and each wait another, so that no step makes its call
and then waits in place:

```
  Requesting     ← POST /shutdown (abortable: nothing has been asked for yet)
    │
    ▼
  ShuttingDown   ← wait for every storage node to be down
    │
    ▼
  Starting       ← POST /start, once
    │
    ▼
  Awaiting       ← wait for status == active
    │
    ▼
  (terminal; the phase moves to Succeeded)
```

The waits read the storage nodes and not only the cluster's status. The control
plane reports `suspended` while it is still shutting nodes down one at a time,
so a shutdown is finished when no node is online, suspended, going down, or
restarting; a `Shutdown` operation waits on the same reading. The start is
issued once because a second `start` arriving while the first is carried out
makes the control plane shut the nodes down and begin again: a step that posted
it and then waited for `active` posted it again each time its claim lapsed, and
the restart never finished (lab, 2026-12-30).

A server-side restart endpoint would collapse this graph to the two-step shape the
other four actions use (§9), which is a reason to ask for one rather than a reason
to wait.

---

## 7. Rolling Restart

The other five actions are one call and one wait. This one walks every storage node
in the cluster sequentially, so it is the only action whose progress has to survive
an operator restart.

**The graph covers one node, and the walk is the field beside it.**

```
RollingRestart, one machine lifetime per node
    CheckingPeers ──► ShuttingDownNode ──┬──► RefreshingPod ──► AwaitingPod ──┐
                                         │                                    │
                                         │                                    ▼
                                         └──────────────────────► RestartingNode ──► Rebalancing
```

`Rebalancing` is terminal, so `IsTerminal()` answers "this node is done" and the
machine never carries a cycle. Starting the next node is `Machine.Reset()`, which
returns to `CheckingPeers`, clears the deadline, validates no edge, and runs no
hook. That is the right primitive: entering `CheckingPeers` for node five is not a
transition out of node four's `Rebalancing`, and declaring it as one would make the
graph cyclic and `IsTerminal()` useless. Because `Reset` runs no hook, whatever
entering `CheckingPeers` implies is the controller's to do on the next pass, which
it does anyway because the peer check is that step's work.

Clearing the deadline is what gives each node its own budget: a twenty-node walk is
bounded per step per node rather than by one deadline covering all of them.

`status.step` is therefore not the whole position. It says where the machine has got
to within the node being restarted, and `status.rollingRestart` says which node that
is. Neither is complete without the other, which is why the node list is not machine
state:

```go
// Nodes is the ordered list of storage node UUIDs this action covers, written
// once when the walk starts and not modified afterward.
Nodes []string `json:"nodes,omitempty"`

// NodeIndex is the position in Nodes of the node being restarted. No omitempty:
// zero is a valid index, and a field that disappears at zero makes "the first
// node" and "unset" the same wire value.
NodeIndex int32 `json:"nodeIndex"`

// Skipped are the nodes of Nodes the walk passed over without restarting them,
// in walk order.
Skipped []string `json:"skipped,omitempty"`
```

An immutable list with an index is what makes advancing one increment rather than a
removal and an append that have to agree, keeps the order the walk was planned in
to the end instead of draining it away, and gives §7.3 its progress report without
counting anything.

### 7.1 Initialization

The action holds its cluster's lock and is `Running` before anything is listed,
which is the write-ahead for the whole walk (§6.2). It then lists the cluster's
storage nodes and writes `nodes` in the order it will restart them, `nodeIndex` at
zero, and `status.step` at `CheckingPeers`.

`nodes` is written once. A reconcile that finds it populated does not re-list, so a
node added to the cluster mid-walk is not restarted and a node removed mid-walk is
skipped when the walk reaches it. Both follow from a rolling restart being over the
fleet it was started against, and neither is a failure.

**A node leaving the cluster is never walked.** A node in any removal status
(`pending_removal`, `migrating_devices`, `migrating_lvols`, `in_removal`, `removed`,
or `removed_failed`) belongs to its removal: a shutdown writes over the removal's
status, and a restart brings the node back into service mid-removal. Such a node is
left out of `nodes`, and a planned node whose removal starts mid-walk is skipped,
the same as one the control plane stops listing. Where that node is one of a batch
already sized, it stops being a node of the batch and is a peer again: its removal
holds the rest of the batch, as a removal holds any walk.

**A skip is recorded as a skip.** The walk records a skipped node in
`status.rollingRestart.skipped` when the skip is first seen, emits `NodeSkipped`
rather than `NodeRestarted`, and advances at once past a batch (§7.4) with no node
left to act on. The success message counts only the nodes restarted and names the
ones skipped, so a walk that passed over a node does not report it as restarted.

### 7.2 The steps

`RefreshingPod` and `AwaitingPod` are entered only when
`spec.rollingRestart.refreshSNodeAPI` is set. Without it, `ShuttingDownNode` goes
straight to `RestartingNode`.

| Step               | Side effect on entry                                                                           | Complete when                               |
|--------------------|------------------------------------------------------------------------------------------------|---------------------------------------------|
| `CheckingPeers`    | None                                                                                           | Every peer node is `online`                 |
| `ShuttingDownNode` | `POST /storage-nodes/{node}/shutdown?restart=true`, skipped if it is at or after `in_shutdown` | The node is `offline` or beyond             |
| `RefreshingPod`    | Delete this node's storage-node DaemonSet pod, forcing an image pull                           | The pod is gone                             |
| `AwaitingPod`      | None                                                                                           | The replacement pod is `Ready`              |
| `RestartingNode`   | `POST /storage-nodes/{node}/restart`, skipped if the node is already `in_restart` or `online`  | The node is `online`                        |
| `Rebalancing`      | None                                                                                           | The cluster reports `is_re_balancing` false |

`Rebalancing` completing advances the walk: `nodeIndex` increments and the machine
resets. Success is `nodeIndex` reaching `len(nodes)`.

**A step completes on a state, not on a transition.** The "complete when" column is
a predicate over current state, deliberately: a step that waited to observe a
particular state would never complete against a coalescing stream, which delivers
current truth rather than an edit log. A node moving from `in_shutdown` to `offline`
to `in_restart` to `online` between two deliveries arrives as `online` once, and
`ShuttingDownNode` has to accept that. Polling has the same weakness and hides it
behind a short interval, so a predicate is the correct shape whether the state
arrives by stream or by poll (`design-crd-model.md` §7.7).

**The pre-shutdown peer check is the safety property of the whole action.** Taking a
node down while another is already offline can exceed the cluster's fault tolerance
and lose data, so `CheckingPeers` gates every shutdown on all peers being online and
the walk holds there rather than proceeding. Holding is reported in `status.message`
as `waiting for peer nodes`. A removal still running, or one the control plane gave up
on, is a peer that is not online and holds the walk, because restarting a node while
another is being rebuilt away puts two nodes' data at risk at once. A removed node does
not: the control plane keeps its record with the status `removed`, and it is gone from
the cluster whatever the record says. The step's deadline is what distinguishes a walk holding
because the cluster is degraded from one holding because of a bug.

**The shutdown is sent with `restart=true`.** It tells the control plane that the
node is started again by the walk's next steps, and the control plane then leaves two
of its floors out of the shutdown's judgment: the node floor and the data-device
floor. Their `ndcs+2*npcs` is headroom to rebuild onto after a node is lost, and a
restart loses nothing. A three-node 1+1 cluster sits exactly at both, so a plain
shutdown of any of its nodes is refused and the walk could never start. Every other
guard of a graceful shutdown still applies: the fault tolerance, the failure-domain
floor that §7.4 relies on, and pages that a migration left without full fault
tolerance. A control plane that predates the parameter ignores it and refuses as
before.

### 7.3 Progress

`status.message` carries `Node 2/5 (uuid): restarting`, read off `nodeIndex` and
`len(nodes)`, so `kubectl describe scops` shows the position in the walk without
reading the cluster CR. A batch of several nodes (§7.4) reads `Nodes 5-8/12:
restarting`, by its range: a failure domain can hold more nodes than a message has
room for, and `status.rollingRestart.nodes` lists them.

### 7.4 Batches: a failure domain is restarted together

The walk moves a batch at a time, and everything above reads "node" for a batch of
one, which is every batch of a cluster outside failure-domain mode. The graph is
unchanged. Each step acts on every node of the batch and completes when it has for
all of them.

**A batch is the nodes of one failure domain when a whole failure domain may be
down.** That is a cluster with `spec.enableFailureDomains` set, every node in a
failure domain, and whose remaining failure domains keep the control plane's
floor. The control plane refuses a planned shutdown that leaves fewer
failure domains with an online node than a stripe has chunks. A failure domain
is therefore the unit only when the failure domains that remain keep that floor:
`domains - tolerance >= ndcs + npcs`, where `tolerance` is the number of units
the storage can afford down at once (`status.maxFaultTolerance`, read as 1 when
unknown). Otherwise, the unit stays the node. 1+1 on three failure domains at a
tolerance of 1 is walked by domain, 2+1 on three by node, and 2+2 at a
tolerance of 2 takes six. The chunks of a stripe are spread as evenly as possible
over the failure domains, so each then holds one chunk, and every node of one
failure domain down costs a stripe no more than one node down does. With exactly
`ndcs + npcs` failure domains the control plane refuses the shutdown of the last
node of a failure domain while the others of the domain are down, and with fewer
one of them holds several chunks of a stripe and the control plane refuses the
second shutdown in it: on both the walk stays at one node per batch. This is the
control plane's own rule read ahead of time, and the control plane still decides
every shutdown when it is asked for.

```go
// BatchSize is how many nodes, starting at NodeIndex, are being restarted
// together. Zero is an object written before the field existed and reads as one.
BatchSize int32 `json:"batchSize,omitempty"`

// Calls are the control-plane calls made for the batch's nodes in the current
// step, each trusted to be in flight until its lease runs out.
Calls []RollingRestartCall `json:"calls,omitempty"`
```

`nodes` lists the nodes of one failure domain next to each other, so a batch is a
position and a length. The size is written with `nodeIndex`, in the write that
plans the walk and in each write that advances it, from the fleet as it stands
then. The two are one position, and a walk resumed with the index and not the size
would take the rest of its own batch for offline peers.

| Step               | Over a batch                                                                                                                   |
|--------------------|--------------------------------------------------------------------------------------------------------------------------------|
| `CheckingPeers`    | The peers are every node outside the batch. A node of the batch already down holds nothing                                     |
| `ShuttingDownNode` | One node after another, because the control plane refuses a shutdown while another node of the cluster is shutting down        |
| `RefreshingPod`    | Every pod of the batch                                                                                                         |
| `AwaitingPod`      | Every replacement pod is `Ready`                                                                                               |
| `RestartingNode`   | Every node is asked on the same pass. The control plane restarts the nodes of a failure domain that is wholly down in parallel |
| `Rebalancing`      | Once for the batch, which is what makes a large fleet take a walk per failure domain instead of a walk per node                |

**One call per node needs one record per node.** `status.step.claim` holds one
claim for the step, and a batch makes one call per node in it. The passes that
follow a restart still read every node of the batch as offline until the control
plane has moved them, so each of those passes would ask again. `calls` holds a
record per node, written before the call at the version the pass read the
operation at, with the same lease a step's claim has. The records are a step's
data, as its claim is: the write that records a step transition clears them, so a
record of another step is never there for a step to read, and the write that
advances the walk to the next batch clears them too.

A batch of one node keeps no record and makes its call under the step's own
claim, as every walk did before batches. A cluster without failure domains walks
one node at a time, and it has to go on doing so against an API server whose CRD
predates `calls` and drops the field, where a record per node is never stored
and the call would not be made.

**A batch stops at the owner's cap.** `spec.maxConcurrentWorkerRestarts` caps the
workers that are down at once, and a rolling restart takes workers down as surely
as a drain does. A batch is therefore the nodes of one failure domain up to that
many workers, and the rest of the domain is the next batch. The cap counts
workers and a batch counts nodes, so the nodes of one worker, the two sockets of
a host, count once: the control plane reports a node's worker as its management
address. A cluster that states no cap takes the whole failure domain. The walk
did not read the field at all, which went unnoticed while a walk took one node at
a time.

**The peers are asked about before every shutdown.** `CheckingPeers` passes once
for the batch, and the shutdowns of a batch follow one another, minutes apart. A
node of another failure domain that fails in between is a chunk gone from stripes
the next node of the batch holds a chunk of. `ShuttingDownNode` therefore asks
the same question before each call: with nodes of the batch already down the
batch ends there, as it does on a refusal, and with none down the walk holds
with `PeerNodeNotOnline`. That hold is on the budget of `ShuttingDownNode`, and
a peer that stays down past it fails the operation with nothing of the batch
down, which is where a refused first shutdown ends too. A node the walk has
already asked to shut down is not asked about again: it is on its way down, and
it stays in its batch.

**A refused shutdown ends the batch at the nodes already down.** The control plane
can refuse a later node of a batch for a reason that was not there when the batch
was sized: a rebalance that started, a journal still replicating, a migration
running on some node. Holding there would keep part of a failure domain down for
as long as the refusal lasted. The walk writes the smaller `batchSize` instead,
emits `BatchShortened`, restarts the nodes already down, and walks the refused node
next as the first node of a new batch. That batch is sized as any other, so the
refused node takes the rest of its failure domain with it, and a refusal there
holds the walk with nothing down, as it does for any first node. A call that failed for a passing reason is treated the
same way, because the two cannot be told apart and a shorter batch costs only time.

The budget of `ShuttingDownNode` is that of one shutdown, and the first call
for each node of a batch starts it again: the deadline is written with the
record of the call. A batch whose shutdowns shared one budget failed on a late
node with part of a failure domain down and nothing set to bring it back. A
call made again for the same node, after its lease ran out, starts no budget,
so a shutdown that never takes still fails the step. The other step deadlines
are per batch, and the restarts of a batch are asked for together.

---

## 8. Mutual Exclusion

`status.activeOpsRef` on the `StorageCluster` names the operation currently
allowed to act on it, which is the lock every entity in this group carries under
that name ([`design-crd-model.md`](design-crd-model.md) §3.2). That document
states the mechanism: an optimistic-lock acquisition, an idempotent release that
checks ownership, and a release on every terminal path. What is specific to this
kind is below.

**One operation per cluster is what the blast radius requires.** A cluster-wide
operation touches every node beneath it, so two at once would interleave restarts
across a fleet with no defined ordering. A second operation is admitted, sits at
`Pending`, and runs when the lock frees, which costs nothing because `Pending` is
where an operation starts anyway.

The release is `releaseClusterLock`, reached from the terminal transition through
`succeedOps` or `failOps`, from the terminal-phase branch of a later reconcile,
and from the finalizer `storage.simplyblock.io/storageclusterops-finalizer`. The
finalizer is the one that matters most, because `kubectl delete` on a running
operation would otherwise leave the cluster locked by an object that no longer
exists.

**A rolling restart holds the lock for the whole walk**, which on a large fleet is
the longest any operation holds one. Nothing bounds how long a queued operation
waits behind it, and `simplyblock_storagecluster_operation_lock_wait_seconds` (§10.2) is what
makes that wait a measurement rather than an anecdote.

---

## 9. Backend API Requirements

| Method   | Endpoint                                                   | Notes                                                                                                                                                 |
|----------|------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------|
| `GET`    | `/api/v2/_meta/ready`                                      | Readiness gate before creation. Non-2xx emits `FDBNotReady` and requeues                                                                              |
| `POST`   | `/api/v2/clusters/`                                        | Not idempotent, which is why §4.2 claims the slot in Kubernetes first. Carries `flex_geometry` only when `spec.flexGeometry` is `true` (§3.1)         |
| `GET`    | `/api/v2/clusters/?watch=true`                             | The cluster stream every status write and completion check reads (§4.4). Root-scoped, and an SSE subscription rather than a `GET` that returns        |
| `GET`    | `/api/v2/clusters/{cluster}/storage-nodes/?watch=true`     | The node stream the rolling restart reads (§7). One per cluster, and the same subscription [`design-storagenode.md`](design-storagenode.md) §12 opens |
| `GET`    | `/api/v2/clusters/{cluster}/tasks/?watch=true`             | The task stream `status.tasks` mirrors (§3.4), and what `CancelTask` waits on for the task to leave the list (§6.3). One per cluster                  |
| `DELETE` | `/api/v2/clusters/{cluster}`                               | Retried until it succeeds, and the finalizer is not removed before it does                                                                            |
| `POST`   | `/api/v2/clusters/{cluster}/activate`                      | Must tolerate a repeat, because a step recorded without its call having fired re-issues it (§6.2)                                                     |
| `POST`   | `/api/v2/clusters/{cluster}/expand`                        | Takes no parameters (§13, Q1)                                                                                                                         |
| `POST`   | `/api/v2/clusters/{cluster}/shutdown`                      | Used by `Shutdown` and as the first half of `Restart`                                                                                                 |
| `POST`   | `/api/v2/clusters/{cluster}/tasks/{task}/cancel`           | Used by `CancelTask`. A 404 is success, since a task already gone is a task not running (§6.3). **Not provided today**                                |
| `POST`   | `/api/v2/clusters/{cluster}/start`                         | Used by `Start` and as the second half of `Restart`                                                                                                   |
| `POST`   | `/api/v2/clusters/{cluster}/storage-nodes/{node}/shutdown` | Per-node, in the rolling restart walk                                                                                                                 |
| `POST`   | `/api/v2/clusters/{cluster}/storage-nodes/{node}/restart`  | Per-node, in the rolling restart walk                                                                                                                 |

**The three `?watch=true` rows are Server-Sent-Events subscriptions rather than
requests that return**, and all three are served.
`design-sse-push-notifications.md` owns the wire contract and the subscription
manager, `internal/cpinformer/subscriptions` holds one subscription per row,
and [`design-crd-model.md`](design-crd-model.md) §7.7 is the rule that makes
every controller here read streamed state rather than poll for it. §12.1 is
what each replaced.

The plain `GET` beside each of them is still made, and not as a leftover: a
cache is read only once its scope reports synced, and until then the same route
without `?watch=true` is what answers.

**Two calls the control plane does not provide at all.** There is no cluster
restart, which is why `Restart` is a client-side sequence (§6.4). A server-side
restart would collapse the `Restart` graph to the two-step shape the other four
actions use (§6.4).

The second is the task cancel. The v2 API lists tasks and reads one by ID, and the
only cancel it offers is the volume migration's `DELETE`, so `CancelTask` (§6.3) has
nothing to call yet. It is the action's whole first step, which makes this the
prerequisite the action cannot ship without, unlike the restart, which only
simplifies a graph that already works.

---

## 10. Observability

The two controllers emit events already and export no metric at all. The events
table below is therefore additions to a surface that exists, and the metrics table
is new infrastructure: the only metrics in this area belong to the auto-rebalancer,
in `operator/internal/controllers/volume/rebalancer_metrics.go` and
`operator/internal/autoplacement/metrics.go`, and they describe rebalancing rather
than the cluster or its operations. An operation that walks twenty nodes and holds
the cluster lock for an hour has to be measurable as more than a changing
`status.message`.

### 10.1 Kubernetes events

Events need a target object, and both kinds are their own. An event about the
cluster's own reconcile goes on the `StorageCluster`, which is what an
administrator has open. An event about an operation goes on the
`StorageClusterOps`, which outlives the operation as its audit record and is what
`kubectl describe scops` shows.

| Event                                                                                                                                           | Type      | Reason                   | On                  |
|-------------------------------------------------------------------------------------------------------------------------------------------------|-----------|--------------------------|---------------------|
| The control plane is not ready to accept a creation                                                                                             | `Warning` | `FDBNotReady`            | `StorageCluster`    |
| The backup credentials Secret cannot be resolved                                                                                                | `Warning` | `BackupCredentialsError` | `StorageCluster`    |
| A user-supplied field failed validation                                                                                                         | `Warning` | `InvalidConfig`          | `StorageCluster`    |
| The creation call was rejected by the control plane                                                                                             | `Warning` | `ClusterCreationFailed`  | `StorageCluster`    |
| An existing backend cluster was adopted rather than made                                                                                        | `Normal`  | `ClusterAdopted`         | `StorageCluster`    |
| The backend cluster to be adopted has a flex geometry the spec does not state, so the adoption is refused                                       | `Warning` | `FlexGeometryMismatch`   | `StorageCluster`    |
| The operation is waiting for another to release the lock                                                                                        | `Normal`  | `OperationQueued`        | `StorageClusterOps` |
| The operation acquired the lock and started                                                                                                     | `Normal`  | `OperationStarted`       | `StorageClusterOps` |
| The operation finished successfully                                                                                                             | `Normal`  | `OperationSucceeded`     | `StorageClusterOps` |
| The operation failed                                                                                                                            | `Warning` | `OperationFailed`        | `StorageClusterOps` |
| The operation was canceled                                                                                                                      | `Normal`  | `OperationAborted`       | `StorageClusterOps` |
| A step's deadline expired                                                                                                                       | `Warning` | `StepDeadlineExceeded`   | `StorageClusterOps` |
| The walk is holding because a peer node is not online                                                                                           | `Warning` | `PeerNodeNotOnline`      | `StorageClusterOps` |
| A backend task finished                                                                                                                         | `Normal`  | `TaskCompleted`          | `StorageCluster`    |
| A backend task was canceled                                                                                                                     | `Normal`  | `TaskCanceled`           | `StorageCluster`    |
| The walk advanced to the next node                                                                                                              | `Normal`  | `NodeRestarted`          | `StorageClusterOps` |
| The walk passed over a node that left the cluster                                                                                               | `Normal`  | `NodeSkipped`            | `StorageClusterOps` |
| The control plane reports the cluster degraded (raised once, on the change of its status, even while a rebalance or shrink stands in the phase) | `Warning` | `ClusterDegraded`        | `StorageCluster`    |
| The control plane reports the cluster read-only: its volumes take no writes                                                                     | `Warning` | `ClusterReadOnly`        | `StorageCluster`    |
| The control plane reports the cluster suspended                                                                                                 | `Warning` | `ClusterSuspended`       | `StorageCluster`    |
| The control plane reports a status the operator has no reading for                                                                              | `Warning` | `ClusterUnavailable`     | `StorageCluster`    |
| The cluster is active again after one of the four above                                                                                         | `Normal`  | `ClusterRecovered`       | `StorageCluster`    |

`ClusterCreationFailed` carries the HTTP status and the full response body, so the
cause is visible in `kubectl describe` without reading controller logs.

**`OperationSucceeded` is one reason for all six actions rather than one each.**
The action is already in `spec.action` and on a print column, so encoding it in the
reason name tells a reader nothing and gives anyone alerting on completion six
reasons to match instead of one.

**`PeerNodeNotOnline` is the load-bearing one.** Holding for a peer is correct
behavior, and without an event it is indistinguishable from a stalled controller.

### 10.2 Prometheus metrics

| Metric                                                              | Labels                        | Description                                                                                    |
|---------------------------------------------------------------------|-------------------------------|------------------------------------------------------------------------------------------------|
| `simplyblock_storagecluster_operation_duration_seconds`             | `cluster`, `action`, `result` | Histogram of operation durations from lock acquisition to a terminal phase                     |
| `simplyblock_storagecluster_operations_total`                       | `cluster`, `action`, `result` | Operations reaching a terminal phase, by `succeeded`, `failed`, and `aborted`                  |
| `simplyblock_storagecluster_operation_step_duration_seconds`        | `cluster`, `action`, `step`   | Histogram of per-step durations, which is where a slow operation is actually slow              |
| `simplyblock_storagecluster_operation_step_deadline_exceeded_total` | `cluster`, `action`, `step`   | Steps that ran out of time, including those that expired while the operator was down           |
| `simplyblock_storagecluster_operation_lock_wait_seconds`            | `cluster`, `action`           | Histogram of time spent `Pending` behind another operation's lock                              |
| `simplyblock_storagecluster_operation_active_state`                 | `cluster`                     | Gauge, 1 while `status.activeOpsRef` is set, so a lock held by a finished operation is visible |
| `simplyblock_storagecluster_rolling_restart_peer_hold_seconds`      | `cluster`                     | Histogram of time the rolling restart held for a peer node to come back online                 |
| `simplyblock_storagecluster_rolling_restart_node_index_count`       | `cluster`                     | Gauge of `nodeIndex`, against the `nodes` length, so walk progress is graphable                |
| `simplyblock_storagecluster_rolling_restart_node_count`             | `cluster`                     | Gauge of how many nodes the running walk covers, which is the length the index is read against |
| `simplyblock_storagecluster_phase_state`                            | `cluster`, `phase`            | Gauge, 1 for the cluster's current phase (§4.2), so a cluster stuck in `Creating` is alertable |

Every metric carries `cluster`, matching the rebalancer's existing convention, so
one dashboard covers a multi-cluster deployment.

**Three of these exist to answer questions the design otherwise cannot.**
`simplyblock_storagecluster_operation_active_state` is the alert for a leaked lock: the release paths
in §8 are idempotent and run on three separate paths precisely because a lock held
by a terminal operation would block the cluster forever, and a gauge is how that
state is noticed rather than reported. `peer_hold_seconds` makes the §7.2 hold a
measurement rather than an anecdote, which is what decides whether it should
eventually carry a timeout. `step_deadline_exceeded_total` is the counter that
distinguishes an operation still working from one that stopped, which is the
distinction `status.message` cannot express.

### 10.3 `StorageClusterMetrics`, the reading served on demand

The gauges of §10.2 are about the operator: what it did to a cluster and how
long it took. How full the cluster is, is about the cluster, and it is served
as a resource rather than exported as a gauge.

**It is an aggregated API kind and not a status field**, for the reason
[`design-storagepool.md`](design-storagepool.md) §9.2 gives for the pool's:
occupancy moves with every write to every volume, and putting it in `status`
charges one etcd write and one wake-up of every watcher of the kind for a
number nothing reconciles toward. So it is computed from Prometheus when a
client asks and never persisted. `metrics.simplyblock.io/v1alpha2` already
serves the volume's, the device's, and the pool's, and this is the fourth.

**What it answers that the other three cannot is the whole-cluster question.** A
pool's reading is bounded by the capacity that pool was carved out with, and a
device's by one device; neither says whether the cluster underneath them is
about to run out, which is the number a capacity plan is made against. The
reading carries the cluster's erasure-coding scheme beside its total for the
same reason: a raw total means something different at `2x1` than at `4x2`, and
reading one without the other invites the wrong plan.

**The confinement is ordinary namespaced RBAC.** The object is named after the
`StorageCluster` it measures and lives in that object's namespace, so a backend
cluster with no object is not listed: it has no name in this API and no
namespace to be authorized against. The kind joins the three already aggregated
into the built-in `view` ClusterRole, which reaches whoever administers the
namespace the cluster's own resources are in rather than a tenant.

**A deployment with no reachable Prometheus serves no cluster readings at all**,
rather than readings of zero. Every field of this one is a measurement, unlike
a volume's, which keeps its provisioned size because that is known without
measuring.

The samples are `atlas-lib`'s `prometheus.ClusterCapacity`, which is the same
five gauges the other three families export under their own prefixes. It is the
one of the four that returns a single sample rather than a map, because the
cluster is the scope every one of those queries is already narrowed to.

---

## 11. Testing Strategy

Scenarios live in
[`tests/test-plan-storagecluster.md`](../../tests/test-plan-storagecluster.md) and
only there.

Unit tests with a fake client and a mock backend carry most of the weight, and
that is where the concurrency properties are provable: the creation lock's 409
path, the operation lock's acquire and release paths, and the idempotence of
`releaseClusterLock` are all pure control flow over a fake client.

The step machine moves risk rather than adding it. A transition table is data, so
every illegal transition is a cheap unit test. What a graph test does not reach is
the crash between a step's write and its side effect, which stays a crash-injection
scenario.

The risk that unit tests do not reach concentrates in two places. The first is
the write-ahead discipline, whose entire purpose is to survive a process dying
between a patch and an HTTP call, which needs the operator actually killed at
that point rather than a fake returning early. The second is the rolling restart
walk, which is long, per-node, and gated on peer health, so proving that it holds
on a degraded cluster and resumes when the cluster recovers needs a real cluster
with a node taken down.

---

## 12. Migration from the Registered API

Both kinds are registered and in use in a shape that predates the conventions this
design follows. This section is the whole of the delta, so that no other section
has to carry it.

| Registered                                                                          | This design                                                               | Cost                                                                                                                                                                                                                                                                                                                                                                      |
|-------------------------------------------------------------------------------------|---------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `spec.maxHugePagesSize`                                                             | `spec.minHugePagesSize` (§3.1)                                            | Spec rename. See the note below on how far it reaches                                                                                                                                                                                                                                                                                                                     |
| `spec.hashicorpVaultSettings.baseURL`                                               | `spec.kms.vault.baseURL` (§3.1)                                           | Spec regrouping, Kubernetes-side only                                                                                                                                                                                                                                                                                                                                     |
| Sizing read live by every node                                                      | `vcpuCount` and `minHugePagesSize` stamped onto a node at creation (§3.1) | Behavioral. An edit to either stops reaching existing nodes, which is what makes a rolling hardware upgrade expressible. `maxSubsystemCount` is unchanged: it stays the cluster's and every node's configuration is generated from it                                                                                                                                     |
| `StripeSpec`, `WarningThresholdSpec`, `CriticalThresholdSpec` Go field names        | `Stripe`, `WarningThreshold`, `CriticalThreshold` (Appendix A)            | Go only. The JSON tags already read `stripe`, `warningThreshold`, and `criticalThreshold`, so nothing changes on the wire                                                                                                                                                                                                                                                 |
| No `spec.storageNodes`                                                              | The workload group (Appendix A)                                           | Additive, and required by the `StorageNodeSet` retirement. `design-storagenode.md` §5 specifies it                                                                                                                                                                                                                                                                        |
| No device class anywhere                                                            | `spec.deviceClass`, defaulted to `NVMe` (§3.1)                            | Additive, and inert for every cluster that exists: `NVMe` is the only class the backend accepted before 26.4, so the default describes the registered fleet and the immutability rule starts holding from the first write                                                                                                                                                 |
| Six misnamed boolean toggles                                                        | `enableXyz` or `disableXyz` (`design-crd-model.md` §7.5)                  | Spec renames, owned by `design-crd-model.md` §9.6, and §3.1 for the two this kind names                                                                                                                                                                                                                                                                                   |
| `volumeMigrationSettings.dataRealignment.enabled`                                   | `spec.disableDataRealignment` (§3.1)                                      | Spec rename, a move up one level, and an inversion. The behavior is on by default, and the `disable` form is what keeps an unset field meaning that                                                                                                                                                                                                                       |
| `volumeAutoPlacement.enabled`                                                       | `spec.enableVolumeAutoPlacement` (§3.1)                                   | The same, and it is the choice `design-crd-model.md` §9.6 deferred to this kind                                                                                                                                                                                                                                                                                           |
| `volumeMigrationSettings.enabled`                                                   | Removed (§3.1)                                                            | Behavioral. Migration cannot be turned off, because a drain, a rebalance, and a device replacement are performed by moving volumes                                                                                                                                                                                                                                        |
| `spec.backup`, typed `BackupSpec`                                                   | The same field, typed `BackupStoreSpec` (Appendix A)                      | Type rename. `design-controlplane.md` declares a different `BackupSpec` in the same package, and two cannot coexist                                                                                                                                                                                                                                                       |
| `spec.backup.localEndpoint`                                                         | `endpoint`, plus `bucket` and `region` (Appendix A)                       | Field rename and two additions. The registered type had no bucket, so nothing in the store could be located                                                                                                                                                                                                                                                               |
| `spec.backup.withCompression`, `snapshotBackups`, `secondaryTarget`, `localTesting` | Removed (Appendix A)                                                      | Spec removals. The store is a location, and how a copy is taken is the control plane's: it keeps accepting these values, so what changes is that the operator stops sending them and the backend's defaults apply                                                                                                                                                         |
| `spec.backup` as a write target only                                                | Also the inventory backups are discovered from (§3.1)                     | Behavioral, and it is what retires backup import and export                                                                                                                                                                                                                                                                                                               |
| No `status.tasks`                                                                   | Present, capped at twenty (§3.4)                                          | Additive, and what the retired task mirror becomes                                                                                                                                                                                                                                                                                                                        |
| `status.phase` as an untyped creation marker                                        | `StorageClusterPhase`, a lifecycle phase (§4.2)                           | Status only. The optimistic-lock claim moves to the step transition                                                                                                                                                                                                                                                                                                       |
| `status.subPhase`, one value                                                        | `status.step`, the creation machine's snapshot (§4.2)                     | Status only. The old string reads into `step.state` with no deadline                                                                                                                                                                                                                                                                                                      |
| No `observedGeneration` on either kind                                              | Present on both                                                           | Additive                                                                                                                                                                                                                                                                                                                                                                  |
| No `shortName` on `StorageCluster`                                                  | `stc` (§3)                                                                | Additive. Not `sc`, which is `StorageClass`'s in core                                                                                                                                                                                                                                                                                                                     |
| `storage.simplyblock.io/cluster-finalizer`                                          | `storage.simplyblock.io/storagecluster-finalizer` (§4.5)                  | Key rename, and the one change here that wedges rather than degrades. It is the only finalizer of the seven that ships whose name is not its kind's, so it is worth correcting, but an operator that reads only the new key leaves every object created by an older one in `Terminating` forever. Both spellings are read for a release, and the old one is removed after |
| Four declared, unused `status` fields                                               | Removed (§3.3)                                                            | Status removal, cheap while the group is at `v1alpha1`                                                                                                                                                                                                                                                                                                                    |
| `spec.action` as a plain `string`                                                   | `StorageClusterOpsAction` (§5.1)                                          | Type only, the wire values change with the row below                                                                                                                                                                                                                                                                                                                      |
| Six lowercase, kebab-case action values                                             | PascalCase (§5.3)                                                         | Spec rename of every value. `design-crd-model.md` §9.7 owns the deprecation window                                                                                                                                                                                                                                                                                        |
| `action: node-rolling-restart`                                                      | `action: RollingRestart` (§5.3)                                           | Spec rename of an enum value                                                                                                                                                                                                                                                                                                                                              |
| `spec.nodeRollingRestart`                                                           | `spec.rollingRestart` (§5.3)                                              | Spec rename, with `NodeRollingRestartSpec` to `RollingRestartSpec`                                                                                                                                                                                                                                                                                                        |
| `status.nodeRollingRestartStatus`                                                   | `status.rollingRestart` (§7)                                              | Status rename. `nodes` and `nodeIndex` replace `pendingNodes` and `processedNodes`                                                                                                                                                                                                                                                                                        |
| `status.triggered`, `phaseTriggered`                                                | Removed (§6.2)                                                            | Status removal. The persisted position is the record                                                                                                                                                                                                                                                                                                                      |
| No step field, `Restart` and the walk improvising one                               | `status.step` on both (§5.3)                                              | The two improvised carriers, `status.message` and `nodePhase`, stop being control flow                                                                                                                                                                                                                                                                                    |
| No state machine behind any action                                                  | One declared graph per action (§5.3)                                      | The largest piece of work here. Every side effect moves into a step                                                                                                                                                                                                                                                                                                       |
| No `Aborted` phase                                                                  | Present (§5.2)                                                            | Additive                                                                                                                                                                                                                                                                                                                                                                  |
| No deadline on any step                                                             | `status.step.deadline` (§5.3)                                             | Additive, and what makes a stalled operation detectable                                                                                                                                                                                                                                                                                                                   |
| Polling every backend read                                                          | The control-plane streams (§4.4)                                          | Depends on `design-sse-push-notifications.md`, on the `sse` branch                                                                                                                                                                                                                                                                                                        |
| One success event per action, no others                                             | The reasons in §10.1                                                      | Additive, and five reasons replace five                                                                                                                                                                                                                                                                                                                                   |
| No metric on either kind                                                            | The nine metrics of §10.2                                                 | New infrastructure                                                                                                                                                                                                                                                                                                                                                        |

Every spec row is breaking, because a renamed spec field is silently ignored on an
object that still sets the old name. Every status row is not, because the operator
is the only writer.

**The `minHugePagesSize` rename does not reach as far as it looks.** The CRD field
is the operator's to rename behind a deprecation window, but the two names it feeds
are not: `hugepages_mem` belongs to the control-plane API, and
`MAX_HUGE_PAGES_SIZE` is the variable each storage node's configuration is read
with, so changing that one is a coordinated change with the node image. The rename
therefore lands with the field emitting `MAX_HUGE_PAGES_SIZE` unchanged, and the
mismatch becomes a documented boundary rather than a bug. Four call sites move with
the field: `controllers/cluster/storagecluster_controller.go`,
`controllers/node/pernodeconfig.go`, three unit tests, and
`helm-charts/.../operator_customresources.yaml`. The `kms` regrouping is
Kubernetes-side only for the same reason in reverse: the control plane keeps
`hashicorp_vault_settings.base_url` and the request builder maps to it from
wherever the field sits.

**The phase row is the one a reader should not skim.** The registered
`status.phase` is not a lifecycle report: it takes the value `"creation"` while a
creation is claimed and is empty at every other time, including on a fully running
cluster. Anyone who assumes it means what `phase` means on every other kind in the
group reads an empty string on a healthy cluster and concludes something is wrong.

The rows above are audited by
`.claude/skills/api-design/scripts/check-crds.py --kind StorageCluster` and
`--kind StorageClusterOps` where a checker covers them. The step machine, the
deadline, and the `Aborted` phase are conventions of
[`design-crd-model.md`](design-crd-model.md) §3.1 that no checker covers.

### 12.1 What the rework did not reach

**A cluster adopted by name has no credential, and the adoption holds rather
than finishing.** `ClusterDTO.secret` is write-only in the control plane's own
schema, so the cluster list carries none, and the two routes that read it — a
`POST` that lost its race and a name lookup — have nothing to write into the
per-cluster Secret or the CSI credentials entry. Persisting an empty one would
mark a cluster configured that the CSI driver cannot reach, so the step reports
instead, and the remedy is the upgrade Secret of §4.3. What would remove the
hold is a control-plane call that returns the secret for an existing cluster.

**Deleting a running operation removes its finalizer.** §8 gives the finalizer
one job, which is releasing the lock, and it does that on every path. What it
does not do is refuse the delete: a `kubectl delete` on an operation part-way
through a shutdown discards the record while the cluster is still moving, and
nothing afterward is driving it. `StorageBackupOps` refuses such a delete at
admission, and the same treatment here would need a validating webhook this
kind does not have and this document does not ask for. It is left as a
question rather than answered quietly: see §13, Q3.

Five things this document specifies are not in the shipped kinds, and each is
waiting on something outside it rather than on a decision.

**`spec.storageNodes` carries the workload settings the node kinds gave up.**
Its type is [`design-storagenode.md`](design-storagenode.md) Appendix C. The
fields in it, `enableKubeletConfiguration` among them, are per-DaemonSet rather
than per-node, because a DaemonSet is one object for every node it schedules, and
they landed here with the workload's move onto the cluster.

**All three `?watch=true` subscriptions of §9 are served by the control-plane
informer.** The storage-node stream was already there; the cluster stream and
the task stream arrive with this work, as `ClusterSubscription` and
`TaskSubscription` in `internal/cpinformer/subscriptions`.

**The cluster stream is the only subscription in the group with no scope.** The
control plane serves every cluster from one route, so one stream covers the
whole installation and serves every `StorageCluster` in every namespace. That
is what `cpinformer.Scope`'s own documentation already reserved the empty scope
for, and it is the reason no reconciler opens it: there is no object whose
arrival would. It is added once at startup. The task stream is scoped per
cluster and is opened and closed with the node stream, by the `StorageCluster`
reconciler, for the reason that one is: a task belongs to a cluster, and the
cluster is the only object that knows when one exists.

**Every read the two replace was asked once per pass.** A steady-state
reconcile read the cluster and its tasks; an operation read the cluster on
every pass of every step, so a shutdown that takes twenty minutes was eighty
reads of one object. Both controllers now read the caches, and both attach the
streams' trigger channels, so a cluster whose status moved is reconciled when
it moves rather than within the next interval.

**A cache is read only once its scope reports synced**, and the control plane
answers until then. An unsynced cache is empty, and empty is not the same
statement as an answer: read as one it would report a live cluster gone, a
shutdown complete, and — worst of the three — every `CancelTask` finished the
moment it was issued, because that action's completion condition is the task's
absence.

**What the streams did not change is any predicate.** A step completes on
current state rather than on an observed transition (§6.3), which reads the
same whichever way the state arrived, so each stream replaced one read function
and no step.

One thing the task stream settles rather than provides. The control plane's
`TaskDTO` carries no creation date and no progress figure, so a newest-first
window is not orderable and neither `progress` nor `createdAt` can be written.
`ClusterTask` therefore declares neither: a field declared and never written
reports a definite-looking nothing, which is what
[`design-crd-model.md`](design-crd-model.md) §7.9 rules out and what §3.3 removed
four registered fields for. §3.4 states what the window carries instead.

**`CancelTask` has nothing to call.** The v2 API lists tasks and reads one by
ID, and offers no cancel (§9). The action is served — it takes the lock, waits
for the task to leave the window, and treats a task already gone as success —
and its one call reports whatever the control plane answers, which today is a
refusal. `status.tasks` is filled from `GET /tasks/` on the steady-state pass,
so the ID the action names is addressable before the endpoint exists.

**`Expand` skips nothing.** Every other action's call is skipped when the
cluster is already where the call would put it, and an expansion has no such
state: a cluster is active before it and active after it, so the persisted step
is the only guard. That is §13, Q1 unanswered rather than a gap in the
implementation.

**Two fields of the shipped spec are not in Appendix A**, because they were
added after it was written: `enableChecksumValidation` and
`enableAtomic4kWrites`. Both describe on-disk layout — the control plane bakes
the checksum method into each device at creation and never re-applies it — so
both joined the immutable group of §3.2, and a CEL rule on the spec keeps the
second meaningless without the first.

---

## 13. Open Questions

**Q1: What `Expand` is, before what parameters it takes.** The action posts to
`/expand` with no body. The narrow question is whether expansion needs a target node
list or a capacity argument, and therefore whether `StorageClusterOpsSpec` needs a typed
`expand` block. It sits inside a wider one that has to be answered first: whether
expansion is an operation at all.

**The constraint any answer has to satisfy is batching.** Adding capacity is several
`StorageNode` objects created, each provisioning independently, and only then a cluster
that spreads itself over them. Somebody adding three nodes wants one expansion after the
third, not one after each: an expansion per node redistributes twice for nothing and
takes the cluster's lock three times. So whatever expansion is, it cannot be a
consequence the operator draws on its own from a node reaching `Ready`.

**That is an argument for an explicit operation, and the alternatives are worth stating
against it.** Expansion could be implicit, triggered when a node joins, which is the
reading batching rules out. It could be desired state, a node count on the cluster whose
increase the operator acts on, which reads well until the question is what a *decrease*
means and whether re-applying the same count expands again, since a one-shot
redistribution is not a thing a spec field describes. Or it could be what it is here:
a one-shot operation somebody issues once the nodes they wanted are all present, which
is the shape [`design-crd-model.md`](design-crd-model.md) §3 gives an `Ops` kind and the
reason this design has expansion as an action rather than a field.

**What is genuinely unresolved is the pairing with rebalancing.** An expansion that
spreads the cluster over new nodes and a rebalance that evens out what is already placed
are two operations somebody performs together, and nothing here says whether `Expand`
implies the second, takes a parameter asking for it, or leaves it to the auto-rebalancer
to notice. The last is what happens today by default, which means the answer is
currently "whenever the rebalancer next runs" rather than a decision this design made.

**Q3: Whether a running operation may be deleted.** The finalizer releases the
cluster's lock on every path, so a deleted operation never wedges its target.
What is unresolved is whether the delete should be refused at all while the
operation is mid-flight. A `Shutdown` at its `Awaiting` step has told the
control plane to shut the cluster down; deleting the record then leaves the
cluster moving with nothing tracking it, and the next operation to take the
lock inherits a cluster in a state its own first predicate did not expect.
[`design-storagebackup.md`](design-storagebackup.md) answers the same question
for its own `Ops` kind by refusing the delete at admission from the steps whose
work cannot be taken back, which is the shape available here too. Against it:
an operation that cannot be deleted is one an administrator cannot get rid of
when the control plane is wedged, and every step here already carries a
deadline that ends it. The choice is between the two, and it is a decision
about what an administrator is allowed to do rather than about mechanism.

**Q2: Whether this kind adopts the shared retention setting.** Nothing deletes a
terminal `StorageClusterOps`, so the audit record grows without bound.
[`design-persistentvolumeops.md`](design-persistentvolumeops.md) §11.2 specifies the
mechanism, which is `StorageCluster.spec.opsRetention`, a duration applied to terminal
objects only, and states it as one setting covering the operations of every kind. What is open is whether this kind
takes it, which is a decision about adding one field here and one predicate to this
controller rather than about designing anything.

**Q4: Whether adoption checks the other create-only settings as it checks flex
geometry.** Adoption refuses a cluster whose `flex_geometry` the spec does not
state (§4.3). The cluster record carries other settings fixed at create,
`enable_failure_domain`, `inline_checksum`, and `atomic_4k` among them, that
the object also holds immutable, and adoption compares none of them, so an
adopted object can misstate any of them with nothing able to correct it. Each is
the same refusal and the same event shape. What is open is which of them the
record reports reliably enough on an older control plane to be compared at all.

**Q5: Whether lvstores of different cluster sizes can replicate to each other.** A
flex cluster and a non-flex cluster with a 1+x or 2+x stripe pair lvstores whose
cluster sizes differ. Replication and cross-cluster migration both pair lvstores
across clusters, and neither has been verified against that pairing, which
sbcli#1708 records as unchecked. Until that is verified, two clusters that are
to replicate to each other are created with the same `flexGeometry`. Whether the
operator should refuse a replication or migration target whose setting differs
depends on the backend's answer. A stretched cluster is not affected, because its
two sites are one backend cluster with one setting.

---

## Appendix A: `storagecluster_types.go`

The type as it is to be written. Everything the sections above show in Go is an
excerpt of this appendix, quoted where an argument turns on one field, and this
is the only place any type appears whole. The doc comments here are the ones the
shipped file carries, so the reasoning that belongs to the design stays in the
body and does not become a comment nobody can act on.

`.claude/skills/api-design/scripts/check-crds.py --design` audits this appendix
against the same conventions it audits the shipped types against.

```go
// StorageClusterPhase is where the operator has got to with this cluster. The
// first two values are the operator's own creation path; the rest are its reading
// of the lifecycle status.status carries in the control plane's own spelling.
// +kubebuilder:validation:Enum=Pending;Creating;Provisioning;Activating;Online;Shrinking;Rebalancing;Degraded;Unavailable;Suspended
type StorageClusterPhase string

const (
	// Pending: the object exists and nothing has been claimed for it yet.
	StorageClusterPhasePending StorageClusterPhase = "Pending"

	// Creating: the creation machine of §4.2 is running.
	StorageClusterPhaseCreating StorageClusterPhase = "Creating"

	// Provisioning: the cluster exists in the control plane and is being built
	// up, either by its first nodes joining or by an expansion adding more. It
	// is not serving and there is nothing wrong with it, which is the
	// distinction Unavailable cannot carry.
	StorageClusterPhaseProvisioning StorageClusterPhase = "Provisioning"

	// Activating: the control plane is activating the cluster. It is a phase of
	// its own rather than part of Provisioning because it is not only the last
	// step of a deployment: an expansion ends in one, and so does recovering
	// from a suspension, long after anything was being built.
	StorageClusterPhaseActivating StorageClusterPhase = "Activating"

	// Online: the control plane reports the cluster active and serving.
	StorageClusterPhaseOnline StorageClusterPhase = "Online"

	// Shrinking: serving, and removing at least one of its nodes. It replaces
	// Rebalancing, Online, and Degraded while a removal runs, and no phase that
	// is not serving.
	StorageClusterPhaseShrinking StorageClusterPhase = "Shrinking"

	// Rebalancing: serving, and moving data between its nodes or devices. It
	// replaces Online and Degraded while a rebalance runs, and no phase that
	// is not serving.
	StorageClusterPhaseRebalancing StorageClusterPhase = "Rebalancing"

	// Degraded: serving, with less than the redundancy it was built for.
	StorageClusterPhaseDegraded StorageClusterPhase = "Degraded"

	// Unavailable: not serving, and not because anybody asked.
	StorageClusterPhaseUnavailable StorageClusterPhase = "Unavailable"

	// Suspended: shut down deliberately, which is where Shutdown leaves it (§6.3).
	StorageClusterPhaseSuspended StorageClusterPhase = "Suspended"
)

// StorageClusterStep is one step of the creation path. There is one graph rather
// than a MultiConfig, because an entity has no spec.action to key one on.
// +kubebuilder:validation:Enum=Claiming;CheckingControlPlane;ResolvingConfig;Creating;Adopting;Persisting
type StorageClusterStep string

const (
	StorageClusterStepClaiming             StorageClusterStep = "Claiming"
	StorageClusterStepCheckingControlPlane StorageClusterStep = "CheckingControlPlane"
	StorageClusterStepResolvingConfig      StorageClusterStep = "ResolvingConfig"
	StorageClusterStepCreating             StorageClusterStep = "Creating"
	StorageClusterStepAdopting             StorageClusterStep = "Adopting"
	StorageClusterStepPersisting           StorageClusterStep = "Persisting"
)


// StripeSpec is the erasure-coding layout: how many data chunks a stripe carries
// and how many parity chunks protect them.
type StripeSpec struct {
	// DataChunks is the number of data chunks per stripe (ndcs).
	// +kubebuilder:validation:Minimum=1
	// +optional
	DataChunks *int32 `json:"dataChunks,omitempty"`

	// ParityChunks is the number of parity chunks per stripe (npcs), and
	// therefore how many chunk losses a stripe survives.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ParityChunks *int32 `json:"parityChunks,omitempty"`
}

// CapacityThresholdSpec is one capacity alarm level, as an absolute figure for
// used capacity and one for provisioned capacity.
type CapacityThresholdSpec struct {
	// Capacity is the used-capacity threshold.
	// +optional
	Capacity *int64 `json:"capacity,omitempty"`

	// ProvisionedCapacity is the provisioned-capacity threshold.
	// +optional
	ProvisionedCapacity *int64 `json:"provisionedCapacity,omitempty"`
}

// VaultKMS configures the HashiCorp Vault key store.
type VaultKMS struct {
	// BaseURL is the Vault endpoint, for example https://vault.example.com:8200.
	// Rejected unless it resolves to an external address.
	// +kubebuilder:validation:Pattern=`^https?://[a-zA-Z0-9.-]+(:[0-9]{1,5})?(/.*)?$`
	// +kubebuilder:validation:Required
	BaseURL string `json:"baseURL"`
}

// KMSSpec selects where the cluster stores volume encryption keys. It is a block
// with one member per provider so that the providers are siblings, which is what
// makes choosing between them expressible.
type KMSSpec struct {
	// Vault stores keys in HashiCorp Vault.
	// +optional
	Vault *VaultKMS `json:"vault,omitempty"`
}

// BackupStoreSpec is the S3 location a cluster's backups live in, and the
// credentials to reach it. It is a location and nothing else: how backups are taken
// and what they contain are the control plane's, and this block only says where they
// go. It is both the target copies are written to and the inventory the operator
// walks to produce StorageBackup objects (design-storagebackup.md §5.1), because
// those are the same bucket.
//
// A cluster can be created without a store and given one later, which is the
// unset-to-set transition this block allows. It cannot be cleared once set
// (CEL), and a content change once the control plane has accepted it is
// refused by the StorageCluster validating webhook, which asks the control
// plane whether this cluster already has one -- not by a CEL rule, since that
// fact lives outside this object and CEL cannot reach it. See §3.1's
// spec.backup paragraphs.
type BackupStoreSpec struct {
	// Endpoint is the S3 endpoint, for example https://s3.example.com.
	// +kubebuilder:validation:Pattern=`^https?://[a-zA-Z0-9.-]+(:[0-9]{1,5})?(/.*)?$`
	// +kubebuilder:validation:Required
	Endpoint string `json:"endpoint"`

	// Bucket is the bucket backups are written to and read from.
	// +kubebuilder:validation:Required
	Bucket string `json:"bucket"`

	// Region is the bucket's region, for endpoints that do not imply one.
	// +optional
	Region string `json:"region,omitempty"`

	// CredentialsSecretRef names the Secret holding the access key and the secret
	// key. It is a reference rather than the values, because a spec is readable by
	// anybody who can read the object.
	// +kubebuilder:validation:Required
	CredentialsSecretRef corev1.LocalObjectReference `json:"credentialsSecretRef"`
}

// StorageClusterDeviceClass is the class of backend storage a cluster is built
// out of. The values are the two classes simplyblock accepts, spelled as the
// standards that name them are, which is the exception design-crd-model.md §7.8
// carries for a word this group did not invent.
// +kubebuilder:validation:Enum=NVMe;LogicalBlock
type StorageClusterDeviceClass string

const (
	// StorageClusterDeviceClassNVMe is a cluster whose nodes hand over NVMe
	// devices, named by PCI address.
	StorageClusterDeviceClassNVMe StorageClusterDeviceClass = "NVMe"
	// StorageClusterDeviceClassLogicalBlock is a cluster whose nodes hand over
	// logical block devices, named by path. The backend accepts them from 26.4.
	StorageClusterDeviceClassLogicalBlock StorageClusterDeviceClass = "LogicalBlock"
)

// StorageClusterSpec is the desired state of one simplyblock backend cluster.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.kms) || self.kms == oldSelf.kms",message="kms is immutable once set"
type StorageClusterSpec struct {
	// MaxSubsystemCount is the maximum number of NVMe-oF subsystems per storage
	// node. It is the cluster's and no node carries a copy: every node's
	// configuration is generated from this field, so changing it reaches the
	// nodes that already exist as each of them next restarts.
	// Required: it sizes huge pages, and a node that receives no value fails
	// config generation outright rather than falling back to a default.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=75
	MaxSubsystemCount *int32 `json:"maxSubsystemCount"`

	// VCPUCount is the number of vCPUs allocated to SPDK on each worker, divided
	// across its sockets and then between the storage nodes on each socket, as
	// an explicit core count rather than a percentage. Unlike MaxSubsystemCount
	// it is stamped onto a node at creation, into StorageNode.spec.config.sizing,
	// because it describes the host that node runs on. Required: the core layout
	// it produces must match across the cluster in steady state, so it is stated
	// rather than left to a per-node heuristic.
	//
	// The floor is 4 rather than a hardware limit: a node must carry one core
	// beyond this budget for the system, and the control plane's core layout
	// assigns no NVMe-oF poller core at all for a 2-vCPU budget.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=4
	VCPUCount *int32 `json:"vcpuCount"`

	// MinHugePagesSize is the smallest huge-page allocation each storage node
	// makes, as a size string ("100G", "1T"; a bare number is gigabytes). It is a
	// floor and not a limit: the effective allocation is the larger of this value
	// and the minimum the node's device and subsystem count requires. Omitted,
	// the computed minimum is used.
	// +optional
	MinHugePagesSize string `json:"minHugePagesSize,omitempty"`

	// Stripe is the erasure-coding layout every volume in the cluster is written
	// with. It describes on-disk layout, so it cannot change under a live
	// cluster.
	// +optional
	// +k8s:immutable
	Stripe *StripeSpec `json:"stripe,omitempty"`

	// RaidDevices declares that every data device of the cluster is protected
	// below simplyblock (a hardware RAID LUN, or an md or dm RAID array), so a
	// disk failure never costs a stripe a chunk. The cluster then needs
	// dataChunks+parityChunks data devices rather than dataChunks+2*parityChunks.
	// Sent to the control plane as raid_devices at creation; immutable.
	// +kubebuilder:default=false
	// +optional
	// +k8s:immutable
	RaidDevices *bool `json:"raidDevices,omitempty"`

	// FabricType is the storage fabric the cluster serves volumes over. It
	// describes on-wire layout, so it cannot change under a live cluster.
	// +optional
	// +k8s:immutable
	FabricType string `json:"fabricType,omitempty"`

	// ClientDataIfname is the network interface clients reach the data plane on.
	// It is mutable: the control plane reads it on every connect rather than once
	// at cluster-add, so an edit moves the next attach onto the named interface.
	// +optional
	ClientDataIfname string `json:"clientDataIfname,omitempty"`

	// NvmfBasePort is the base of the NVMe-oF port range every node binds.
	//
	// The default is the control plane's own, which is what it applies to a
	// cluster that sends none, so the field states the number the cluster
	// actually runs with rather than leaving a reader to know the backend.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=4420
	// +optional
	// +k8s:immutable
	NvmfBasePort *int32 `json:"nvmfBasePort,omitempty"`

	// RpcBasePort is the base of the RPC port range every node binds. Its
	// default is the control plane's, as NvmfBasePort's is.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	// +k8s:immutable
	RpcBasePort *int32 `json:"rpcBasePort,omitempty"`

	// SnodeApiPort is the port each node's storage-node API listens on. Its
	// default is the control plane's, as NvmfBasePort's is.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=50001
	// +optional
	// +k8s:immutable
	SnodeApiPort *int32 `json:"snodeApiPort,omitempty"`

	// EnableFailureDomains opts the cluster into failure-domain mode, where every
	// node must label the fault group it belongs to so the control plane can
	// spread erasure-coding chunks across independent ones.
	// +optional
	// +k8s:immutable
	EnableFailureDomains *bool `json:"enableFailureDomains,omitempty"`

	// EnableNodeAffinity has the data plane serve an erasure-coded volume's I/O
	// from the local node's own devices where it can, before crossing the
	// network.
	//
	// It is not Kubernetes affinity, and the name is the one place this API
	// invites that reading: nothing about it schedules a pod, labels a worker,
	// or places a volume's primary node. The control plane carries it into the
	// cluster map it pushes to each node, where it sets the local node's index,
	// and what changes is which copy of a chunk is read.
	// design-primary-node-placement.md §"EnableNodeAffinity is unrelated to
	// Tier 1" is the longer account, and the co-location of a workload with its
	// primary node is the separate mechanism described there.
	// +optional
	// +k8s:immutable
	EnableNodeAffinity *bool `json:"enableNodeAffinity,omitempty"`

	// FlexGeometry gives every lvstore of the cluster an 8 MiB cluster size,
	// whatever the erasure-coding scheme of its volumes. Off (the default), the
	// lvstore cluster is one 2 MiB page per data chunk of stripe: 2 MiB for 1+x,
	// 4 MiB for 2+x, 8 MiB for 4+x. Either way the raid0 strip under an lvstore
	// is its cluster size. The backend accepts it at cluster-create only, so a
	// cluster created without it cannot be converted.
	// +kubebuilder:default=false
	// +optional
	// +k8s:immutable
	FlexGeometry *bool `json:"flexGeometry,omitempty"`

	// DeviceClass is the class of backend storage every node in this cluster
	// hands over: NVMe devices named by PCI address, or logical block devices
	// named by path. A cluster is built out of one of them, because an
	// erasure-coding stripe placed across both is written and rebuilt at the
	// slower class's rate. It describes on-disk layout, so it cannot change under
	// a live cluster, and it defaults to NVMe because that is the only class the
	// backend accepted before 26.4.
	// +kubebuilder:validation:Enum=NVMe;LogicalBlock
	// +kubebuilder:default=NVMe
	// +k8s:immutable
	DeviceClass StorageClusterDeviceClass `json:"deviceClass,omitempty"`

	// KMS selects where the cluster stores volume encryption keys. Switching
	// providers on a live cluster is at least as unsupportable as changing one
	// provider's endpoint, which is why the whole block is immutable rather than
	// its members.
	// +optional
	KMS *KMSSpec `json:"kms,omitempty"`

	// WarningThreshold is the capacity level at which the cluster warns.
	// +optional
	WarningThreshold *CapacityThresholdSpec `json:"warningThreshold,omitempty"`

	// CriticalThreshold is the capacity level at which the cluster alarms.
	// +optional
	CriticalThreshold *CapacityThresholdSpec `json:"criticalThreshold,omitempty"`

	// MaxConcurrentWorkerRestarts caps how many Kubernetes workers may be in
	// maintenance at once, counted in workers on every cluster. It is applied
	// on top of what the storage can afford, status.maxFaultTolerance, and
	// cannot widen it. A cluster that states none has none.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxConcurrentWorkerRestarts *int32 `json:"maxConcurrentWorkerRestarts,omitempty"`

	// Backup is the S3 location this cluster's backups live in, and it is both the
	// target copies are written to and the inventory the operator walks to produce
	// StorageBackup objects (design-storagebackup.md §5.1). Settable once, from
	// none; the type above says what happens after.
	// +optional
	Backup *BackupStoreSpec `json:"backup,omitempty"`

	// StorageNodes is the Kubernetes workload every storage node in this cluster
	// runs as, and the objects the cluster owns to run it.
	// +optional
	StorageNodes *StorageNodesSpec `json:"storageNodes,omitempty"`

	// DisableDataRealignment turns off the post-migration data realignment, which
	// runs by default. It is spelled as a disable because the behavior it governs
	// is on: realignment restores the fault-tolerance and node-affinity guarantees
	// every volume move invalidates, so a cluster that says nothing gets them back
	// rather than silently accumulating unaligned structures.
	//
	// It is a field of the spec rather than of the block it governs, because
	// volumeMigrationSettings.dataRealignment.disableDataRealignment says the same
	// word twice (§3.1). There is no DisableVolumeMigration beside it: migration
	// cannot be turned off, since a drain, a rebalance, and a device replacement
	// are all performed by moving volumes.
	// +optional
	DisableDataRealignment *bool `json:"disableDataRealignment,omitempty"`

	// EnableVolumeAutoPlacement turns on automatic, latency-driven rebalancing.
	// +optional
	EnableVolumeAutoPlacement *bool `json:"enableVolumeAutoPlacement,omitempty"`

	// VolumeMigrationSettings controls how volume migration and the
	// post-migration realignment behave, not whether they happen. It is separate
	// from volumeAutoPlacement because realignment applies to every volume move,
	// whatever asked for it.
	// +optional
	VolumeMigrationSettings *VolumeMigrationSettings `json:"volumeMigrationSettings,omitempty"`

	// VolumeAutoPlacement configures automatic, latency-driven rebalancing.
	// +optional
	VolumeAutoPlacement *VolumeAutoPlacementSettings `json:"volumeAutoPlacement,omitempty"`
}

// ClusterTask is one asynchronous job the control plane is running, as of the last
// stream frame. It is a window rather than a record: a task that reaches a terminal
// outcome leaves status.tasks, and what remains of it is an event (§3.4).
type ClusterTask struct {
	// ID is the control plane's identifier, and it is how a CancelTask operation
	// names the task (§6.3). A position in the list is not an identity, because
	// the next frame may order it differently.
	// +kubebuilder:validation:Required
	ID string `json:"id"`

	// Type is what kind of job it is, in the control plane's own spelling for the
	// reason design-crd-model.md §7.8 gives: the value is the backend's rather
	// than this group's.
	// +optional
	Type string `json:"type,omitempty"`

	// Status is the control plane's own status string, and it is why this entry
	// carries no phase: the operator adds nothing to what the backend reports.
	// +optional
	Status string `json:"status,omitempty"`

	// Retry is how many times the control plane has restarted this task, and
	// it is the one number that separates a task that is slow from one that is
	// failing.
	//
	// It stands where a progress figure and a creation date were specified.
	// The control plane's TaskDTO carries neither, so neither could ever be
	// written, and a field declared and never written is what §7.9 of
	// design-crd-model.md rules out (§12.1).
	// +kubebuilder:validation:Minimum=0
	// +optional
	Retry int32 `json:"retry,omitempty"`
}

// FailureDomainIndex is one failure-domain label and the control plane's index
// for it.
type FailureDomainIndex struct {
	// Name is the failure-domain label, as StorageNode.spec.config.failureDomain
	// spells it ("rack-b").
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Index is the integer sent to the control plane for every node in the
	// domain.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Required
	Index int32 `json:"index"`
}

// StorageClusterStatus is the observed state of one backend cluster.
type StorageClusterStatus struct {
	// Phase is the operator's own view of this cluster, and the field its
	// creation path branches on.
	// +optional
	Phase StorageClusterPhase `json:"phase,omitempty"`

	// Step is the position of the creation machine, as the shared
	// statemachine.KubeSnapshot (design-crd-model.md §3.1). The rule is what an
	// Enum marker would do if a marker could reach a field of a shared type.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['Claiming','CheckingControlPlane','ResolvingConfig','Creating','Adopting','Persisting']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// UUID is the backend cluster UUID. Empty means the cluster has not been
	// created or adopted, and non-empty means steady state.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// ClusterName is the resolved backend name.
	// +optional
	ClusterName string `json:"clusterName,omitempty"`

	// NQN is the cluster subsystem qualified name.
	// +optional
	NQN string `json:"nqn,omitempty"`

	// ErasureCodingScheme is the active layout, rendered as "<ndcs>x<npcs>".
	// +optional
	ErasureCodingScheme string `json:"erasureCodingScheme,omitempty"`

	// Status is the lifecycle the control plane reports, and its values are the
	// control plane's, which is why they are neither PascalCase nor constrained
	// by an Enum here.
	// +optional
	Status string `json:"status,omitempty"`

	// Configured records that initial setup completed.
	// +optional
	Configured bool `json:"configured,omitempty"`

	// Rebalancing is the control plane's report that a rebalance is in progress,
	// which is one of the two conditions that hold a node operation.
	// +optional
	Rebalancing *bool `json:"rebalancing,omitempty"`

	// MaxFaultTolerance is how many nodes may be simultaneously offline without
	// violating redundancy, as the control plane reports it.
	// +optional
	MaxFaultTolerance *int32 `json:"maxFaultTolerance,omitempty"`

	// MaxConcurrentWorkerRestarts is the worker cap in force: the one
	// spec.maxConcurrentWorkerRestarts states, and absent when it states none.
	// +optional
	MaxConcurrentWorkerRestarts *int32 `json:"maxConcurrentWorkerRestarts,omitempty"`

	// VolumeMoveGeneration is incremented by every migration reaching Completed
	// and by nothing else, so it only grows.
	// +optional
	VolumeMoveGeneration *int64 `json:"volumeMoveGeneration,omitempty"`

	// RealignedGeneration is the generation the last successfully requested
	// realignment covers. A realignment is outstanding while volumeMoveGeneration
	// exceeds it. The value recorded is the one read before the request was sent,
	// which is what that realignment can actually account for.
	// +optional
	RealignedGeneration *int64 `json:"realignedGeneration,omitempty"`

	// LastDataRealignmentAt is when a realignment was last requested, and it is
	// what the configured interval spaces requests against.
	// +optional
	LastDataRealignmentAt *metav1.Time `json:"lastDataRealignmentAt,omitempty"`

	// Tasks are the control plane's running and pending jobs, capped at twenty
	// and in the order the control plane reports them (§3.4). Completed and
	// canceled tasks are not here: they leave the list and become events, so
	// the length tracks concurrency rather than history.
	// +kubebuilder:validation:MaxItems=20
	// +optional
	Tasks []ClusterTask `json:"tasks,omitempty"`

	// ProvisioningSlots are the workers whose node add is outstanding. The list
	// is the metadata of the Provisioning phase, and it is also the mutex that
	// caps concurrent adds at spec.storageNodes.nodeProvisioningBudget: taking a
	// slot is an optimistic-locked patch of this one field, so exactly one node
	// wins a given resourceVersion (design-storagenode.md §4.2).
	// +kubebuilder:validation:MaxItems=64
	// +optional
	ProvisioningSlots []ProvisioningSlot `json:"provisioningSlots,omitempty"`

	// FailureDomains maps each failure-domain label the cluster's nodes declare
	// to the integer the control plane identifies that domain by (§3.3).
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=256
	// +optional
	FailureDomains []FailureDomainIndex `json:"failureDomains,omitempty"`

	// ActiveOpsRef names the StorageClusterOps currently allowed to operate on
	// this cluster. Empty when none is running.
	// +optional
	ActiveOpsRef string `json:"activeOpsRef,omitempty"`

	// RebalancingMetrics is written by the auto-rebalancer each evaluation cycle.
	// +optional
	RebalancingMetrics *RebalancingMetrics `json:"rebalancingMetrics,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the cluster moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=stc
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=".status.status"
// +kubebuilder:printcolumn:name="EC",type=string,JSONPath=".status.erasureCodingScheme"
// +kubebuilder:printcolumn:name="FTT",type=integer,JSONPath=".status.maxFaultTolerance",priority=1
// +kubebuilder:printcolumn:name="UUID",type=string,JSONPath=".status.uuid"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// StorageCluster is one simplyblock backend cluster. It owns the storage nodes
// beneath it, the pools carved out of it, and the Kubernetes workload its nodes
// run as.
type StorageCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageClusterSpec   `json:"spec,omitempty"`
	Status StorageClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// StorageClusterList contains a list of StorageCluster.
type StorageClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageCluster `json:"items"`
}
```

Three types the spec references are declared where the design that owns them
specifies them, and are not restated here. `VolumeMigrationSettings`,
`VolumeAutoPlacementSettings`,
and `RebalancingMetrics` belong to
[`design-auto-rebalancing.md`](../design-auto-rebalancing.md). The three bare `enabled`
fields those types carry today do not survive: two become the spec fields above and the
third is removed (§3.1).
`StorageNodesSpec` belongs to
[`design-storagenode.md`](design-storagenode.md), Appendix C.

---

## Appendix B: `storageclusterops_types.go`

```go
// StorageClusterOpsAction is the operation a StorageClusterOps performs. Values
// are PascalCase, which is the casing every enum this API group defines carries
// (design-crd-model.md §7.8).
// +kubebuilder:validation:Enum=Activate;Expand;Shutdown;Start;Restart;RollingRestart;CancelTask
type StorageClusterOpsAction string

const (
	StorageClusterOpsActionActivate       StorageClusterOpsAction = "Activate"
	StorageClusterOpsActionExpand         StorageClusterOpsAction = "Expand"
	StorageClusterOpsActionShutdown       StorageClusterOpsAction = "Shutdown"
	StorageClusterOpsActionStart          StorageClusterOpsAction = "Start"
	StorageClusterOpsActionRestart        StorageClusterOpsAction = "Restart"
	StorageClusterOpsActionRollingRestart StorageClusterOpsAction = "RollingRestart"

	// CancelTask is the one action whose target is inside the cluster: it names a
	// task of status.tasks by its control-plane ID (§6.3).
	StorageClusterOpsActionCancelTask StorageClusterOpsAction = "CancelTask"
)

// StorageClusterOpsPhase is the operation's own progress. Aborted is terminal
// and distinct from Failed, because a canceled operation did not go wrong.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed;Aborted
type StorageClusterOpsPhase string

const (
	StorageClusterOpsPhasePending   StorageClusterOpsPhase = "Pending"
	StorageClusterOpsPhaseRunning   StorageClusterOpsPhase = "Running"
	StorageClusterOpsPhaseSucceeded StorageClusterOpsPhase = "Succeeded"
	StorageClusterOpsPhaseFailed    StorageClusterOpsPhase = "Failed"
	StorageClusterOpsPhaseAborted   StorageClusterOpsPhase = "Aborted"
)

// StorageClusterOpsStep is one step of a running cluster operation. The enum is
// the union of every action's steps; which steps belong to which action is
// declared by the graph rather than by this type.
// +kubebuilder:validation:Enum=Requesting;Awaiting;ShuttingDown;Starting;CheckingPeers;ShuttingDownNode;RefreshingPod;AwaitingPod;RestartingNode;Rebalancing
type StorageClusterOpsStep string

const (
	// Activate, Expand, Shutdown, and Start.
	StorageClusterOpsStepRequesting StorageClusterOpsStep = "Requesting"
	StorageClusterOpsStepAwaiting   StorageClusterOpsStep = "Awaiting"

	// Restart.
	StorageClusterOpsStepShuttingDown StorageClusterOpsStep = "ShuttingDown"
	StorageClusterOpsStepStarting     StorageClusterOpsStep = "Starting"

	// RollingRestart, one machine lifetime per node.
	StorageClusterOpsStepCheckingPeers    StorageClusterOpsStep = "CheckingPeers"
	StorageClusterOpsStepShuttingDownNode StorageClusterOpsStep = "ShuttingDownNode"
	StorageClusterOpsStepRefreshingPod    StorageClusterOpsStep = "RefreshingPod"
	StorageClusterOpsStepAwaitingPod      StorageClusterOpsStep = "AwaitingPod"
	StorageClusterOpsStepRestartingNode   StorageClusterOpsStep = "RestartingNode"
	StorageClusterOpsStepRebalancing      StorageClusterOpsStep = "Rebalancing"
)


// RollingRestartSpec parameterizes the RollingRestart action.
type RollingRestartSpec struct {
	// RefreshSNodeAPI restarts each node's storage-node DaemonSet pod between its
	// shutdown and its restart, so the latest image is running when the node
	// returns.
	// +optional
	RefreshSNodeAPI bool `json:"refreshSNodeAPI,omitempty"`
}

// CancelTaskSpec parameterizes the CancelTask action.
type CancelTaskSpec struct {
	// TaskID names the entry of StorageCluster.status.tasks to cancel, by the
	// control plane's identifier for it rather than by its position in the list
	// (§3.4).
	// +kubebuilder:validation:Required
	// +k8s:immutable
	TaskID string `json:"taskID"`
}

// StorageClusterOpsSpec is one operation to perform against one StorageCluster.
type StorageClusterOpsSpec struct {
	// ClusterRef names the StorageCluster this operation acts on. The operation
	// never owns its target, because deleting the record of an operation must not
	// delete the cluster it operated on.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	ClusterRef string `json:"clusterRef"`

	// Action is the operation to perform.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	Action StorageClusterOpsAction `json:"action"`

	// Abort asks a running operation to stop at its next step and unwind.
	// Whether an abort is expressible from the current step is declared by that
	// action's graph rather than checked here.
	// +optional
	Abort bool `json:"abort,omitempty"`

	// CancelTask parameterizes action CancelTask and is ignored by the others.
	// +optional
	CancelTask *CancelTaskSpec `json:"cancelTask,omitempty"`

	// RollingRestart parameterizes action RollingRestart and is ignored by the
	// others.
	// +optional
	RollingRestart *RollingRestartSpec `json:"rollingRestart,omitempty"`
}

// RollingRestartStatus is the walk's position over the cluster's nodes. Where
// the machine has got to within the node currently being restarted is
// status.step.
type RollingRestartStatus struct {
	// Nodes is the ordered list of storage node UUIDs this action covers, written
	// once when the walk starts and not modified afterward, so a node added
	// mid-walk is not restarted and one removed mid-walk is skipped.
	// +optional
	Nodes []string `json:"nodes,omitempty"`

	// NodeIndex is the position in Nodes of the node being restarted. Advancing
	// the walk increments it, and the walk is complete when it reaches
	// len(Nodes).
	//
	// No omitempty: zero is a valid index, and a field that disappears at zero
	// makes "the first node" and "unset" the same wire value.
	// +kubebuilder:validation:Minimum=0
	NodeIndex int32 `json:"nodeIndex"`

	// Skipped are the nodes of Nodes the walk passed over without restarting
	// them, in walk order: a node the control plane stopped listing, or one
	// whose removal started after the walk was planned. A node leaving the
	// cluster belongs to its removal, and the walk sends it nothing.
	// +optional
	Skipped []string `json:"skipped,omitempty"`
}

// StorageClusterOpsStatus is the observed state of one cluster operation.
type StorageClusterOpsStatus struct {
	// Phase is the operation's own progress.
	// +optional
	Phase StorageClusterOpsPhase `json:"phase,omitempty"`

	// Step is the position of the running action's state machine, as the shared
	// statemachine.KubeSnapshot (design-crd-model.md §3.1). The rule is what an
	// Enum marker would do if a marker could reach a field of a shared type.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['Requesting','Awaiting','ShuttingDown','Starting','CheckingPeers','ShuttingDownNode','RefreshingPod','AwaitingPod','RestartingNode','Rebalancing']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the operation moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// RollingRestart is the walk's position, set only for action RollingRestart.
	// +optional
	RollingRestart *RollingRestartStatus `json:"rollingRestart,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// StartedAt is when the operation acquired its target's lock.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt is when it reached a terminal phase.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=scops
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=".spec.clusterRef"
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=".spec.action"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// StorageClusterOps is a single operation performed against one StorageCluster.
// It runs to a terminal phase and stays afterward as the audit record of what
// was done, to which cluster, with which parameters, and how it ended.
type StorageClusterOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageClusterOpsSpec   `json:"spec,omitempty"`
	Status StorageClusterOpsStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// StorageClusterOpsList contains a list of StorageClusterOps.
type StorageClusterOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageClusterOps `json:"items"`
}
```
