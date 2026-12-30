<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Design Document: The Deployment Config and the Operator's Own Operations

**Status:** Implemented, with the exceptions §12 records  
**Author:** Christoph Engelbert (noctarius)  
**Date:** 2026-08-29 (last updated 2026-10-24)  
**Target Release:** simplyblock 26.4  
**Test Plan:** [`tests/test-plan-clusterdeploymentconfig.md`](../../tests/test-plan-clusterdeploymentconfig.md)  
**Example:** [`assets/example-cluster-config.yaml`](assets/example-cluster-config.yaml)  
**Example:** [`assets/operator-ops-discover.yaml`](assets/operator-ops-discover.yaml)  
**Diagram:** [`assets/deployment-discovery.jpg`](assets/deployment-discovery.jpg)

Both kinds are new. Nothing in this document exists, which makes §11 a list of
what it replaces rather than a migration. 26.4 is the release the CRD redesign
ships in, so it is the first release in which any of this is true, including the
backend's acceptance of logical block devices as backend storage (§8.1).

---

## Table of Contents

1. [Background](#1-background)
2. [Goals and Non-Goals](#2-goals-and-non-goals)
3. [ClusterDeploymentConfig: API](#3-clusterdeploymentconfig-api)
4. [ClusterDeploymentConfig: Controller](#4-clusterdeploymentconfig-controller)
5. [Approval Is a Field, and a Webhook Enforces It](#5-approval-is-a-field-and-a-webhook-enforces-it)
6. [Expansion Is Create-Only](#6-expansion-is-create-only)
7. [OperatorOps](#7-operatorops)
8. [Discovery](#8-discovery)
9. [Observability](#9-observability)
10. [Testing Strategy](#10-testing-strategy)
11. [What This Replaces](#11-what-this-replaces)
12. [Open Questions](#12-open-questions)

Appendices:

- [Appendix A: `clusterdeploymentconfig_types.go`](#appendix-a-clusterdeploymentconfig_typesgo)
- [Appendix B: `operatorops_types.go`](#appendix-b-operatorops_typesgo)

---

## Overview

`ClusterDeploymentConfig` is a whole simplyblock deployment written down as one
reviewable document: the environment it targets, the cluster to create, and the
node sets with their workers, interfaces, and devices. An administrator reviews
it, approves it, and the operator expands it into a `StorageCluster` and its
`StorageNode` objects.

`OperatorOps` is the operator's own operations kind. It has no target reference
because its target is the operator process
([`design-crd-model.md`](design-crd-model.md) §3), and it carries the discovery
run that produces a deployment config in the first place.

**The document is ephemeral, and that is its defining property.** Everything the
expansion produces is self-describing, so the config can be edited or deleted the
moment it has been expanded ([`design-crd-model.md`](design-crd-model.md) §6,
[`design-storagenode.md`](design-storagenode.md) §3.1). It is a deployment
instruction, not a source of truth, and the difference is what makes it safe to
throw away.

---

## 1. Background

There are two ways a simplyblock deployment comes into existence today, and
neither of them is reviewable.

**A fresh deployment is a set of hand-written custom resources.** The chart
renders no storage topology. It installs the operator, its CRDs, its RBAC, and the
CSI driver, and where it is asked to, the control plane. Beside them it ships
`operator_customresources.yaml`, a commented sample of a `StorageCluster`, a
`StoragePool`, and a `StorageNodeSet` that an administrator copies, edits, and
applies. The worker list and the `nodeConfigs` map are written by hand into three
objects that are applied one at a time, and nothing compares them against the
machines they name until the operator acts on them.

**Nothing tells an administrator what the fleet can actually carry.** Which
workers have devices free, how much memory and how many cores each has left, and
which of them are already hosting storage are all knowable from the cluster, and
all of it is worked out by hand and typed into a `nodeConfigs` map. A wrong PCI
address or a device that turns out to be mounted is found when the operator acts
on it, which is after the document was written and approved.

That is what this document adds. Discovery inspects the workers of a Kubernetes
cluster and writes what they have free as one document. Somebody reads it,
corrects it, approves it, and the operator expands it.

---

## 2. Goals and Non-Goals

### Goals

- Specify a document that describes a whole deployment, so that a fleet's
  hardware is reviewed once as one object rather than as three applied in
  sequence (§3).
- Specify the approval gate, and why it is a spec field rather than a mark in
  metadata (§5).
- Specify what expansion produces, and that it happens once (§4, §6).
- Specify what a config does when it disagrees with what is already running,
  which [`design-crd-model.md`](design-crd-model.md) §6 leaves open (§6).
- Specify `OperatorOps`, the one action it carries, and why upgrading the
  operator is not a second one (§7).
- Specify discovery: what it inspects, what it can and cannot know, and what it
  writes (§8).

### Non-Goals

- **Not the kinds it expands into.** `StorageCluster` is
  [`design-storagecluster.md`](design-storagecluster.md) and `StorageNode` is
  [`design-storagenode.md`](design-storagenode.md). This document specifies what
  the expansion writes into them, not what they then do.
- **Not the control plane.** Whether one exists, and whether the operator
  installs it, is [`design-controlplane.md`](design-controlplane.md). A
  deployment config assumes a `ControlPlane` that reports `Ready` and fails
  informatively when there is not one.
- **Not a GitOps integration.** The document is an ordinary custom resource, so
  it works with whatever applies resources. Nothing here is specific to Argo CD
  or Flux.
- **Not hardware inventory.** Discovery reports the devices a node advertises. It
  does not decide which of them simplyblock should use, which is the reviewer's
  job and the reason for the approval gate.

---

## 3. ClusterDeploymentConfig: API

Declared in `operator/api/v1alpha2/clusterdeploymentconfig_types.go`, short name
`cdc`. The type is Appendix A and a filled-in document is
[`assets/example-cluster-config.yaml`](assets/example-cluster-config.yaml). What
follows quotes the field an argument turns on and no more.

### 3.1 Shape

The document has four parts: what the deployment is, which images it runs, what
cluster to make, and which nodes to make it out of.

```yaml
apiVersion: storage.simplyblock.io/v1alpha2
kind: ClusterDeploymentConfig
metadata:
  name: production
  namespace: simplyblock
spec:
  approved: true
  environment: OpenShift
  images:
    nodeAgent:
      image: public.ecr.aws/simply-block/simplyblock:main
      imagePullPolicy: Always
    spdk:
      image: public.ecr.aws/simply-block/ultra:main-latest
      imagePullPolicy: Always
    spdkProxy:
      image: public.ecr.aws/simply-block/simplyblock:main
      imagePullPolicy: Always
  cluster:
    name: production
    maxSubsystemCount: 20
    vcpuCount: 8
    minHugePagesSize: 16G
    stripe:
      dataChunks: 2
      parityChunks: 1
  nodeSets:
    - name: rack-a
      groups:
        - name: saturn
          workers: [worker-3, worker-4]
          mgmtInterface: eth1
          dataInterfaces: [eth2]
          devices:
            nvme: ["0000:5e:00.0", "0000:5f:00.0"]
        - name: mars
          workers: [worker-5]
          mgmtInterface: eth1
          dataInterfaces: [eth2]
          devices:
            nvme: ["0000:5e:00.0"]
```

**Every image the deployment pins is in one block, and all three are software that
runs on a storage node.** `images.nodeAgent` is what the storage-node DaemonSet
runs: the agent the control plane drives a worker through, and the two init
containers that configure the host before it starts. It is written to
`StorageCluster.spec.storageNodes`, which is where the retired
`StorageNodeSet.spec.clusterImage` went. `images.spdk` and `images.spdkProxy` are
written onto every `StorageNode.spec.config` the expansion creates, because those
two fields are per node so that a later rollout can walk the fleet one machine at
a time ([`design-storagenode.md`](design-storagenode.md) §3.2) and a document
states the fleet's starting point.

The slot is `nodeAgent` and not `cluster`, which is what it was called first. The
earlier name said where the value lands and not what it is, and a reader who had
to ask what a cluster image was had already lost the fact the block turns on: these
are three processes on a worker, two of them in a pod the control plane creates
and one in a DaemonSet the operator creates.

`images.nodeAgent` and `images.spdkProxy` are ordinarily the same image, since the
agent and the proxy are one Python codebase. They are two slots because their
lifetimes differ: the agent is replaced by rolling the DaemonSet, and the proxy
only when the SPDK pod it is a sidecar of is torn down and restarted.

They are together here rather than each beside the object it configures because
pinning images is one decision taken once. An air-gapped installation overrides
all three against its own registry, and a reviewer reading the document has one
place to check what this deployment will run, which is the property the whole kind
exists for.

The control plane's own image is not one of the slots. This kind creates a
`StorageCluster` and its `StorageNode` objects and neither creates nor adopts the
`ControlPlane`, so a slot for it would be a field the expansion has nowhere to
write. It is `ControlPlane.spec.source.local.image`, and the CSI driver's is
`SimplyblockDriver.spec.image`.

Each slot is an image and a pull policy, and either may be stated without the
other: an override of the image keeps the default policy, and a pin of the policy
keeps the default image. A slot the document does not state is written nowhere, so
the field it would have filled keeps its own default rather than being overridden
with an empty string. Every image is held to the image-reference format the rest
of this API holds them to, and to no particular registry, so a mirror in an
air-gapped installation is accepted.

`images.nodeAgent` is spent only where the document creates the cluster. A document
naming an existing one in `spec.clusterRef` adds nodes to a DaemonSet already
running under an image that cluster states, and the slot is ignored the same way
`spec.cluster` is.

The two SPDK policies are recorded and not yet obeyed. The control plane starts
the SPDK pod, and its `spdk_process_start` takes no pull policy: the pod template
it renders writes `Always` for both containers. They are in the document because a
deployment states them, and they reach the pod once the control plane accepts one.

**All three sizing values sit in the cluster block, and nothing below it varies
them.** `maxSubsystemCount`, `vcpuCount`, and `minHugePagesSize` are stated once
for the deployment, because the control plane assumes them uniform across a
cluster's nodes and a node that disagrees with its peers gets a huge-page and core
layout the cluster cannot place erasure-coding chunks across evenly
([`design-storagecluster.md`](design-storagecluster.md) §3.1). A document that let
a node set name its own would be a document that can describe that fleet, which is
the one thing this API should not make easy to write.

Two of the three are still copied onto each node. `CreatingNodes` writes
`vcpuCount` and `minHugePagesSize` into every `StorageNode.spec.config.sizing` it
creates, so a node records the layout it was built with and the operator can
re-size one node at a time during a hardware upgrade; `maxSubsystemCount` is read
from the cluster instead and no node holds a copy
([`design-storagenode.md`](design-storagenode.md) §3.1). Both halves are the
expansion's, and neither is a field of this document below `spec.cluster`.

**Three levels of grouping, and each one earns its place.** A node set is the
organizational grouping, usually a rack: it names the workers a document adds or
grows together, and each node records it in `spec.nodeSet` so that a node traces
back to the part of the document that produced it
([`design-crd-model.md`](design-crd-model.md) §9.2). A group carries the per-node
configuration that identical hardware shares, so that ten workers with the same
NVMe layout are written once rather than ten times. A worker is a hostname.

The middle level is `groups` rather than `members`, because an entry is several
workers sharing one configuration rather than one of anything.

**`spec.environment` is a shorthand, and the expansion is where it is spent.** A
distribution decides whether the kubelet is reconfigured and whether CPU topology
is read, which [`design-storagenode.md`](design-storagenode.md) §5.1 carries as
`enableKubeletConfiguration` and `enableCpuTopology` on the cluster, and the
`openshift` block whose presence states the distribution. Naming `OpenShift` once decides all three, and `CreatingNodes` stamps
them onto every `StorageNode` it creates (§4.2).

**A Vanilla document states the two flags itself.** `Vanilla` names no
distribution, so it says nothing about where its workers keep the kubelet
configuration or whether they support topology-aware CPU assignment.
`spec.cluster.enableKubeletConfiguration` and `spec.cluster.enableCpuTopology`
replace what the environment would decide, and the schema takes them only when
`spec.environment` is `Vanilla`: every other environment has a reason for its
answer, such as a managed service rebuilding the kubelet configuration with every
node, and overriding that answer gives the fleet a configuration it cannot run. Left unset
on a Vanilla document, they resolve as before: the kubelet configured, CPU
topology off.

**`spec.hostOS` is the other half of the same question, and it is a separate
field because it has a separate answer.** The distribution decides what
Kubernetes does to a machine; the host OS decides what the machine itself
offers. A fleet on OpenShift runs Red Hat Enterprise Linux CoreOS and a fleet on
K3s runs whatever its administrator installed, so neither can be read off the
other. It carries the os-release `distro` and the packaging `family` that places
it, and the expansion spends the distro on
`StorageCluster.spec.storageNodes.ubuntuHost`: Ubuntu keeps the NVMe-oF modules
in `linux-modules-extra` rather than in the base install, so a storage node on
one installs the package for its running kernel before it starts.

A document that states no `hostOS` states nothing about `ubuntuHost` either, and
that is not the same as stating a host that is not Ubuntu. The cluster then
falls back to its own default, which is what a hand-written cluster gets.

**`spec.cluster.backup` is where the cluster's backups go, and it is on the
document for the reason `kms` is.** The expansion creates the cluster and its own
reconciler reads it back on the very next pass, so a store stated here is present
at the cluster's creation rather than a race with whoever patches it in
afterward. It is the one member of the template whose cluster field is mutable,
which is what makes omitting it cost nothing permanent: a cluster is given a
store whenever there is one to give. The `Secret` it names is not resolved at
admission, because it is a core object a deployment legitimately creates
alongside the document, and the cluster's creation is where its absence is
reported.

**`spec.cluster.openshift` is what a deployment onto OpenShift states beyond
the environment.** Its one member names a machine-config role the storage nodes'
own pool inherits from: adding a node creates a pool of its own,
`storage-<cluster>`, and a node belongs to exactly one custom pool, so a fleet
whose workers sat in a custom pool loses that pool's machine configuration
unless its role is named here for the new pool to select as well. The block is
read only for a document whose `environment` is `OpenShift`, and the schema
refuses one that names it without saying so: the environment says which
distribution this is, and the block is what that distribution needs said beyond
it.

**`spec.cluster.ports` is one block where the cluster has three fields.** The
NVMe-oF and RPC bases and the node agent's port are the same decision taken once,
which is which ports this deployment's nodes bind, and a reviewer reads them
together or not at all. Each member expands into the cluster field it names
(`nvmfBasePort`, `rpcBasePort`, `snodeApiPort`), and each carries the control
plane's own default, so a document that names the block shows a reviewer the
three numbers the cluster will run with rather than the one somebody happened to
state. All three are immutable on the cluster, so this is the only place any of
them can be stated at all.

The third is `nodeAgent` rather than `snodeApi` because that is what the
component is called everywhere else a document names it, `spec.images.nodeAgent`
included.

**`spec.cluster.enableNodeAffinity` is the data plane's locality, not
Kubernetes'.** It has an erasure-coded volume's I/O served from the local node's
own devices where it can, before crossing the network, and the control plane
takes it at cluster create and never re-applies it — so the document is the only
place it can be stated at all. The name is the one place this API invites the
other reading:
[`design-primary-node-placement.md`](../design-primary-node-placement.md)
§`EnableNodeAffinity` is unrelated to Tier 1 is the account of what it is not,
and co-locating a workload with its primary node is the separate mechanism
described there.

**`spec.cluster.containerResources` sizes the storage-node container.** The
container is the node's management API and not SPDK, which runs in a pod of its
own, so what outgrows the default is a node answering for many subsystems rather
than a node moving more data. It expands into the cluster's own
`spec.storageNodes.containerResources`, and stating either half of it replaces
both: the defaults apply to a cluster that states neither requests nor limits,
so a document stating requests alone produces a container with no limits at all.

`spec.cluster.initContainerResources` sizes the two init containers, which are
gone before that container starts: one writes the node's env file and the other
runs `node_configure.py` once, so what they need is a short burst rather than
the footprint of a process that runs for the node's life.

**`spec.cluster.tolerations` is where the storage-node pods are allowed to
run.** A fleet that dedicates machines to storage taints them, which is what
keeps everything else off, and the DaemonSet that lands on those machines has to
tolerate the taint or it schedules nowhere. It expands into the cluster's own
`spec.storageNodes.tolerations`, and it is on the template rather than on the
document because a growth document has no template: it names a cluster that
already states what its storage nodes tolerate, and a second statement could
only agree or disagree.

That is the same relationship the cluster's sizing has, and it is what keeps the
document ephemeral: the nodes carry the resolved flags and the sizing they were
built with, so deleting the config loses nothing. A group that needs one flag against its distribution's default sets that
flag on the node afterward, because `environment` is a starting point and not a
lock.

**A group's devices are an explicit list, never a filter.** `nvme` names NVMe
devices by PCI address and `block` names logical block devices by path, which are
the two classes simplyblock accepts as backend storage, and whichever one a group
carries is every device its workers hand to simplyblock. Both expand into the
node's `config.deviceNames`, which takes a PCI address and a device path in one
list ([`design-storagenode.md`](design-storagenode.md) §3.1).

`block` is the same shape with paths in place of addresses, and the example above
is an NVMe deployment because that is the class a fleet usually has. What decides
which member a group carries is the class the whole document is for, which is the
paragraph after next.

**Each member validates the shape it accepts**, so `nvme` takes a PCI address and
nothing else and `block` takes a path under `/dev` and nothing else. The node's
own field is looser, because it still accepts the bare device name a registered
manifest may already carry, and a config is new enough to have no such history.
Splitting the two members is what makes the validation possible at all: one mixed
list could only be checked against the union of both shapes, which accepts a PCI
address written where a path was meant.

**One class per document, and the schema is what holds it.** A cluster is built
out of one class of backend storage, because an erasure-coding stripe placed
across both is written and rebuilt at the slower class's rate
([`design-storagecluster.md`](design-storagecluster.md) §3.1). A document
describes one cluster, so every group of every node set names the same member:
either all of them carry `nvme` or all of them carry `block`, and a group naming
both is not a group this API accepts. Two CEL rules say it, one on the selection
and one on the spec (Appendix A), which makes it a rule about the document's
structure rather than about the world and therefore one that holds for a draft as
firmly as for an approval (§5.1).

**The class is derived, and `spec.cluster` does not restate it.** The groups'
device lists already say which class the deployment uses, so `CreatingCluster`
reads it off them and stamps `StorageCluster.spec.deviceClass` with it (§4.2). The
fact is stated once, in the place a reviewer is reading anyway, which is the same
reason `spec.environment` resolves into node flags rather than being written on
both. For a growth document the class is settled before the document exists, by
the cluster `spec.clusterRef` names, and naming devices of the other one is what
§5.1 rejects.

**There is no allow list to evaluate, no model to match, and no size range to fall
inside**, because a document whose meaning depends on what the hardware turns out
to be is not a document a reviewer can approve. Filters belong to the run that
produces the list, and §8.1 is where they are given.

**A group expands to one `StorageNode` per worker per slot.** The slot count comes
from the cluster's `spec.storageNodes.socketsToUse` and `nodesPerSocket`
([`design-storagenode.md`](design-storagenode.md) §5.1), so a group of two
workers on a two-socket layout produces four nodes, each carrying the group's
configuration and the cluster's sizing.

### 3.2 Immutability

**Everything is immutable once `spec.approved` is true.** Before approval the
document is a draft and a reviewer edits it freely. After approval it is the
record of what was deployed, and editing it would describe a deployment that
never happened.

That is one CEL rule on the spec rather than a marker per field, and a second
rule stops the gate itself from being closed again:

```go
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.approved) || !oldSelf.approved || self == oldSelf",message="an approved deployment config is immutable"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.approved) || !oldSelf.approved || self.approved",message="approval cannot be withdrawn"
```

**`spec.approved` itself is immutable once true.** Un-approving something already
expanded does not un-expand it, and a field that can be toggled back invites the
belief that it does.

**The field is defaulted and serialized rather than omitted when false, and the
`has()` guard is why both rules work.** A bool omitted when false is a key the API
server never stores, so a rule reading `oldSelf.approved` on a document that has
never been approved fails to evaluate rather than reading `false`, and a rule that
fails to evaluate denies the request. Spelled without the guard, the immutability
rule refuses every approval there could ever be. `+kubebuilder:default=false` and
the absent `omitempty` put the key in the stored object, and the guard carries the
documents written before the default existed. It is also what a reviewer needs:
the gate they are being asked to open has to be visible in the document rather
than implied by its absence.

Both rules are restated by the validating webhook of §5, which is what turns a
rejection naming a CEL rule into one naming the field that was edited.

### 3.3 Status

`status.phase` is `Draft`, `Expanding`, `Expanded`, or `Failed`.

`Expanded` and `Failed` are where an expansion ends. `Expanded` is never left.
`Failed` is left one way only: a document that failed in `Activating`, with its
cluster and its nodes already created, becomes `Expanded` if every node it
created comes online within a day of the step's deadline. The controller then
asks for the activation the document still owed and emits `ActivatedLate`.
Finishing the activation is not re-running the deployment, and a document that
failed in any earlier step stays `Failed`.

`Draft` is an unapproved document, and it is the phase a discovery run's output
starts in. Nothing reconciles a `Draft` beyond validating it, which is what makes
review safe: a document that is wrong is a document that has done nothing.

`status.clusterRef` names the `StorageCluster` the expansion produced or added
to, and `status.nodeRefs` lists the `StorageNode` objects, so that a config that
has been expanded says what it expanded into. Those references are what make the
document safe to delete: they are a record, not a dependency, and nothing
resolves them after expansion.

`status.observedGeneration`, `status.message`, and `status.step` follow the group
conventions ([`design-crd-model.md`](design-crd-model.md) §3.1, §7.9).

---

## 4. ClusterDeploymentConfig: Controller

`ClusterDeploymentConfigReconciler`, in
`operator/internal/controllers/deployment/clusterdeploymentconfig_controller.go`.

### 4.1 Reconcile

```
  CR observed
    │
    ▼
  phase Expanded or Failed? ← terminal, return (a document Failed in
    │                          Activating is first given its late activation)
    │  no
    ▼
  spec.approved false?      ← Validating: check the document, stay Draft
    │  approved
    ▼
  ControlPlane Ready?       ← hold, emit ControlPlaneNotReady
    │  yes
    ▼
  The expansion machine (§4.2)
```

**A `Draft` is validated on every reconcile and expanded on none.** Validation
writes what it found into `status.message` and nothing else, so a reviewer sees
the problems before approving rather than after. That is the whole value of the
gate: a document that names a worker which does not exist should say so while it
is still a draft, which is also why admission lets such a draft be saved (§5.1).

**This is the only check a device gets before the deployment runs**, since
admission does not look at devices (§5.1). A config discovery wrote cannot be
wrong about them, because the list came from the inspection. A hand-written one
can, and `DeviceNotFound` in `status.message` is what says so while the document
is still editable. Approving without reading it is how a device mistake becomes
an immutable document, and no mechanism below the reviewer prevents that.

**The erasure coding is the other thing only this operator checks.** A scheme
decides how many storage nodes the deployment must have: the control plane's
activation floor `ndcs+1`, and at least three, which is 3 for 1+1, 2+1, 1+2,
and 2+2, and 5 for 4+1 and 4+2. With two parity chunks that floor tolerates one
failure only, and the control plane reports the cluster degraded until it has
`ndcs+npcs` nodes; below `ndcs+2*npcs` it also reports degraded while it
rebalances after an outage. The control plane holds the floor at activation,
after every node has been created, so validation checks it first.
Validation counts the nodes the document produces, one per slot per worker, adds
the ones the cluster already has for a growth document, and reports
`StripeBelowMinimumNodes` when the total is short. A document that says nothing
about erasure coding is counted as 1+1, because that is what the control plane
defaults to.

**The same scheme decides what those nodes hand over and how they are spread.**
Every storage node needs at least one data device, since a node without one is
counted toward the node minimum while buying none of what the minimum is for;
the cluster needs `ndcs+2*npcs` data devices in all, the stripe's width plus a
spare device per tolerated failure to rebuild onto, which is `ndcs+npcs` when
`spec.cluster.raidDevices` declares every device protected below simplyblock by
a hardware RAID LUN or an md or dm array, so that a disk failure never costs the
stripe a chunk; and where a cluster in failure-domain mode
(`enableFailureDomains`) has groups or nodes that declare failure domains,
`ndcs+npcs` distinct domains are needed, one per chunk, so that losing a domain
costs a stripe one chunk and never two. Without the mode, the control plane is
never told a node's domain, so a declared one places nothing and is held to no
floor: discovery writes the zones it reads whether or not they are enough for
the mode, and a fleet labeled by zone to split it into clusters is one such
case. A device `enableJournalDevice` dedicates to the
journal is one per storage node and carries no data, so it is counted out
first. A device is what the control plane takes as one: an NVMe namespace, or a
logical block device. A group names an NVMe controller once, by its PCI address,
and the controller hands over every namespace on it, read from the probe report
of the discovery run the document carries the label of. Claiming a controller
detaches it from the kernel whole, so a controller with any namespace in use,
or one something holds, hands over none. A controller whose namespaces the
report cannot show (no report, or one already detached from the kernel) counts
as one, as a lower bound. The nodes the cluster already has are counted from
the control plane's report of their storage devices, which counts namespaces,
and failing that from their device names. A worker nobody can count is held to
neither device floor, a lower bound is held only to a floor it already clears,
and the total is not asserted while either is in it. `StripeBelowMinimumDevices` names the group, or
the node, that is short, and `StripeBelowMinimumFailureDomains` the domains the
document ends up with. A declared single-node cluster keeps its own rule, a
device per chunk on its one node, and is not held to the domain floor. These are
the floors the control plane's own activation gate does not have: it counts
`ndcs+npcs+1` devices and nothing else.

**Nodes that share a worker are counted, and then counted again.** The minimum is
a node count, and a fleet that reaches it by running several nodes per socket on
two workers has not bought the independent spare the count was asking for, since
every node of a worker fails with the worker. `StripeBelowMinimumWorkers` is that
case reported separately, so that the remedy — another machine rather than
another slot — is the one stated.

### 4.2 The expansion machine

```
  approved, control plane ready
    │
    ▼
  Validating        ← workers exist, devices are plausible and of the cluster's
                      class, no conflict (§6)
    │  clean
    ▼
  CreatingCluster   ← create or resolve the StorageCluster
    │
    ▼
  AwaitingCluster   ← wait for status.uuid
    │
    ▼
  CreatingNodes     ← map the failure domains, then one StorageNode per
                      worker per slot
    │
    ▼
  Activating        ← wait for this document's own nodes, then ask for the
                      cluster to be activated
    │
    ▼
  phase: Expanded
```

**`CreatingCluster` stamps the device class it read off the groups.** The document
carries no field for it (§3.1), so the step takes the member every group used and
writes it to `StorageCluster.spec.deviceClass`, where it is immutable from that
moment ([`design-storagecluster.md`](design-storagecluster.md) §3.2). Resolving an
existing cluster writes nothing: the cluster's class already holds, and a document
whose groups disagree with it was rejected at approval (§5.1).

**`CreatingNodes` resolves the document's shorthands as it writes.** Each node
gets the cluster's sizing and its group's devices as one `config.deviceNames`
list (§3.1). Nothing on the node refers back to the config, which is what §4.3
means by the document owning no part of the deployment.

**`CreatingNodes` maps the document's failure domains before it creates a node.**
A group's `failureDomain` is a label, and the control plane indexes a failure
domain by integer, so the step gives every label the document introduces an
index in the cluster's `status.failureDomains`
([`design-storagecluster.md`](design-storagecluster.md) §3.3). It does this for
a cluster the document created and for one it joined through `clusterRef`, and
it only adds: a label already mapped keeps its index. Writing the mapping first
means no node's add runs before the index it sends exists. The mapping holds at
most 256 labels, so validation refuses a document that would take its cluster
past that with `TooManyFailureDomains`, counting the labels the cluster already
maps. Without it the status patch would be refused on every pass and the
expansion would stall after approval.

**The distribution flags `spec.environment` stands for land on the cluster, not on
each node.** They configure the storage-node workload, which is one DaemonSet for
every node it schedules, so they are resolved once onto
`StorageCluster.spec.storageNodes`
([`design-storagenode.md`](design-storagenode.md) §5.1) rather than stamped node
by node. §12 Q1 is the mapping.

**`CreatingNodes` is the step that must be idempotent, and it is by construction.**
A `StorageNode` is identified by `(clusterRef, workerNode, slot)`
([`design-storagenode.md`](design-storagenode.md) §3.1), so the step lists what
exists for the cluster and creates only the slots that do not. A crash part-way
through creates the rest on the next pass and duplicates nothing.

**A slot is filled by a node that runs there, and by nothing else.** A node in
phase `Removed` keeps its object and fills no slot, so a growth document naming
its worker creates a new node there. The name a slot derives can be held by a node
that does not fill it: a node migrated to another worker keeps the name it was
built with, and so does a removed one. The step reads the holder of a name the
create finds taken, and creates the slot's node under the next name of the slot
when the holder is not the slot's node, with a `NodeNameTaken` event that names
the holder. The next pass finds that node by its worker and slot, as it finds
every other.

The step reads the nodes from the API server and not from the cache. The cache
is behind exactly when the step decides: it does not hold the node the pass
before created, and after a migration it still shows the moved node on the
worker it left.

A node on the document's record stays there while its object exists, wherever
it runs and whatever its phase, and is asked for before the slot's present
node: the node another document gave the worker afterward is that document's.
A recorded node whose object was deleted is created again.

A node of another document that is being removed from the slot, in phase
`Removing` or deleted, is neither recorded nor built beside. The step waits for it
to be gone, with an `AwaitingNodes` event that names it, and then creates the
slot's node. A removal that outlives the step's deadline fails the document.

**`Activating` waits for this document's own nodes and then asks for the
cluster.** A document knows how many nodes it made, so it knows when the
deployment it describes is whole, and stopping at "the objects exist" would leave
a cluster serving nothing behind a document reporting `Expanded`, with nothing
saying that one more thing was required of anybody. The step holds while any node
it created is still coming up, raises one `StorageClusterOps` activation when they
are all Online, and completes when that operation does.

**It waits for its own nodes and not for the fleet.** The set it watches is the
one `CreatingNodes` wrote, so a document adding four nodes to a twenty-node
cluster waits for four. Provisioning is still the node controller's and still
bounded by `nodeProvisioningBudget`. What the document adds is the knowledge of which
nodes are its own.

**The budget is the document's to state.** `nodeProvisioningBudget` is the
cluster's field, and the template carries it because the document is what states
the size of a deployment: thirty workers added one at a time is the difference
between an afternoon and a week, and there is no later moment at which somebody
is asked. A document that states nothing leaves the field unset, so the cluster's
own default of one decides it rather than the expansion inventing a cap nobody
reviewed.

**The activation is asked for once.** `Activating` is re-entered on every
reconcile until the operation finishes, and the operation is named after the
document rather than generated, so a second pass finds the one that exists rather
than raising another.

**The request is the document's own: `<document>-<cluster>-<hash>-activate`.**
Every document that has to ask for an activation raises one of its own. Named
for the cluster alone, the documents of a cluster shared one request, and only
one of them could own it. The others found it, raised none, and could not tell
a request that had failed from one that had done what they needed, so a cluster
could stay not activated behind a document reporting `Expanded`. The hash is of
the document and the cluster. Both names may hold a hyphen, so the joined name
alone does not say where the document's ends, and it is what keeps two
documents, or a document and a cluster's old request, from sharing a name. A
name too long for an object is cut ahead of the hash.

A request the document raised under the old name, `<cluster>-activate`, is still
the document's and is not raised again. An object under the document's request
name that the document does not control holds the step, with the Warning event
`ActivationRequestTaken`, until it is deleted.

**An activated cluster is asked for no activation.** A cluster whose
`status.status` is `active`, `degraded`, `read_only`, `in_expansion`, or
`in_shrink` needs none, so the document that adds workers to it ends the step
with `ActivationNotNeeded` and raises nothing. It is therefore not held for the
control plane's running `node_add` either: that hold exists because an
activation asked for in the tail of an add fails, and a `node_add` task names no
document, so held for it the document would wait on every other document's
adds. The status decides and not the phase, because a cluster under a node add
is `in_expansion`, which the phase reports as `Provisioning`.

**A suspended cluster is left to the control plane.** The control plane
activates a suspended cluster itself, once its nodes are back. A document's
request would take that activation over without the check of the nodes, so the
document waits with `AwaitingClusterRecovery` and raises nothing. The step's
deadline bounds the wait.

### 4.3 Deletion

**There is no finalizer, and that is deliberate.** Deleting a
`ClusterDeploymentConfig` deletes a document. Nothing references it and nothing
reads it after expansion, so there is nothing to clean up.

Specifically, it does **not** own the `StorageCluster` it created, nor any
`StorageNode`. An owner reference would make deleting the document delete the
cluster and every volume in it, which is the opposite of ephemeral.

**The one object it does own is the activation it raised.** The
`StorageClusterOps` of §4.2 carries a controller reference to the document,
because it is the document's own act rather than a lasting part of the deployment:
an operation that has finished is a record of a request, and deleting the request
with the document that made it leaves the cluster it activated untouched.

---

## 5. Approval Is a Field, and a Webhook Enforces It

Approval is `spec.approved`, a field on the document rather than a mark in its
metadata. [`design-crd-model.md`](design-crd-model.md) §3 states the reason in its
own terms: a trigger kept in metadata is untyped and unvalidated, has no status, and
presents no RBAC surface.

A spec field is typed, so `approved: "yes"` is rejected at admission rather than
silently read as unset. It is visible in a diff, so a GitOps review shows the
approval as a change rather than as metadata churn. And it is the thing
`status.phase` reports on, so `Draft` against `Expanding` is a legible pair.

`storage.simplyblock.io/ready-to-deploy` is an output. The operator sets it on an
approved config so that a selector can find one, and reads it from nowhere.

### 5.1 The approving edit is the one that is validated

`ClusterDeploymentConfigValidator`, in
`operator/internal/webhook/clusterdeploymentconfig_validator.go`, is a validating
admission webhook on `create` and `update`. It treats the two kinds of edit
differently, and the asymmetry is the design.

**A draft is admitted on its structure alone.** The OpenAPI schema and the CEL
rules of §3.2 are the whole check. A draft may name a worker that does not exist
and a device no node advertises, because a document that could not be saved until
it was correct is a document nobody can work on, and the controller reports what
it found in `status.message` (§4.1) so that a reviewer fixes it in place.

**The edit that sets `spec.approved` to true is validated against the Kubernetes
API.** Every worker named by every group has to exist as a Node,
`spec.clusterRef` has to resolve to a `StorageCluster` when it is set and to
nothing when it is not (§6), the class the groups name has to match that cluster's
`spec.deviceClass` where one is named, no other approved config may already own
the cluster this one would create, and the deployment has to have the storage
nodes its erasure-coding scheme requires (§4.1). All five are answerable from
objects the operator already caches, which is what makes them cheap enough to
answer inside an admission request.

**The erasure-coding check is the one with nothing behind it.** The other four
are refused again later by something — a node create, the expansion's own
refusals — where this one is refused by nothing: the control plane accepts a
cluster whose fleet is too small for its stripe, activates it, and serves from
it. The schema refuses an unsupported scheme at the apply, which is CEL's half
(`StripeSpec` in
[`design-storagecluster.md`](design-storagecluster.md) §3.1), and the node count
is this webhook's, because a schema cannot count objects that do not exist yet.

**The class check is the one of the four that has a schema half.** That every
group agrees is CEL's (§3.1), and it holds from the first draft. What admission
adds is the comparison a schema cannot make, against a cluster that exists: a
growth document naming block devices for an NVMe cluster is a document whose nodes
would be rejected one at a time by `StorageNodeValidator`
([`design-storagenode.md`](design-storagenode.md) §3.4), which is a slower way to
learn it and leaves a half-expanded deployment behind.

**Devices are not on that list, because deciding what a cluster could use is
discovery's job (§8).** The inspection that knows whether a device is mounted,
busy, or partitioned runs per node and against the node, not against the API
server, and an admission handler is the wrong place to wait for it. What the
webhook would gain by asking is a check the draft has already been given.

**Admission is the right place for the checks it does keep, because §3.2 makes
the document immutable.** A config that reaches `Failed` on a misspelled worker
cannot be corrected, only deleted and rewritten, and the approval that produced
it is already in the audit trail. Rejecting the approving apply costs one error
message. Admitting it costs a dead document and a `Failed` record of a deployment
that never happened.

**`Validating` stays the first step of the expansion machine, and it is where a
device is checked.** The webhook answers for the cluster as it stood at the moment
of approval, and a worker can be cordoned in the seconds before the controller
acts, so §4.2 checks again. It is also the step that can afford the per-node
inspection admission cannot, so a device that stopped being available between the
draft and the expansion is caught there.

### 5.2 The rules are enforced in two places

The CEL rules are the floor and they hold whatever else is installed. The webhook
restates them because the two rejections say different things: CEL names the rule
that failed, and the webhook names the field that changed and what to do instead,
which for an edit after approval is to write a second config naming the cluster
in `spec.clusterRef` (§6).

**`failurePolicy: Fail`**, for the reason `StorageNodeValidator` already gives in
this repository. The webhook server runs inside the operator pod, so its
availability tracks the operator's, and when the operator is down nothing expands
anyway. A window in which approvals are admitted unchecked is a window in which
immutable mistakes are created, and that is worse than a window in which no
document can be approved.

**Nothing is exempt, which is where this webhook parts company with its
sibling.** `StorageNodeValidator` admits the operator's own service account and
denies everyone else, because only the operator may re-point a node. Here the
operator needs no such exemption: an `OperatorOps` run writes drafts (§8.3), and
a draft is what the permissive path already admits. An exemption on the strict
path would be worse than useless, because a config the operator could approve and
an administrator could not is a gate with a hole in it.

**Approving is not a review step in front of the deployment. It is the
deployment.** Setting `spec.approved` is the instruction to build the cluster,
and the word describes who does it rather than a governance stage the document
passes through. Kubernetes authorizing the whole resource is therefore correct
rather than a limitation: whoever may write a `ClusterDeploymentConfig` in this
namespace is whoever may deploy simplyblock into it, and those are the same
authority.

That is also why nothing here separates approving from editing. A separate
approval kind, or a `SubjectAccessReview` against a verb no editor holds, would
divide one action into two permissions and leave the first of them able to
deploy a cluster by writing a document that is already approved.

---

## 6. Expansion Is Create-Only

[`design-crd-model.md`](design-crd-model.md) §6 leaves open "what the generated
object is reviewed against, and what happens when it disagrees with what is
already running." This is that answer.

**A config creates or adds. It never reconciles a difference.**

| `spec.cluster.name` resolves to | `spec.clusterRef` | Expansion does                             |
|---------------------------------|-------------------|--------------------------------------------|
| No existing `StorageCluster`    | absent            | Creates the cluster and all its nodes      |
| An existing `StorageCluster`    | absent            | Refuses: `ClusterExists`, phase `Failed`   |
| An existing `StorageCluster`    | set to it         | Adds only the nodes that do not exist yet  |
| No existing `StorageCluster`    | set               | Refuses: `ClusterNotFound`, phase `Failed` |

**A config describes one cluster.** A deployment with two clusters in one
namespace is two documents, and the expansion never produces or extends more than
the one `spec.cluster` or `spec.clusterRef` names.

**Growth is a second document, not an edit of the first.** Adding a rack means
writing a config that names the existing cluster in `spec.clusterRef` and lists
only the new node sets. That keeps every config a record of one deployment
action, keeps them all immutable after approval, and means the audit trail of how
a cluster reached its current size is a series of documents rather than a series
of revisions to one.

**A config never removes anything.** A node set dropped from a later document
does not drain a node, and a device removed from a group does not shrink a node.
Removal is destructive and belongs to `StorageNodeOps`
([`design-storagenode.md`](design-storagenode.md) §8), where it is deliberate,
audited, and drains first. A document that could remove nodes by omission would
make a typo a data-loss event.

**Refusing rather than merging is the conservative half of a decision that has a
real cost.** An administrator whose config names an existing cluster by accident
gets a `Failed` document and a clear reason, which is cheap to fix. The
alternative, merging, would have the operator decide what a difference means, and
the differences that matter here are of the form *this node's device list
changed*, whose only correct handling is not to apply it to a node that already
has data on those devices.

---

## 7. OperatorOps

Declared in `operator/api/v1alpha2/operatorops_types.go`, short name `oops`, and
reconciled by `OperatorOpsReconciler` in
`operator/internal/controllers/deployment/operatorops_controller.go`, beside the
config its discovery action writes. The type is Appendix B.

**`OperatorOps` carries no target reference.** Every other `Ops` kind in the
group names the entity it acts on
([`design-crd-model.md`](design-crd-model.md) §3), and this one acts on the
operator process, which is not a resource in this API group. The absent field is
the signal, and the kind's name is the target.

**With no target there is no `activeOpsRef` to release, and the finalizer stays.**
`storage.simplyblock.io/operatorops-finalizer` is what holds a run in `Terminating`
until it reaches a terminal phase, so a delete arriving mid-`Probing` cannot leave
node inspections running with nothing recording them
([`design-crd-model.md`](design-crd-model.md) §3.1). Two runs at once are possible
for the same reason a lock is not: they read and write nothing the other depends on,
and each names its own output through `spec.discover.configName` (§8.1).

**`OperationQueued` is therefore declared and unreachable**, which is the case
[`design-crd-model.md`](design-crd-model.md) §3.3 makes for keeping the six reasons
closed: this kind emits it if it ever gains something to wait on, and every consumer
already handles it. It is the same shape as `OperationAborted` on a kind whose graph
declares no abort edge.

```go
// +kubebuilder:validation:Enum=Discover
type OperatorOpsAction string
```

| Action     | Steps                                | Produces                               |
|------------|--------------------------------------|----------------------------------------|
| `Discover` | `Inspecting` → `Probing` → `Writing` | A `ClusterDeploymentConfig` in `Draft` |

[`assets/operator-ops-discover.yaml`](assets/operator-ops-discover.yaml) is what the
three cases look like as objects: the smallest run that does anything, a run narrowed to
the workers and devices somebody intends to use, and the same object once it has
answered.

**The action field stays, with one value in it.** Every `Ops` kind in the group
is dispatched on `spec.action`
([`design-crd-model.md`](design-crd-model.md) §3), so a kind that left its single
action implicit would be the one kind whose shape has to change the day it gains
a second.

### 7.1 Upgrading the operator is not one of its actions

Upgrading the operator is the obvious second action. `OperatorOps` does not
carry it.

**The chart's entire scope is the operator's own lifecycle.** It renders the
operator Deployment, the CRDs, the RBAC, and the CSI driver, and it renders no
storage topology at all (§1). Whoever installed simplyblock therefore already
holds the mechanism that upgrades the operator, and on OpenShift, OLM holds a
second one. An `Upgrade` action would be a third implementation of the one thing
the existing two are for, and unlike them it would have no way to roll the CRDs
and the RBAC forward with the image.

**It would also run inside the thing it operates on.** The pod that patches the
Deployment is the pod the rollout replaces, so it never observes the outcome.
Carrying an operation across that gap costs a step persisted before the patch, a
record whatever comes up has to recognize as its own, and a deadline that turns a
version which never converges into a failure. All of it is machinery for a state
`helm upgrade` reaches directly.

So the operator is upgraded by whatever installed it, which is the same answer
for a Helm release, an OLM subscription, and a GitOps controller reconciling the
chart. `Discover` justifies the kind on its own: it is a one-shot operation
against no resource, producing a resource, which is exactly the shape an `Ops`
kind exists for.

---

## 8. Discovery

`Discover` inspects what is there and writes what it found. It changes nothing.

### 8.1 What it inspects

| Source                                                  | Yields                                                       |
|---------------------------------------------------------|--------------------------------------------------------------|
| The Kubernetes API's node list                          | Worker hostnames, labels, taints, and allocatable resources  |
| Each node's available NVMe devices                      | Candidate devices, by PCI address (§8.2)                     |
| Each node's available block devices, where enabled      | Candidate devices, by persistent path (§8.2)                 |
| Node labels, annotations, and cluster-scoped services   | `spec.environment`, from the markers a distribution leaves   |
| Each node's `/etc/os-release` and `uname`               | `spec.hostOS`, when every worker agrees                      |
| `StorageNode` objects in the namespace                  | Which workers and devices are already taken                  |
| Each probe's list of the namespace's Multus definitions | Whether the named network attachments can attach each worker |

**Discovery reads the cluster it runs in and nothing else.** What a worker has
free is a property of the worker, so the Kubernetes API and the node itself are
where both halves of it are read. There is no control-plane client and no backend
call, which is why this document has no backend API requirements.

**A block device is named by the persistent path udev published for it, never by
its kernel path.** A document is written once and read back on every configure
the deployment performs, the first of them possibly after a reboot, and
`/dev/sdb` names whichever disk the kernel found second this boot. On the QEMU
workers this was developed against, the disk the kernel calls `sdb` is the one
the hypervisor calls `drive-scsi0` and `sda` is `drive-scsi2`, so a host that
probes its controllers in another order hands each kernel name to another disk;
both names exist and both resolve, so a document naming the first would hand a
storage node a disk it was never given and nothing would say so. The probe
therefore reports the `/dev/disk` link a device answers to alongside its kernel
path, preferring the one built from what the device itself reports — a WWN, an
NVMe namespace's EUI or UUID, the identifier in a partition's own partition
table — over one assembled from the model and serial its enclosure exports. A
device udev published no link for is named by its kernel path, which is all
there is.

**A discovery run reports only what is unclaimed, which is what makes re-running
it useful.** A worker that already carries a `StorageNode`, and a device that node
already names in its `spec.config`, are not candidates, so a run against a deployed
fleet finds the machines and disks nobody has taken yet. A `StorageNode` in phase
`Removed` is not carried by its worker any more: its object stays and still names
the worker, and the worker is a candidate again. What it writes is
therefore a growth document (§6): the same `spec.clusterRef` and only the node
sets that would be new. Re-running discovery after every expansion is how a fleet
is grown without anybody writing a worker list by hand.

**`spec.discover.mode` states what the run drafts for, because `clusterRef` alone
cannot.** A run without `spec.discover.clusterRef` drafts a new cluster, and that
is also exactly what a growth run looks like when the field was left out. The
draft is valid either way, and approving the wrong one makes a second cluster of
the workers that were to join the first. `mode: New` and `mode: Grow` say which
was meant, and admission holds the two against each other: `Grow` requires
`clusterRef`, and `New` refuses it.

| `mode`   | `clusterRef` | The run                                                                                |
|----------|--------------|----------------------------------------------------------------------------------------|
| unstated | unstated     | Drafts a new cluster. Beside an existing cluster it warns (`NewClusterBesideExisting`) |
| unstated | stated       | Drafts a growth document for that cluster                                              |
| `New`    | unstated     | Drafts a new cluster and does not warn: the second cluster was asked for               |
| `New`    | stated       | Refused at admission                                                                   |
| `Grow`   | stated       | Drafts a growth document for that cluster                                              |
| `Grow`   | unstated     | Refused at admission                                                                   |

The field is optional so that a run written before it existed behaves as it did.
The warning stays a warning and is not a refusal, for the same reason: a run
without `mode` beside an existing cluster was valid, and the automatic first run
(§8.4) and every stored manifest state none.

**`spec.environment` is detected, not asked for.** A distribution leaves
evidence in several places at once: the labels and annotations its installer puts
on nodes, the services and API groups only it registers, and the node images it
boots. Discovery reads them together and writes the distribution it concluded,
which is what makes the field a finding a reviewer corrects rather than a
question a reviewer answers. §3.1 is what the answer then buys.

**`spec.hostOS` is read the same way and stated only when the fleet agrees.**
Each probe reads its own host's `os-release`, which is on the worker's root
filesystem rather than in the trees the rest of the inventory comes from, and
the run states what every worker reported. One document becomes one cluster,
which runs one storage-node DaemonSet, which carries one host OS for every
worker it schedules, so a fleet whose workers run different distributions has no
answer to state: the run states none and writes an event naming which worker
runs what. The same is true of a fleet whose `os-release` nothing could read,
which on a probe means its host's root filesystem was not mounted into it.

**`spec.discover.tolerations` is what the run may probe through, and what the
draft then states.** A worker carrying a `NoSchedule` or `NoExecute` taint that
none of them tolerates is not inspected, and its `WorkerDeclined` event names
the taint. A probe pod is pinned with `spec.nodeName`, which bypasses the
scheduler: the kubelet still refuses or evicts it for an untolerated `NoExecute`
taint, and a `NoSchedule` taint would not stop it, but the storage-node
DaemonSet is scheduled and would not land there, so the run declines both
effects alike. A run against a dedicated storage plane that tolerates nothing
inspects nothing. The same tolerations reach the draft's
`spec.cluster.tolerations`, because the taints a run was allowed to probe
through are the taints the cluster it proposes has to live with, and a document
that stated the machines but not their taints described a deployment whose
DaemonSet schedules nowhere. `PreferNoSchedule` keeps no pod off a node and is
ignored.

**Including control-plane nodes tolerates the taint that marks them.** kubeadm
and most distributions taint every control-plane node with
`node-role.kubernetes.io/control-plane` (older clusters with
`node-role.kubernetes.io/master`). A run that includes control-plane nodes,
through `enableControlPlaneNodes` or because the cluster is compact, tolerates
those taints on nodes whose role labels make them control-plane nodes, and on
no other node. The draft adds a toleration for each such taint on a
control-plane node it includes, with a note naming the node, so the storage-node
DaemonSet lands where the draft put a storage node. A run that excludes
control-plane nodes declines one for its role before its taints, so the event
names the one setting that resolves both.

**A condition taint is declined as transient.** The node lifecycle controller
taints a node under `node.kubernetes.io/` while it reports a condition (not
ready, unreachable, under memory, disk, or PID pressure), and the cloud provider
taints it `node.cloudprovider.kubernetes.io/uninitialized` until it is
initialized. A probe there fails or is evicted, so the node is declined,
and the event says to run discovery again once the condition has cleared rather
than pointing at the tolerations: tolerating it would copy a toleration for a
passing state onto every storage node of the draft.
It also means two documents written against one Kubernetes cluster agree on it
without anybody coordinating, since both runs read the same evidence.

**A run names network attachments or uses host networking, never both.**
`spec.discover.networkAttachment` names the Multus NetworkAttachmentDefinitions in
the run's namespace that the storage nodes are attached through, `management`
always and `data` optionally. Absent, the draft names host interfaces as it always
has. Present, every group of the draft carries the same `networkAttachment` and
names no interfaces, and with `management` alone, data traffic flows through the
management attachment, as it flows through the management interface of a group
that names no data interfaces. Each probe lists the definitions and the report
carries them (report version 11), because what a definition builds on is the
worker's: a macvlan, ipvlan, or host-device on a NIC the worker lacks leaves its
pod unable to start. A name the namespace does not hold fails the run before any
worker is probed, naming the definitions the namespace holds: an attachment the
administrator asked for is never replaced by host networking. A worker whose
probe could not read the definitions, and a worker missing the host interface,
are each refused with the reason. A cluster that does not serve the kind has no Multus, and the run
then drafts host networking and raises `NetworkAttachmentsUnavailable`. The
document's schema keeps the two apart: a group names its interfaces or its
attachment, and every group of a document uses the same networking. Building
storage nodes on attachments is not part of this document's expansion, so a
document carrying them is held from approval with `NetworkAttachmentNotDeployable`.

**Two classes of backend storage, and a run scans one of them.** NVMe devices are
the class simplyblock has always accepted, and logical block devices are the class
26.4 adds. `spec.discover.enableLogicalBlockDevices` scans the block class, and
leaving it unset scans NVMe. It selects rather than adds, because the draft a run
writes describes one cluster and a cluster is built out of one class
([`design-storagecluster.md`](design-storagecluster.md) §3.1): a run reporting
both would write a document no reviewer could approve and no CEL rule would admit
(§3.1).

The field sits on `spec.discover` beside `enableJournalDevice` rather than inside
`deviceFilter`, because it does not narrow the candidates. It decides which class
of them is looked at, which of the filters apply, and what `enableJournalDevice`
resolves, since the two classes lay out a journal differently.

Unset is the conservative default for two reasons. Upgrading to 26.4 must not
change what a discovery run reports, and NVMe is what every deployment before it
was built out of, so a fleet that never meant to use anything else needs no field
to say so.

The class a run scans is therefore the member its draft's groups carry (§3.1).
NVMe candidates become `nvme` entries and block candidates become `block` entries,
and no draft holds both.

**`spec.discover.deviceFilter` narrows the candidates before they are written.**
It is the only place in either kind that a device is described by a rule, and it
has one set of filters per class. `pcieAllowList`, `pcieDenyList`, and `pcieModel`
narrow the NVMe class, matching on an address and a model string only an NVMe
device has. `blockAllowList` and `blockDenyList` narrow the block class, matching
device paths. `driveSizeRange` applies to whichever class the run is scanning,
because a size is a property of any device.

**A filter for the class the run is not scanning is refused.** A PCI list beside
`enableLogicalBlockDevices: true` describes devices this run will never look at,
and a block list without it does the same in the other direction, so a CEL rule on
`spec.discover` rejects both combinations (Appendix B). Ignoring them instead would
leave an administrator reading a narrowed run that was never narrowed, and the
draft they would then review is the whole fleet's disks.

On a fleet that is uniform about which slot holds the boot device, one deny list
keeps that device out of every group of every draft, which is the difference
between a reviewer correcting one document and a reviewer correcting each of
twenty groups. The block class has the same shape of problem and the same answer:
`/dev/sda` is the root disk on most of them, and one entry in `blockDenyList`
keeps it out.

**The filter is an input, and it is not written down.** What the draft carries is
the explicit list the filter produced (§3.1), so a config states which devices a
group uses rather than the rule that selected them, and re-running the filter
later against changed hardware cannot change what a reviewer already approved.

### 8.2 What it cannot know

**Working out what the cluster could use is what this phase is for.** The
question a discovery run answers is which of a fleet's machines and disks are
free to be given to simplyblock, and everything below is how it decides. Nothing
later re-derives it: admission does not look at devices (§5.1), and the expansion
re-checks the answer rather than recomputing it.

**What a node reports is its available devices.** Available is a narrow word,
and it means all three of not mounted, not busy in any other way, and carrying no
partitions. A device failing any of those is in use, or looks enough like it that
an inspection cannot tell, so the inspection excludes it rather than handing a
reviewer the job of noticing.

**Partitions are the one condition an administrator can override.**
`spec.discover.enablePartitionedDevices` reports partitioned devices alongside
the available ones, for the case where the partition table is stale and the
device is meant to be handed over anyway. It sits on `spec.discover` rather than
inside `deviceFilter` because it widens what a run reports, where every filter
narrows it. The disk is taken whole, on an NVMe run and on a logical block
device run of whole disks alike.

**A logical block device run chooses between whole disks and partitions.** A
cluster does not mix the two, and `spec.discover.blockDeviceUnit` states which
the run proposes. `Disks`, which is also what unset means, proposes whole disks
and no partition, and takes a partitioned disk whole when its partitions are
what a previous simplyblock deployment left or when `enablePartitionedDevices`
waives its table. `Partitions` proposes partitions (one of each disk, the
largest) and no whole disk but the one journal disk of a run that also sets
`enableJournalDevice: true`, and `enablePartitionedDevices` has no effect on it. The
unit is refused on an NVMe run, which takes every device whole.

Naming a partitioned device in a group is
then how it is forced into use (§3.1). Mounted and busy stay absolute: a device
another subsystem is writing to is one simplyblock would corrupt, and a flag that
turned that into an intention would be a flag for losing data.

**Which of the available devices simplyblock should use.** Available means
nothing is using the device today, which is not the same as this cluster being
the thing that should own it. A scratch disk, a device staged for another system,
and a disk an operator left unmounted mid-repair are indistinguishable to an
inspection. Discovery lists what it found and does not choose, which is the
single largest reason the approval gate exists. A `deviceFilter` narrows the list
further, and narrowing is not choosing: the filter is written by the same
administrator who then reviews the result, so it moves the judgment earlier
rather than removing it.

**How workers should be grouped.** It groups by identical hardware, which is a
guess at intent: two racks with identical machines are one group by that rule and
two by any sensible operational one. A reviewer regroups.

Identical hardware means the same device list, and a group carries one list for
every worker in it, so what counts as identical follows from how a device is
named (§8.1). Under kernel names it meant identical enumeration order, which is
not a property of the hardware at all: two machines with genuinely different
disks both call theirs `sda` and grouped together, which wrote one device list
that was wrong for whichever of them the reviewer did not check. Under persistent
names it means what it says. A fleet of cloned virtual machines names its disks
identically — `drive-scsi0` is `drive-scsi0` on every one of them — and groups as
one; a fleet of real machines names each disk by something only that disk
carries, so each worker describes its own group. The second is the honest
document: one device list shared between workers was only ever correct because
kernel names repeat.

**What the failure domains are.** Rack and power topology is not in the
Kubernetes API. Where nodes carry `topology.kubernetes.io/zone` discovery copies
its value into `failureDomain` verbatim, which the field's label shape is what
makes possible: a zone is called `eu-central-1a` and a rack is called `rack-b`,
and both survive into the document as themselves
([`design-storagenode.md`](design-storagenode.md) §3.1). Where nodes carry no
topology label it leaves the field unset, which holds provisioning with a clear
reason when the cluster requires one
([`design-storagenode.md`](design-storagenode.md) §4.2) rather than guessing.

A reviewer filling it in by hand has a name to reach for: a node set is the
organizational grouping the document already names, so `rack-b` is both the set's
name and the domain its groups belong to in most deployments. Nothing copies one to
the other, because a node set is how a document is organized and a failure domain
is a power and cooling boundary, and the deployments where they diverge are the
ones that need the field.

### 8.3 The output is a draft, always

Discovery writes `spec.approved: false` and never anything else, including on a
re-run. A second discovery writes a second document rather than editing the
first, because the first may have been reviewed and edited, and overwriting a
reviewer's corrections with a fresh guess is the worst behavior available.

### 8.4 The first run raises itself

**An install that has nothing raises one `Discover` run by itself**, so that an
administrator finds a draft of what the fleet has rather than an empty namespace.
It is raised by a `Runnable` in the operator rather than by a reconciler, because
there is no object whose desired state it converges toward and the question has
one answer per installation. It is declined the moment anything already exists:
an `OperatorOps` of any kind, a `ClusterDeploymentConfig`, a `StorageCluster`, or
a fleet with no worker that holds storage without being asked to. The guard is
most of the behavior, because probing puts a Job on every worker, and against a
deployed fleet that cost falls on every worker of it once per operator upgrade.

**The run is named rather than generated**, so the create is idempotent on top of
that guard, and so an administrator who does not want it can say so by writing an
object under that name.

**It is the one write in the operator whose admission depends on the operator.**
An `OperatorOps` is validated by `voperatorops.simplyblock.io`, which this same
process serves, so the create races the webhook server the manager is still
starting and the API server answers `failed calling webhook ... connection
refused` until it is listening. The create therefore waits that window out rather
than attempting once: a `Runnable` that is not a loop turns a few seconds of
unavailability into an installation that never gets its draft, with nothing left
to raise it. Only an unreachable webhook is waited out, and a webhook that
answered and refused the spec has given an answer that repeating the write cannot
change.

---

## 9. Observability

Both kinds are new, so both tables are new infrastructure.

### 9.1 Kubernetes events

| Event                                                    | Type      | Reason                             | On                        |
|----------------------------------------------------------|-----------|------------------------------------|---------------------------|
| A draft names a worker that does not exist               | `Warning` | `WorkerNotFound`                   | `ClusterDeploymentConfig` |
| A draft's `minHugePagesSize` is not a size               | `Warning` | `InvalidHugePagesSize`             | `ClusterDeploymentConfig` |
| A draft names two workers with one first DNS label       | `Warning` | `WorkersShareAHostname`            | `ClusterDeploymentConfig` |
| A draft names a device no node advertises                | `Warning` | `DeviceNotFound`                   | `ClusterDeploymentConfig` |
| A draft's devices are not the class its cluster uses     | `Warning` | `DeviceClassMismatch`              | `ClusterDeploymentConfig` |
| A draft would map more than 256 failure domains          | `Warning` | `TooManyFailureDomains`            | `ClusterDeploymentConfig` |
| A draft's scheme is one the control plane refuses        | `Warning` | `StripeUnsupported`                | `ClusterDeploymentConfig` |
| A draft has fewer nodes than its scheme requires         | `Warning` | `StripeBelowMinimumNodes`          | `ClusterDeploymentConfig` |
| A draft's nodes sit on too few workers for its scheme    | `Warning` | `StripeBelowMinimumWorkers`        | `ClusterDeploymentConfig` |
| A draft's nodes hand over too few data devices           | `Warning` | `StripeBelowMinimumDevices`        | `ClusterDeploymentConfig` |
| A draft's groups declare too few failure domains         | `Warning` | `StripeBelowMinimumFailureDomains` | `ClusterDeploymentConfig` |
| A draft is valid and awaiting approval                   | `Normal`  | `AwaitingApproval`                 | `ClusterDeploymentConfig` |
| Expansion is held because the control plane is not ready | `Warning` | `ControlPlaneNotReady`             | `ClusterDeploymentConfig` |
| Expansion refused: the cluster already exists            | `Warning` | `ClusterExists`                    | `ClusterDeploymentConfig` |
| Expansion refused: `clusterRef` names no cluster         | `Warning` | `ClusterNotFound`                  | `ClusterDeploymentConfig` |
| Expansion created the cluster                            | `Normal`  | `ClusterCreated`                   | `ClusterDeploymentConfig` |
| Expansion created the nodes                              | `Normal`  | `NodesCreated`                     | `ClusterDeploymentConfig` |
| A node was created under a later name of its slot        | `Normal`  | `NodeNameTaken`                    | `ClusterDeploymentConfig` |
| A step's deadline expired                                | `Warning` | `StepDeadlineExceeded`             | `ClusterDeploymentConfig` |
| Discovery could not read a node's devices                | `Warning` | `DeviceInspectionFailed`           | `OperatorOps`             |
| Discovery wrote a config                                 | `Normal`  | `ConfigWritten`                    | `OperatorOps`             |
| The run is waiting for another to finish (§7)            | `Normal`  | `OperationQueued`                  | `OperatorOps`             |
| The run started                                          | `Normal`  | `OperationStarted`                 | `OperatorOps`             |
| The operation finished successfully                      | `Normal`  | `OperationSucceeded`               | `OperatorOps`             |
| The operation failed                                     | `Warning` | `OperationFailed`                  | `OperatorOps`             |
| The run was aborted and its unwind finished              | `Normal`  | `OperationAborted`                 | `OperatorOps`             |

**No event reports a rejected approval.** An admission rejection fails the
request, so what the administrator gets is the webhook's message on their own
terminal and there is no object to record it against. The signal for that path is
the metric below.

**`DeviceClassMismatch` is a draft-time reading of a rule admission also
enforces.** A growth document whose groups name block devices for an NVMe cluster
is rejected when somebody approves it (§5.1), and the event is what says so while
the document is still editable, in the same way `WorkerNotFound` does. Nothing
emits an event for a document that mixes the two classes within itself, because
CEL refuses to store one at all (§3.1).

**`AwaitingApproval` is the one that changes how the kind is used.** A valid
draft that nobody has approved looks identical to a controller that has not
noticed it, and the event is what distinguishes them. It is emitted once, on the
transition to a validated draft, not on every reconcile.

### 9.2 Prometheus metrics

| Metric                                                           | Labels                          | Description                                                                                                       |
|------------------------------------------------------------------|---------------------------------|-------------------------------------------------------------------------------------------------------------------|
| `simplyblock_clusterdeploymentconfig_phase_state`                | `namespace`, `name`, `phase`    | Gauge, 1 for the current phase, so a config stuck in `Draft` is visible                                           |
| `simplyblock_clusterdeploymentconfig_expansion_duration_seconds` | `namespace`                     | Histogram from approval to `Expanded`                                                                             |
| `simplyblock_clusterdeploymentconfig_nodes_created_total`        | `namespace`                     | Nodes an expansion created, which is the fleet's growth over time                                                 |
| `simplyblock_clusterdeploymentconfig_validation_failures_total`  | `namespace`, `reason`           | Draft validation failures by reason, which is what a reviewer keeps hitting                                       |
| `simplyblock_clusterdeploymentconfig_approval_rejections_total`  | `namespace`, `reason`           | Approving edits the webhook rejected, by reason, which is the gate catching a mistake before it becomes immutable |
| `simplyblock_operator_operations_total`                          | `namespace`, `action`, `result` | Operations reaching a terminal phase                                                                              |
| `simplyblock_operator_operation_duration_seconds`                | `namespace`, `action`           | Histogram of operation durations                                                                                  |
| `simplyblock_operator_discovery_workers_found_count`             | `namespace`                     | Gauge of workers the last discovery run found                                                                     |
| `simplyblock_operator_discovery_devices_found_count`             | `namespace`                     | Gauge of candidate devices it found                                                                               |

**`validation_failures_total` by reason is the one worth building first.** It is
the only signal that says whether the approval gate is working as review or as an
obstacle: a deployment where every draft fails on `DeviceNotFound` is a discovery
bug, not a careful reviewer.

**`approval_rejections_total` is the pair it should be read against.** The two
count the same mistakes at different moments, and a rejection that the draft
validation never reported first is a validation gap, since a reviewer should have
been told before the approval was written.

---

## 10. Testing Strategy

Scenarios live in
[`tests/test-plan-clusterdeploymentconfig.md`](../../tests/test-plan-clusterdeploymentconfig.md)
and only there.

Expansion is a pure function of a document plus the cluster's current state, so
most of it is unit-testable against a fake client: what a group of two workers on
a two-socket layout produces, that re-expansion creates nothing, that a config
naming an existing cluster without `clusterRef` is refused. The webhook of §5 is
a pure function too, of an admission request and a lister, so its decisions are
unit tests and only its wiring needs a cluster.

Immutability after approval and the asymmetry between a draft and an approving
edit both belong in `envtest`, because CEL and admission are enforced by the API
server and a fake client applies neither. That the permissive path really is
permissive matters as much as that the strict path is strict: a webhook that
rejected invalid drafts would break discovery and review together, and nothing
below the API server would notice.

The risk that unit tests do not reach is concentrated in discovery, which reads a
real Kubernetes cluster's nodes and a real control plane's inventory. Whether a
device is mounted, busy, or partitioned is the node's own answer and not a fake
client's (§8.2), and the list that survives those three checks is the input the
approval gate exists to correct.

---

## 11. What This Replaces

Nothing is migrated, because neither kind exists. What changes is which of the
existing paths remain.

| Today                                                                         | After                                                                                                                               |
|-------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------|
| Three custom resources are copied from the chart's sample and applied by hand | A config is expanded into a cluster and its nodes                                                                                   |
| `StorageNodeSet.spec.nodeConfigs[worker]`                                     | `spec.nodeSets[].groups[].devices` and the interfaces beside them                                                                   |
| `StorageNodeSet.spec.workerNodes`                                             | `spec.nodeSets[].groups[].workers`                                                                                                  |
| Set-wide sizing on `StorageCluster`                                           | `spec.cluster`, one value per deployment, two of the three stamped per node ([`design-storagenode.md`](design-storagenode.md) §3.1) |

**This is the last thing the `StorageNodeSet` retirement was waiting for.**
[`design-crd-model.md`](design-crd-model.md) §9.2 names three things the set
carried: the fleet template and `nodeConfigs`, which land in `spec.nodeSets[]`
here; the Kubernetes workload, which
[`design-storagenode.md`](design-storagenode.md) §5 moved to `StorageCluster`;
and `status.drainCoordination`, which the same document turned into a
`StorageNodeOps` action. With this document the retirement has no undesigned
piece left.

---

## 12. Open Questions

**Q1 is settled and its number is retired rather than reused**, since it is cited
from review history. §4.2 is where the answer went: the table below is what
`spec.environment` resolves to, and the expansion writes it onto
`StorageCluster.spec.storageNodes` rather than onto each node.

| Environment                 | Kubelet configuration | CPU topology | OpenShift |
|-----------------------------|-----------------------|--------------|-----------|
| `OpenShift`                 | Applied               | Read         | Yes       |
| `Vanilla`, `Rancher`, `K3s` | Applied               | Unset        | No        |
| `Talos`                     | Not applied           | Unset        | No        |
| `EKS`, `GKE`, `AKS`, `OKE`  | Not applied           | Unset        | No        |

`Talos` is the row the shorthand exists for: it has no writable kubelet
configuration and no package manager, so a node applies neither, and a deployment
onto it that had to discover that field by field would discover it by failing.
`OpenShift` states the kubelet flag rather than leaving it unset, because the
renderer reads an unset flag as skipping the configuration and every OpenShift
deployment this product has shipped configures it. `ubuntuHost` is not in the
table: it describes the worker's host OS rather than the distribution running on
it, so it is `spec.hostOS`'s to decide (§3.1), which a discovery run fills in
from what the probes read.

The managed services (`EKS`, `GKE`, `AKS`, and `OKE`) do not apply the kubelet
configuration because the provider owns it. The provider rebuilds the node image
and its kubelet configuration whenever it replaces a node, so an edit made by a
storage node is gone on the next node of the pool. The storage node also edits
`/var/lib/kubelet/config.yaml`, and the node images of EKS, GKE, and AKS keep
their kubelet configuration elsewhere, so the edit fails on the first node.

---

## Appendix A: `clusterdeploymentconfig_types.go`

The type as it is to be written. Everything the sections above show in Go is an
excerpt of this appendix, and this is the only place any type appears whole.

```go
// ClusterDeploymentConfigPhase is where the operator has got to with this
// document.
// +kubebuilder:validation:Enum=Draft;Expanding;Expanded;Failed
type ClusterDeploymentConfigPhase string

const (
	// ClusterDeploymentConfigPhaseDraft is an unapproved document. It is
	// validated on every reconcile and expanded on none.
	ClusterDeploymentConfigPhaseDraft ClusterDeploymentConfigPhase = "Draft"
	ClusterDeploymentConfigPhaseExpanding ClusterDeploymentConfigPhase = "Expanding"
	ClusterDeploymentConfigPhaseExpanded  ClusterDeploymentConfigPhase = "Expanded"
	ClusterDeploymentConfigPhaseFailed    ClusterDeploymentConfigPhase = "Failed"
)

// HostOSFamily is the packaging tradition a Linux distribution belongs to.
//
// It is the coarse half of what a host OS is, and the half most decisions are
// actually about: what differs between Ubuntu and Debian is rarely what a
// storage node needs, and what differs between Ubuntu and Rocky always is.
// There is no member for a host with no package manager: Talos and Flatcar are
// not a family with no name, they are machines where the question does not
// arise, and a document describing one leaves the family unstated.
//
// +kubebuilder:validation:Enum=Debian;RedHat;SUSE;Alpine;Arch
type HostOSFamily string

const (
	HostOSFamilyDebian HostOSFamily = "Debian"
	HostOSFamilyRedHat HostOSFamily = "RedHat"
	HostOSFamilySUSE   HostOSFamily = "SUSE"
	HostOSFamilyAlpine HostOSFamily = "Alpine"
	HostOSFamilyArch   HostOSFamily = "Arch"
)

// DistroUbuntu is the one distribution the expansion decides anything by.
//
// Ubuntu keeps the NVMe-oF modules in a package the base install does not
// carry, so a storage node on one installs linux-modules-extra for its kernel
// before it starts and a node on anything else does not. That is what
// StorageCluster.spec.storageNodes.ubuntuHost states, and stating it is the
// whole of what spec.hostOS.distro is spent on.
const DistroUbuntu = "ubuntu"

// HostOSSpec is the operating system a deployment's workers run.
//
// It is a fact about the machines rather than about Kubernetes, which is why it
// is stated here and not derived from spec.environment: a fleet on OpenShift
// runs Red Hat Enterprise Linux CoreOS, and a fleet on K3s runs whatever its
// administrator installed. A discovery run fills it in from what the probes
// read, and fills it in only when every worker agrees, so a document that
// states one is a document whose fleet is uniform.
type HostOSSpec struct {
	// Distro is the distribution's os-release ID, lowercase and verbatim:
	// `ubuntu`, `rocky`, `rhel`, `talos`. It is what the expansion reads.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._-]*$`
	Distro string `json:"distro,omitempty"`

	// Family is the packaging tradition Distro belongs to. A discovery run
	// concludes it from the distribution itself, or from the distributions its
	// os-release says it is built on, which is what places a derivative this
	// product has never heard of. It is left unstated for a host with no
	// package manager.
	// +optional
	Family HostOSFamily `json:"family,omitempty"`
}

// ClusterDeploymentConfigStep is one step of the expansion path.
// +kubebuilder:validation:Enum=Validating;CreatingCluster;AwaitingCluster;CreatingNodes;Activating
type ClusterDeploymentConfigStep string

const (
	ClusterDeploymentConfigStepValidating      ClusterDeploymentConfigStep = "Validating"
	ClusterDeploymentConfigStepCreatingCluster ClusterDeploymentConfigStep = "CreatingCluster"
	ClusterDeploymentConfigStepAwaitingCluster ClusterDeploymentConfigStep = "AwaitingCluster"
	ClusterDeploymentConfigStepCreatingNodes   ClusterDeploymentConfigStep = "CreatingNodes"

	// ClusterDeploymentConfigStepActivating waits for the nodes this document
	// created and then asks for the cluster to be activated.
	//
	// The document knows how many nodes it made, so it knows when the deployment
	// it describes is whole. Stopping at "the objects exist" would leave a
	// cluster that serves nothing behind a document reporting Expanded, with
	// nothing saying that one more thing is required of anybody.
	ClusterDeploymentConfigStepActivating ClusterDeploymentConfigStep = "Activating"
)

// KubernetesEnvironment is the distribution a deployment targets. The values are
// the distributions' own names, which is the exception design-crd-model.md §7.8
// carries for a word this group did not invent.
// +kubebuilder:validation:Enum=Vanilla;OpenShift;Rancher;K3s;Talos;EKS;GKE;AKS;OKE
type KubernetesEnvironment string

// ClusterPortsSpec is where a cluster's storage nodes listen.
//
// The three are one block here and three fields on the StorageCluster, which is
// the one place the document deliberately does not mirror the cluster's shape.
// They are the same decision taken once — which ports this deployment's nodes
// bind — and a reviewer reads them together or not at all, where the cluster
// carries them flat because that is what shipped.
//
// Every member is immutable on the cluster: a node binds its ports when it
// starts and the control plane hands them out from the bases it was given at
// cluster create, so the document is the only place any of them can be stated.
//
// Each carries the control plane's own default, so a document that names the
// block shows a reviewer the three numbers a cluster will actually run with
// rather than three blanks they would have to know the backend to fill in.
type ClusterPortsSpec struct {
	// NVMf is the base of the NVMe-oF port range every node binds. It expands
	// into StorageCluster.spec.nvmfBasePort.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=4420
	// +optional
	NVMf *int32 `json:"nvmf,omitempty"`

	// Rpc is the base of the RPC port range every node binds. It expands into
	// StorageCluster.spec.rpcBasePort.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	Rpc *int32 `json:"rpc,omitempty"`

	// NodeAgent is the port each node's agent API listens on. It expands into
	// StorageCluster.spec.snodeApiPort, and it is named for the component
	// rather than for that field: the agent is what spec.images.nodeAgent pins
	// and what the storage-node DaemonSet runs.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=50001
	// +optional
	NodeAgent *int32 `json:"nodeAgent,omitempty"`
}

// DeviceSelection is the explicit list of storage devices a group's workers hand
// to simplyblock. It carries no filter of any kind: a document whose meaning
// depends on what the hardware turns out to be is not a document a reviewer can
// approve, so filtering happens in the discovery run that produces the list and
// what lands here is the result. It expands to the matching fields of
// StorageNode.spec.config, which carry the same meanings.
//
// One member and not both. A cluster is built out of one class of backend
// storage, so a group hands over NVMe devices or logical block devices, and the
// rule below is the half of that a single group can be checked against. That
// every group of the document agrees is the spec's rule.
//
// +kubebuilder:validation:XValidation:rule="has(self.nvme) != has(self.block)",message="a device selection names NVMe addresses or block devices, not both"
type DeviceSelection struct {
	// Nvme names NVMe devices by PCI address ("0000:5e:00.0").
	// +kubebuilder:validation:items:Pattern=`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]$`
	// +listType=set
	// +optional
	Nvme []string `json:"nvme,omitempty"`

	// Block names logical block devices by path ("/dev/sdb"). It expands into the
	// same config.deviceNames as Nvme, which takes a PCI address and a device
	// path in one list. It is the alternative to Nvme rather than a companion of
	// it: the two classes are not mixed within a cluster.
	// +kubebuilder:validation:items:Pattern=`^/dev/[a-zA-Z0-9._/-]+$`
	// +listType=set
	// +optional
	Block []string `json:"block,omitempty"`
}

// NetworkAttachmentSelection names the Multus NetworkAttachmentDefinitions a
// storage node is attached through instead of the host's network. The names
// are definitions in the namespace the storage nodes run in. With Data left
// out, data traffic flows through the management attachment.
type NetworkAttachmentSelection struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:Required
	Management string `json:"management"`

	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	Data string `json:"data,omitempty"`
}

// NodeGroup is a set of workers that share one configuration, which is what
// makes ten identical machines one entry rather than ten.
//
// +kubebuilder:validation:XValidation:rule="!has(self.networkAttachment) || (!has(self.mgmtInterface) && !has(self.dataInterfaces))",message="a group names its network interfaces or its network attachments, not both"
type NodeGroup struct {
	// Name identifies the group within its node set, for a reader and for the
	// events a validation failure emits.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Workers are the Kubernetes worker hostnames in this group.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=200
	// +listType=set
	// +kubebuilder:validation:Required
	Workers []string `json:"workers"`

	// MgmtInterface is the management network interface the storage nodes bind.
	// +optional
	MgmtInterface string `json:"mgmtInterface,omitempty"`

	// DataInterfaces are the data-plane network interfaces.
	// +optional
	DataInterfaces []string `json:"dataInterfaces,omitempty"`

	// NetworkAttachment attaches the storage nodes through Multus
	// NetworkAttachmentDefinitions instead of host networking. A group names
	// this or its interfaces, and every group of a document uses the same
	// networking.
	// +optional
	NetworkAttachment *NetworkAttachmentSelection `json:"networkAttachment,omitempty"`

	// Devices selects the storage devices every worker in the group uses.
	// +optional
	Devices *DeviceSelection `json:"devices,omitempty"`

	// FailureDomain is the label of the fault group every worker in this group
	// belongs to ("rack-b"), which is usually the name of the rack, zone, or
	// power feed they share. Discovery seeds it from topology.kubernetes.io/zone
	// and leaves it unset where the Kubernetes API carries no topology, which
	// holds provisioning with a clear reason rather than guessing. It expands
	// into StorageNode.spec.config.failureDomain, whose shape it shares.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([-_.a-zA-Z0-9]*[a-zA-Z0-9])?$`
	// +optional
	FailureDomain string `json:"failureDomain,omitempty"`

	// SpdkSystemMemory is the memory the control plane starts SPDK with on these
	// nodes.
	//
	// Deprecated: the control plane sizes SPDK's memory itself; removed in the
	// next release. It still reaches every node of the group.
	// +kubebuilder:validation:Pattern=`^[0-9]+(G|GI|GB|GiB|M|MI|MB|MiB|g|gi|gb|gib|m|mi|mb|mib)?$`
	// +optional
	SpdkSystemMemory string `json:"spdkSystemMemory,omitempty"`

	// ReservedSystemCPU is the CPU set held back from SPDK for the system on
	// these nodes, as a core list such as 0,1 or 0-3.
	//
	// It is a group's rather than the cluster's because it names core ids, and a
	// group is what a document calls the workers that share their hardware: 0,1
	// on a sixteen-core worker and 0,1 on a ninety-six-core worker are different
	// fractions of the machine. It expands into
	// StorageNode.spec.config.reservedSystemCPU, whose shape it shares, and a
	// group that states none leaves the cluster's fleet-wide value to decide.
	//
	// On OpenShift it reaches the kubelet through a KubeletConfig for the
	// machine config pool, which is the cluster's, so groups that disagree there
	// are writing over one another's pool configuration.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$`
	// +optional
	ReservedSystemCPU string `json:"reservedSystemCPU,omitempty"`

	// JournalManager tunes the journal managers on these nodes.
	// +optional
	JournalManager *JournalManagerSpec `json:"journalManager,omitempty"`
}

// NodeSet is the organizational grouping of a deployment, usually a rack: the
// workers a document adds or grows together. It carries no sizing, because sizing
// is uniform across a cluster and is stated once in ClusterTemplate.
type NodeSet struct {
	// Name is the node set's name. It is copied to StorageNode.spec.nodeSet, so
	// that a node can be traced back to the part of the document that produced
	// it.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Groups are the sets of workers sharing one configuration.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:Required
	Groups []NodeGroup `json:"groups"`
}

// ClusterTemplate is the StorageCluster the expansion creates, where it creates
// one. It carries the layout fields a cluster cannot change later, so that a
// reviewer sees them before the cluster exists rather than after.
type ClusterTemplate struct {
	// Name is the StorageCluster's name.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// MaxSubsystemCount is the maximum number of NVMe-oF subsystems each storage
	// node of this cluster serves. Required, because the StorageCluster's own
	// field is, and no StorageNode carries a copy of it (§3.1).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=75
	MaxSubsystemCount *int32 `json:"maxSubsystemCount"`

	// VCPUCount is the number of vCPUs allocated to SPDK on each worker of this
	// cluster, divided across its sockets and then between the storage nodes on
	// each socket. It is stated here and nowhere below, because the control
	// plane assumes it uniform across a cluster's nodes; CreatingNodes copies it
	// into every StorageNode.spec.config.sizing it writes. Required, because the
	// StorageCluster's own field is, and with the same floor.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=4
	VCPUCount *int32 `json:"vcpuCount"`

	// MinHugePagesSize is the smallest huge-page allocation each storage node of
	// this cluster makes ("100G", "1T"; a bare number is gigabytes). Like
	// VCPUCount it is the cluster's and is copied onto every node the expansion
	// writes. Omitted, each node uses the computed minimum.
	// +optional
	MinHugePagesSize string `json:"minHugePagesSize,omitempty"`

	// EnableDriveFormat formats every device the document names before a storage
	// node takes it, which is how a drive carrying anything already is made
	// usable.
	//
	// It says what is wanted rather than how, because the how differs by device
	// class: an NVMe device is formatted to a 4K block size, and a logical block
	// device has its signatures wiped. One field covers both, so a document does
	// not have to know which class the expansion will resolve it to.
	//
	// It is on the document rather than defaulted further down because it is
	// destructive and the document is what somebody approves. A reviewer reading
	// a draft has to see that the drives it lists will be formatted, and be able
	// to strike it before approving; the cluster's own field is immutable once
	// the cluster exists, so a default nobody saw could not be undone either.
	// +optional
	EnableDriveFormat *bool `json:"enableDriveFormat,omitempty"`

	// EnableJournalDevice dedicates the smallest NVMe device on each of this
	// deployment's workers to the journal manager, instead of carving a journal
	// partition out of every device.
	//
	// It is here rather than on a node set because it is immutable on the cluster
	// it lands on, for the reason SocketsToUse is: the on-disk layout a fleet was
	// built with is not one a later document can vary. It also costs a drive of
	// capacity per node, which is a trade a reviewer approves rather than one a
	// default makes for them.
	// +optional
	EnableJournalDevice *bool `json:"enableJournalDevice,omitempty"`

	// SocketsToUse restricts the deployment to selected NUMA sockets, and empty
	// means socket 0 alone. With NodesPerSocket it decides how many storage nodes
	// each worker runs, so a group of two workers on a two-socket layout expands
	// to four nodes.
	//
	// It is here rather than on a node set because it is immutable on the cluster
	// it lands on: the layout a fleet was built with is not one a later document
	// can vary, and a reviewer should see it before the cluster exists.
	// +kubebuilder:validation:items:MaxLength=16
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	// +optional
	SocketsToUse []string `json:"socketsToUse,omitempty"`

	// NodesPerSocket is how many storage nodes run per NUMA socket. See
	// SocketsToUse, which it multiplies.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	// +optional
	NodesPerSocket *int32 `json:"nodesPerSocket,omitempty"`

	// ContainerResources sizes the storage-node container, and expands into the
	// cluster's own spec.storageNodes.containerResources.
	//
	// The container it sizes is the node's management API rather than SPDK,
	// which runs in a pod of its own: what outgrows the default is a node
	// answering for many subsystems, not a node moving more data. It is on the
	// document because a deployment is where a fleet's sizing is decided, and
	// a cluster written from a document that could not say so had to be edited
	// afterward on a field the document owns everywhere else.
	//
	// Stating either half replaces both. The defaults apply to a cluster that
	// states neither requests nor limits, so a document stating requests alone
	// produces a container with no limits rather than one with the default
	// limits, and a memory limit is what has the kubelet evict a leaking agent
	// rather than losing the worker.
	//
	// It is a pointer because a resource block is a struct, and a struct with
	// omitempty is serialized whether or not anything is in it: as a value,
	// every document a discovery run writes would carry an empty
	// containerResources that says nothing and that a reviewer has to decide
	// about.
	// +optional
	ContainerResources *corev1.ResourceRequirements `json:"containerResources,omitempty"`

	// InitContainerResources sizes both of the storage node's init containers,
	// and expands into the cluster's own spec.storageNodes.initContainerResources.
	//
	// They are sized apart from the container because they do a different job
	// and are gone before it starts: one writes the node's env file and the
	// other runs node_configure.py once, so what they need is a short burst
	// rather than the footprint of a process that runs for the node's life.
	//
	// Stating either half replaces both, as with containerResources, and it is
	// a pointer for the same reason.
	// +optional
	InitContainerResources *corev1.ResourceRequirements `json:"initContainerResources,omitempty"`

	// Tolerations are what the storage-node pods tolerate, and they expand into
	// the cluster's own spec.storageNodes.tolerations.
	//
	// A fleet that dedicates machines to storage taints them, which is what
	// keeps everything else off. The DaemonSet that lands on those machines has
	// to tolerate the taint or it schedules nowhere, and a document that could
	// not say so described a deployment that does not start: the correction was
	// an edit to the cluster the document had just created, on a field the
	// document owns everywhere else.
	//
	// A growth document states none. It names a cluster rather than describing
	// one, and that cluster already carries what its storage nodes tolerate.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// NodeProvisioningBudget is how many workers the expansion may have in the
	// node-add process at once. It expands into the cluster's own
	// spec.storageNodes.nodeProvisioningBudget, whose meaning it shares: the cap
	// is counted by distinct worker, so a two-socket host spends one of the
	// budget, and a worker hosting a FoundationDB pod is sequential whatever the
	// budget says.
	//
	// It is on the document because a document is what states the size of a
	// deployment, and a deployment of thirty workers added one at a time is the
	// difference between an afternoon and a week. Omitted, the cluster's default
	// of one applies, which is the serial behavior.
	// +kubebuilder:validation:Minimum=1
	// +optional
	NodeProvisioningBudget *int32 `json:"nodeProvisioningBudget,omitempty"`

	// Stripe is the erasure-coding layout.
	// +optional
	Stripe *StripeSpec `json:"stripe,omitempty"`

	// RaidDevices declares every data device protected below simplyblock (a
	// hardware RAID LUN, or an md or dm RAID array), which lowers the cluster's
	// data-device floor from dataChunks+2*parityChunks to dataChunks+parityChunks.
	// Carried to the cluster's spec.raidDevices, which is immutable.
	// +optional
	RaidDevices *bool `json:"raidDevices,omitempty"`

	// FabricType is the storage fabric.
	// +optional
	FabricType string `json:"fabricType,omitempty"`

	// OpenShift is what this deployment states because it runs on OpenShift. It
	// expands into StorageCluster.spec.storageNodes.openshift, whose shape it
	// shares, and it is read only for a document whose environment is
	// OpenShift: the environment is what says which distribution this is, and
	// the block is what that distribution needs said beyond it.
	// +optional
	OpenShift *OpenShiftSpec `json:"openshift,omitempty"`

	// Ports are where this cluster's storage nodes listen. Unstated, and for
	// each member left unstated, the cluster's own defaults decide.
	// +optional
	Ports *ClusterPortsSpec `json:"ports,omitempty"`

	// EnableFailureDomains opts the cluster into failure-domain mode, in which
	// every group must label the fault group its workers belong to.
	// +optional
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
	//
	// It is on the document because it is immutable on the cluster: the control
	// plane takes it at cluster create and never re-applies it, so this is the
	// only moment it can be set at all.
	// +optional
	EnableNodeAffinity *bool `json:"enableNodeAffinity,omitempty"`

	// EnableChecksumValidation turns on inline CRC validation of every I/O, for
	// silent-data-error protection.
	//
	// It is on the document because it is immutable on the cluster it lands on:
	// the backend bakes the checksum method into each device when the cluster is
	// created and never re-applies it, so a cluster created without this is one
	// nobody can turn it on for. A deployment that wants its data checked has to
	// say so here or not at all.
	// +optional
	EnableChecksumValidation *bool `json:"enableChecksumValidation,omitempty"`

	// EnableAtomicity4K enforces 4K write atomicity on every device this
	// deployment names, which is what lets checksum validation run on devices
	// whose logical block size is under the data plane's 4K minimum.
	//
	// It is the route to checked I/O on a device that cannot be reformatted: a
	// logical block device's block size is fixed by the drive, and some NVMe
	// devices offer no 4K format either. Where a device can be reformatted,
	// EnableDriveFormat is the other route and this is unnecessary.
	//
	// It is an enforcement because the question is often unanswerable. A SATA
	// drive presenting 512-byte logical blocks over a 4K physical sector reports
	// 512 and nothing more, and a kernel older than 6.11 publishes no atomic
	// write attributes at all. Where a device does answer, the storage node's
	// report carries it, and a reviewer approves this against that rather than
	// against a vendor's datasheet -- because enforcing a guarantee the hardware
	// does not keep is how a torn write becomes a checksum that silently
	// disagrees with it.
	//
	// It means nothing unless EnableChecksumValidation is set, which is the
	// cluster's own rule and is left to the cluster to enforce.
	// +optional
	EnableAtomicity4K *bool `json:"enableAtomicity4K,omitempty"`


	// Backup is where this cluster's backups live, and it expands into
	// StorageCluster.spec.backup unchanged.
	//
	// It is here for the reason KMS is: the expansion creates the cluster and
	// its own reconciler reads it back on the next pass, so a store stated on
	// the document is present at the cluster's creation rather than patched in
	// afterward by whoever remembers. Unlike most of what this template
	// carries, the field it fills is mutable, so a document that states none
	// costs nothing permanent — a cluster can be given a store whenever there
	// is one to give.
	//
	// The Secret it names is not resolved at admission. It is a core object a
	// deployment legitimately creates alongside the document or after it, and
	// the cluster's own creation is where its absence is reported.
	// +optional
	Backup *BackupStoreSpec `json:"backup,omitempty"`

	// KMS selects where the cluster stores volume encryption keys. It is here
	// rather than left to be set on the StorageCluster afterward because the
	// expansion's own reconciler reads it back off that object on the very next
	// pass, before anything external could patch it in; stating it on the
	// document is what makes it present at the cluster's creation rather than a
	// race with one.
	// +optional
	KMS *KMSSpec `json:"kms,omitempty"`
}

// ClusterDeploymentConfigSpec is a whole simplyblock deployment as one
// reviewable document.
//
// The third rule is the device class one. A document describes one cluster and a
// cluster is built out of one class of backend storage, so every group of every
// node set names the same member of its DeviceSelection. The expansion reads the
// class off them and stamps it onto the cluster it creates, which is why the
// document carries no field for it.
// +kubebuilder:validation:XValidation:rule="!oldSelf.approved || self == oldSelf",message="an approved deployment config is immutable"
// +kubebuilder:validation:XValidation:rule="!oldSelf.approved || self.approved",message="approval cannot be withdrawn"
// +kubebuilder:validation:XValidation:rule="self.nodeSets.all(s, s.groups.all(g, !has(g.devices) || !has(g.devices.block))) || self.nodeSets.all(s, s.groups.all(g, !has(g.devices) || !has(g.devices.nvme)))",message="every group must name the same device class: all nvme or all block"
// +kubebuilder:validation:XValidation:rule="self.nodeSets.all(s, s.groups.all(g, has(g.networkAttachment))) || self.nodeSets.all(s, s.groups.all(g, !has(g.networkAttachment)))",message="every group must use the same networking: all host networking or all network attachments"
// +kubebuilder:validation:XValidation:rule="!has(self.cluster) || !has(self.cluster.openshift) || (has(self.environment) && self.environment == 'OpenShift')",message="spec.cluster.openshift is what a deployment onto OpenShift states, so spec.environment has to be OpenShift"
type ClusterDeploymentConfigSpec struct {
	// Approved is the review gate. A document is expanded only once it is set,
	// and is validated but otherwise inert before that, which is what makes
	// reviewing a wrong document safe.
	// +optional
	Approved bool `json:"approved,omitempty"`

	// Environment is the Kubernetes distribution this deployment targets. It is a
	// shorthand the expansion spends: it sets enableKubeletConfiguration,
	// enableCpuTopology, and the openshift block on the cluster the document
	// produces, after which nothing reads it again. The worker's host OS is not
	// among them and is stated in hostOS, because a distribution decides what
	// Kubernetes does to a machine and not which packages the machine has.
	// +optional
	Environment KubernetesEnvironment `json:"environment,omitempty"`

	// HostOS is the operating system the workers run, which decides what the
	// host itself offers rather than what Kubernetes does to it. The expansion
	// spends the distro on StorageCluster.spec.storageNodes.ubuntuHost and
	// carries the family for the reviewer reading the document.
	// +optional
	HostOS *HostOSSpec `json:"hostOS,omitempty"`

	// ClusterRef names an existing StorageCluster this document adds nodes to.
	// Absent means the document creates the cluster in Cluster. Setting it to a
	// cluster that does not exist, or leaving it absent when one already does,
	// is refused rather than reconciled (§6).
	// +optional
	ClusterRef string `json:"clusterRef,omitempty"`

	// Cluster is the StorageCluster to create. Ignored when ClusterRef is set.
	// +optional
	Cluster *ClusterTemplate `json:"cluster,omitempty"`

	// Images are the container images this deployment pins. Unstated, each field
	// the expansion would write keeps its own default.
	// +optional
	Images *DeploymentImages `json:"images,omitempty"`

	// NodeSets are the nodes the deployment is made of.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:Required
	NodeSets []NodeSet `json:"nodeSets"`
}

// ImageSpec is one container image and when to pull it, which is the pair every
// image in this product is stated as. Both members are optional so that each can
// be stated without the other.
type ImageSpec struct {
	// Image is the repository and tag, optionally digest-pinned. An empty value
	// is not written downstream, so the field it would fill keeps its own
	// default rather than being overridden with nothing.
	// +optional
	Image crdtypes.ImageReference `json:"image,omitempty"`

	// ImagePullPolicy is when that image is pulled, and defaults to Always
	// because every image this product ships by default is a moving tag.
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	// +kubebuilder:default=Always
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
}

// DeploymentImages is every image a deployment pins, in one block. All three run
// on a storage node. The expansion spends them on two objects: the node agent is
// the cluster's workload, and the two SPDK slots are every node's own config.
type DeploymentImages struct {
	// NodeAgent is the image the storage-node DaemonSet runs, written to
	// StorageCluster.spec.storageNodes and ignored when ClusterRef names an
	// existing cluster.
	// +optional
	NodeAgent *ImageSpec `json:"nodeAgent,omitempty"`

	// SPDK is the SPDK image, written onto every StorageNode.spec.config the
	// expansion creates.
	// +optional
	SPDK *ImageSpec `json:"spdk,omitempty"`

	// SPDKProxy is the SPDK proxy image, written per node for the reason SPDK is.
	// +optional
	SPDKProxy *ImageSpec `json:"spdkProxy,omitempty"`
}

// ClusterDeploymentConfigStatus is the observed state of the document.
type ClusterDeploymentConfigStatus struct {
	// Phase is the operator's own view of the document.
	// +optional
	Phase ClusterDeploymentConfigPhase `json:"phase,omitempty"`

	// Step is the position of the expansion machine within Expanding.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['Validating','CreatingCluster','AwaitingCluster','CreatingNodes','Activating']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// ClusterRef names the StorageCluster the expansion produced or added to. It
	// is a record rather than a dependency: nothing resolves it after expansion,
	// which is what makes the document safe to delete.
	// +optional
	ClusterRef string `json:"clusterRef,omitempty"`

	// NodeRefs names the StorageNode objects the expansion created, for the same
	// reason.
	// +optional
	// +listType=set
	NodeRefs []string `json:"nodeRefs,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the document moves, and never a log. On a Draft it is what validation
	// found, which is what a reviewer reads before approving.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ExpansionStartedAt is when the expansion machine was born, which is the
	// first reconcile after the document was approved. A document may sit as a
	// draft for as long as a review takes, so this is not creationTimestamp and
	// the difference is the whole point: how long a deployment takes is measured
	// from the moment somebody said yes.
	//
	// It is the start of §9.2's expansion_duration_seconds. A histogram needs an
	// instant that survives the operator restarting mid-expansion, which nothing
	// in memory and no step deadline supplies.
	// +optional
	ExpansionStartedAt *metav1.Time `json:"expansionStartedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=cdc
// +kubebuilder:printcolumn:name="Approved",type=boolean,JSONPath=".spec.approved"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=".status.clusterRef"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// ClusterDeploymentConfig is a whole simplyblock deployment written down as one
// reviewable document: the environment, the cluster, and the node sets with
// their workers, interfaces, and devices. An administrator reviews it, approves
// it, and the operator expands it into a StorageCluster and its StorageNodes.
//
// It is ephemeral. Everything the expansion produces is self-describing, so the
// document can be edited or deleted once it has been expanded, and nothing reads
// it afterward.
type ClusterDeploymentConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterDeploymentConfigSpec   `json:"spec,omitempty"`
	Status ClusterDeploymentConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClusterDeploymentConfigList contains a list of ClusterDeploymentConfig.
type ClusterDeploymentConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterDeploymentConfig `json:"items"`
}
```

---

## Appendix B: `operatorops_types.go`

```go
// OperatorOpsAction is the operation an OperatorOps performs.
// +kubebuilder:validation:Enum=Discover
type OperatorOpsAction string

const (
	OperatorOpsActionDiscover OperatorOpsAction = "Discover"
)

// OperatorOpsPhase is the operation's own progress.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed;Aborted
type OperatorOpsPhase string

const (
	OperatorOpsPhasePending   OperatorOpsPhase = "Pending"
	OperatorOpsPhaseRunning   OperatorOpsPhase = "Running"
	OperatorOpsPhaseSucceeded OperatorOpsPhase = "Succeeded"
	OperatorOpsPhaseFailed    OperatorOpsPhase = "Failed"
	OperatorOpsPhaseAborted   OperatorOpsPhase = "Aborted"
)

// OperatorOpsStep is one step of a running operator operation. Which steps
// belong to which action is declared by that action's graph rather than by this
// type, which is why the enum stays flat as actions are added.
// +kubebuilder:validation:Enum=Inspecting;Probing;Writing
type OperatorOpsStep string

const (
	// Discover.
	OperatorOpsStepInspecting OperatorOpsStep = "Inspecting"
	OperatorOpsStepProbing    OperatorOpsStep = "Probing"
	OperatorOpsStepWriting    OperatorOpsStep = "Writing"
)

// DeviceFilter narrows what a discovery run reports as a candidate device. It is
// an input to discovery and never appears in the document discovery writes: a
// ClusterDeploymentConfig carries the explicit list the filter produced, not the
// rule that produced it.
//
// Every member narrows the devices of the class a run scans. Choosing that
// class, choosing between whole disks and partitions, and waiving an
// availability condition are not members. They are statements about the run:
// spec.discover.enableLogicalBlockDevices decides which kind of cluster the
// draft describes, spec.discover.blockDeviceUnit decides what a logical block
// device run hands over, and spec.discover.enablePartitionedDevices widens what
// is reported. The filters come in two sets, one per class, and the rules on
// DiscoverSpec reject the set belonging to the class the run is not scanning.
type DeviceFilter struct {
	// PcieAllowList restricts candidates to these PCI addresses. This and the two
	// PCI filters below narrow the NVMe class alone, because a logical block
	// device has no PCI address to match, so setting any of them on a run that
	// scans the block class is rejected by the rule on this type.
	// +listType=set
	// +optional
	PcieAllowList []string `json:"pcieAllowList,omitempty"`

	// PcieDenyList excludes these PCI addresses. On a fleet that is uniform
	// about which slot holds the boot device, this is what keeps that device out
	// of every group of every draft.
	// +listType=set
	// +optional
	PcieDenyList []string `json:"pcieDenyList,omitempty"`

	// PcieModel restricts candidates to devices whose PCI model string matches.
	// +optional
	PcieModel string `json:"pcieModel,omitempty"`

	// BlockAllowList restricts candidates to these device paths ("/dev/sdb").
	// This and BlockDenyList are the block class's half of the filter, and they
	// require EnableLogicalBlockDevices for the same reason the PCI filters
	// forbid it.
	// +kubebuilder:validation:items:Pattern=`^/dev/[a-zA-Z0-9._/-]+$`
	// +listType=set
	// +optional
	BlockAllowList []string `json:"blockAllowList,omitempty"`

	// BlockDenyList excludes these device paths. On a fleet that boots from
	// /dev/sda, this is the one entry that keeps the root disk out of every group
	// of every draft.
	// +kubebuilder:validation:items:Pattern=`^/dev/[a-zA-Z0-9._/-]+$`
	// +listType=set
	// +optional
	BlockDenyList []string `json:"blockDenyList,omitempty"`

	// DriveSizeRange restricts candidates by size ("100G-2T"). Unlike the
	// per-class filters, it applies to whichever class the run is scanning.
	// +optional
	DriveSizeRange string `json:"driveSizeRange,omitempty"`
}

// BlockDeviceUnit is what a logical block device run hands to a cluster: whole
// disks or partitions. A cluster is built from one of the two and never both.
// +kubebuilder:validation:Enum=Disks;Partitions
type BlockDeviceUnit string

const (
	// BlockDeviceUnitDisks proposes whole disks and no partition. It is what
	// an unset spec.discover.blockDeviceUnit means.
	BlockDeviceUnitDisks BlockDeviceUnit = "Disks"

	// BlockDeviceUnitPartitions proposes partitions, one of each disk, and no
	// whole disk except the one a dedicated journal device needs.
	BlockDeviceUnitPartitions BlockDeviceUnit = "Partitions"
)

// DiscoverSpec parameterizes the Discover action.
//
// The device filters come in two sets, one per device class, and a run scans
// one class. The two class rules reject the set belonging to the class this run
// is not scanning, because a filter that will never be applied is one an
// administrator reads as having narrowed a draft that was never narrowed.
// +kubebuilder:validation:XValidation:rule="!(has(self.enableLogicalBlockDevices) && self.enableLogicalBlockDevices) || !has(self.deviceFilter) || !(has(self.deviceFilter.pcieAllowList) || has(self.deviceFilter.pcieDenyList) || has(self.deviceFilter.pcieModel))",message="the PCI filters select NVMe devices and cannot be combined with enableLogicalBlockDevices; use blockAllowList and blockDenyList"
// +kubebuilder:validation:XValidation:rule="(has(self.enableLogicalBlockDevices) && self.enableLogicalBlockDevices) || !has(self.deviceFilter) || !(has(self.deviceFilter.blockAllowList) || has(self.deviceFilter.blockDenyList))",message="blockAllowList and blockDenyList select logical block devices and require enableLogicalBlockDevices"
// +kubebuilder:validation:XValidation:rule="!has(self.blockDeviceUnit) || (has(self.enableLogicalBlockDevices) && self.enableLogicalBlockDevices)",message="blockDeviceUnit chooses between whole disks and partitions of logical block devices and requires enableLogicalBlockDevices; remove it from an NVMe run, where enablePartitionedDevices is what takes a disk that carries a stale partition table"
type DiscoverSpec struct {
	// ConfigName is the ClusterDeploymentConfig to write. Absent generates one
	// from the run's timestamp, so that a second discovery never overwrites the
	// first, which may have been reviewed and corrected.
	// +optional
	ConfigName string `json:"configName,omitempty"`

	// NodeSelector restricts which workers are inspected. Empty inspects every
	// schedulable worker.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations are what the probe pods tolerate, and what the draft states
	// for the storage nodes it proposes.
	//
	// A worker carrying a NoSchedule or NoExecute taint that none of these
	// tolerates is not inspected, and its WorkerDeclined event names that taint.
	// A probe is pinned to its worker with spec.nodeName, so only a NoExecute
	// taint would stop the probe itself, but the storage-node DaemonSet is
	// scheduled and lands on neither, so both effects decline the worker. A
	// fleet that dedicates machines to storage taints them, so a run against one
	// that tolerates nothing inspects nothing. PreferNoSchedule is ignored.
	//
	// Two kinds of taint are handled without an entry here. A run that includes
	// control-plane nodes tolerates the control-plane taint on them, and the
	// draft states that toleration for the ones it includes. A taint Kubernetes
	// sets for a node condition, such as node.kubernetes.io/not-ready or
	// node.kubernetes.io/memory-pressure, declines the worker until it clears,
	// and tolerating one here would copy it onto every storage node.
	//
	// They reach the draft as well, because the taints a run was allowed to
	// probe through are the taints the cluster it proposes has to live with.
	// Stating them in one place is what keeps a reviewer from approving a
	// document whose DaemonSet schedules nowhere.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// EnableControlPlaneNodes lets the run consider machines that run the API
	// server and etcd.
	//
	// It is off by default because a storage node is a data path, and putting one
	// on an etcd host is a placement almost nobody intends. The approval gate is a
	// poor place to catch it: a fifty-worker draft is not a document anybody reads
	// closely enough to spot three control-plane nodes in it. A combined three-node
	// or single-node deployment is the case that wants it, and those are set up
	// deliberately.
	//
	// Including them tolerates the taint that marks them,
	// node-role.kubernetes.io/control-plane or the older
	// node-role.kubernetes.io/master, on control-plane nodes only, and the
	// draft adds that toleration for the ones it includes. Any other taint on
	// them still needs an entry in Tolerations.
	//
	// There is no field beside it for infrastructure nodes, because those are used
	// without asking: an OpenShift infra node is the tier a cluster's own
	// infrastructure runs on, and simplyblock storage is infrastructure. A fleet
	// with disks in its infra nodes meant those disks to be the storage, so a draft
	// proposes them ahead of the workers rather than leaving them out.
	// +optional
	EnableControlPlaneNodes *bool `json:"enableControlPlaneNodes,omitempty"`

	// EnableLogicalBlockDevices scans a worker's available logical block devices
	// instead of its available NVMe devices. It selects the class rather than
	// adding one, because the draft a run writes describes one cluster and a
	// cluster is built out of one class. Unset scans NVMe, so that upgrading to
	// 26.4 does not change what a discovery run reports.
	//
	// It is a statement about the run rather than a member of DeviceFilter,
	// because it does not narrow the devices reported: it decides which class of
	// them is looked at, which filters in DeviceFilter apply, and what
	// EnableJournalDevice resolves, since the two classes lay out a journal
	// differently.
	// +optional
	EnableLogicalBlockDevices *bool `json:"enableLogicalBlockDevices,omitempty"`

	// BlockDeviceUnit chooses what a logical block device run proposes: whole
	// disks or partitions. Unset means Disks. It is valid only together with
	// EnableLogicalBlockDevices, because an NVMe device is always taken whole.
	//
	// Disks proposes whole disks and no partition. A disk carrying a partition
	// table is refused, with two exceptions. A disk whose every partition is
	// what a previous simplyblock deployment left is taken whole again. With
	// EnablePartitionedDevices, a disk whose only refusal is its table is taken
	// whole as well.
	//
	// Partitions proposes partitions and no whole disk: of each disk the largest
	// usable partition. A run that also sets EnableJournalDevice to true keeps one
	// whole disk per worker beside the partitions, for the journal.
	// EnablePartitionedDevices has no effect in this mode.
	// +optional
	BlockDeviceUnit BlockDeviceUnit `json:"blockDeviceUnit,omitempty"`

	// EnablePartitionedDevices reports a disk that carries a partition table
	// alongside the available ones, and the disk is taken whole. It is for the
	// administrator who knows the table is stale and intends to hand the disk
	// over anyway.
	//
	// The partition table is the only one of the three availability conditions
	// that can be waived: a mounted or otherwise busy device is never reported,
	// because simplyblock taking it would corrupt whatever is using it.
	//
	// It applies to an NVMe run and to a logical block device run that proposes
	// whole disks. It has no effect on a run whose BlockDeviceUnit is
	// Partitions, which takes no disk for its table.
	//
	// It is a statement about the run rather than a member of DeviceFilter for
	// the reason EnableLogicalBlockDevices is: it decides which devices are looked
	// at, where every member of the filter narrows them.
	// +optional
	EnablePartitionedDevices *bool `json:"enablePartitionedDevices,omitempty"`

	// NetworkAttachment attaches the proposed storage nodes through Multus
	// NetworkAttachmentDefinitions in the run's namespace instead of host
	// networking. Absent keeps host networking. A cluster that does not serve
	// the kind keeps host networking, and the run says so with a Warning event.
	// +optional
	NetworkAttachment *NetworkAttachmentSelection `json:"networkAttachment,omitempty"`

	// DeviceFilter narrows which of an inspected worker's devices reach the
	// draft. Empty reports every device the worker advertises, including the one
	// it boots from, which is what the approval gate then has to catch.
	// +optional
	DeviceFilter *DeviceFilter `json:"deviceFilter,omitempty"`

	// ClusterRef names an existing StorageCluster the draft grows rather than
	// creates. It is copied to the draft's own clusterRef, so that re-running
	// discovery after an expansion produces a growth document naming the same
	// cluster.
	//
	// Bounded at what a StorageCluster name may be, since a longer value names
	// nothing that can exist (design-api-upgrade.md §19.4).
	// +kubebuilder:validation:MaxLength=63
	// +optional
	ClusterRef string `json:"clusterRef,omitempty"`

	// Mode states what the run drafts for: New, a cluster of its own, or
	// Grow, more workers for the cluster clusterRef names. Stated, it is
	// checked against clusterRef when the run is created: Grow requires
	// clusterRef, and New refuses it. Unstated, clusterRef alone decides, and
	// a run that drafts a new cluster in a namespace that already holds one
	// says so in a warning, which New leaves out.
	// +kubebuilder:validation:Enum=New;Grow
	// +optional
	Mode DiscoverMode `json:"mode,omitempty"`
}

// OperatorOpsSpec is one operation to perform against the operator itself.
//
// It carries no target reference. Every other Ops kind in this group names the
// entity it acts on; this one acts on the operator process, which is not a
// resource in this API group, and the absent field is the signal.
type OperatorOpsSpec struct {
	// Action is the operation to perform.
	// +kubebuilder:validation:Required
	// +k8s:immutable
	Action OperatorOpsAction `json:"action"`

	// Abort asks a running operation to stop at its next step and unwind.
	// Whether an abort is expressible from the current step is declared by that
	// action's graph rather than checked here. Discovery changes nothing, so an
	// aborted run leaves behind at most the config it had already written.
	// +optional
	Abort bool `json:"abort,omitempty"`

	// Discover parameterizes action Discover.
	// +optional
	Discover *DiscoverSpec `json:"discover,omitempty"`
}

// OperatorOpsStatus is the observed state of one operator operation.
type OperatorOpsStatus struct {
	// Phase is the operation's own progress.
	// +optional
	Phase OperatorOpsPhase `json:"phase,omitempty"`

	// Step is the position of the running action's state machine.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['Inspecting','Probing','Writing']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// ConfigRef names the ClusterDeploymentConfig a Discover run wrote.
	// +optional
	ConfigRef string `json:"configRef,omitempty"`

	// Workers are the workers this run is inspecting, decided once in
	// Inspecting so that a node joining the cluster mid-run does not change
	// what the run is about.
	// +optional
	// +listType=set
	Workers []string `json:"workers,omitempty"`

	// Environment is the Kubernetes distribution Inspecting concluded, which
	// Writing copies into the draft. It is recorded here as well so that a run
	// that failed later still says what it found.
	// +optional
	Environment KubernetesEnvironment `json:"environment,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the operation moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// StartedAt is when the operation started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt is when it reached a terminal phase.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=oops
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=".spec.action"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Config",type=string,JSONPath=".status.configRef"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// OperatorOps is a single operation performed against the operator itself,
// which today means a discovery run that writes a ClusterDeploymentConfig. It
// runs to a terminal phase and stays afterward as the audit record.
type OperatorOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   OperatorOpsSpec   `json:"spec,omitempty"`
	Status OperatorOpsStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// OperatorOpsList contains a list of OperatorOps.
type OperatorOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OperatorOps `json:"items"`
}
```
