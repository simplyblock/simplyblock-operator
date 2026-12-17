<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Design Document: DHCHAP Allowed-Node Scheduling

**Status:** Implemented

**Author:** Manohar Reddy &nbsp;·&nbsp; **Date:** 2026-08-13

**Related PR:** [#417](https://github.com/simplyblock/simplyblock-operator/pull/417)

---

## Overview

A DHCHAP-enabled `StoragePool` restricts a pool's volumes to a specific set
of Kubernetes worker nodes (`Spec.AllowedNodes`) — only hosts on that list
are registered in the pool's `allowed_hosts` on the control plane, so only
those nodes' NVMe-oF connect attempts are authenticated successfully.

One mechanism enforces this at the Kubernetes level:
**`PersistentVolume.spec.nodeAffinity`**, set once by `CreateVolume` and built
directly from the pool's `dhchap_node_selector` StorageClass parameter. The
scheduler filters every Pod that uses the bound PV against it (recreate,
restart, drain), and kubelet checks it again at mount time. A `WaitForFirstConsumer`
claim's first Pod may be tentatively placed on a node outside the pool before
the volume exists; once `CreateVolume` has pinned the PV, the scheduler's
binding check rejects that node and the Pod is placed again on an allowed one.

The generated StorageClass carries no `allowedTopologies` term (removed in
PR #484), and the CSI node plugin does not publish the pool labels as topology
keys (#1090). Both would tie the gate to the topology keys kubelet records in
the `CSINode` once, when the node plugin registers, while `syncNodeLabels` adds
and removes the pool labels whenever `AllowedNodes` changes:

- A label added after registration never reaches the `CSINode`, so a class
  whose `allowedTopologies` names it fails every claim with
  `topology ... from selected node ... is not in requisite`.
- A label removed after registration stays in the `CSINode` while the `Node` no
  longer carries it, and external-provisioner then fails `CreateVolume` for
  every claim scheduled to that worker, from any StorageClass, with
  `topology labels from selected node ... does not match topology keys from CSINode`.

Neither clears until the csi-node pod on that worker restarts, and forcing that
restart on every `AllowedNodes` change was rejected in #417 as node-wide
disruptive. The current design reads the label key from the StorageClass
parameter and the label itself from the live `Node`, so it needs no restart.

---

## Example: `StoragePool`

```yaml
apiVersion: storage.simplyblock.io/v1alpha1
kind: StoragePool
metadata:
  name: pool-a
  namespace: simplyblock
spec:
  clusterName: cluster-a
  dhchap: true
  allowedNodes:
    - worker-1
    - worker-2
```

Reconciling this:

- `syncNodeLabels` patches `worker-1` and `worker-2` with
  `storage.simplyblock.io/storage-pool.<pool UUID>: allowed`.
- `syncStoragePoolHosts` registers each allowed node's NVMe-oF host NQN
  (`nqn.2014-08.io.<namespace/>:uuid:<Node UID>`) into the pool's
  `allowed_hosts` on the control plane.
- `createStorageClassIfNotExists` creates the StorageClass below.

## Example: generated `StorageClass`

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: simplyblock-simplyblock-cluster-a-pool-a
  labels:
    storage.simplyblock.io/namespace: simplyblock
    storage.simplyblock.io/cluster: cluster-a
    storage.simplyblock.io/pool: pool-a
provisioner: csi.simplyblock.io
parameters:
  cluster_id: 2403cae5-b9df-4e46-a761-4283d81d8535
  pool_name: pool-a
  dhchap_node_selector: storage.simplyblock.io/storage-pool.7d3f9c81-4b02-4e5a-9c17-6ab8e5f0d244
reclaimPolicy: Delete
allowVolumeExpansion: true
volumeBindingMode: WaitForFirstConsumer
```

`dhchap_node_selector` is only set when `spec.dhchap: true` **and**
`allowedNodes` is non-empty. `parameters` is immutable in the Kubernetes API
once created, so this object is create-only — editing `AllowedNodes` later only
ever changes Node labels, never this StorageClass.

### A hand-written StorageClass

A StorageClass written by hand gates its volumes the same way, through
`dhchap_node_selector`. It must not list a pool label in `allowedTopologies`:
external-provisioner turns that term into the claim's `requisite` topology and
matches it against the selected node's `CSINode`, which carries no pool keys, so
every claim from such a class fails with `is not in requisite`. Before #1090 the
same class failed only on nodes added to the pool after the csi-node pod
started. Remove the term and recreate the class; `allowedTopologies` and
`parameters` are both immutable.

## hostNQN / hostid

- New: `--hostnqn=nqn.2014-08.io.simplyblock:uuid:<Node UID>`, `--hostid=<same UUID>` — derived, one per node.
- Legacy default (no longer used for lvol connects): `nqn.2014-08.org.nvmexpress:uuid:<random>`, from `/etc/nvme/hostnqn`/`hostid`.

## Example: `nvme connect` with DHCHAP

```
nvme connect ... --hostnqn=nqn.2014-08.io.simplyblock:uuid:416db8c3-... \
  --dhchap-secret=DHHC-1:00:...: --dhchap-ctrl-secret=DHHC-1:00:...: \
  --hostid=416db8c3-...
```

`--hostid` is always the same UUID as `--hostnqn` (`hostIDFromHostNQN`), never
the node's file-seeded default.

## Key rotation on the node

The control plane rotates a DHCHAP pool's shared key pair on demand or at the
pool's rotation interval (`dhchap_keys.rotation_interval` in the v2 pool API,
an ISO 8601 duration). It switches every subsystem of the pool
to the new pair first, and SPDK holds one key per host, so no window exists in
which both pairs are accepted. A controller attached under the old pair stays
connected, but its next authentication, the reconnect after a path flap
included, fails until `ctrl_loss_tmo` removes it.

The CSI node plugin follows a rotation without a restage
(`csi-driver/internal/keyrotation`):

- Every 15 seconds it reads the pool list of each cluster it has a DHCHAP
  subsystem attached from, and compares each pool's `dhchap_keys.generation`
  and `dhchap_keys.rotation_pending` with what it last applied. A pool whose
  `dhchap_keys` is null has no keys to follow. The interval leaves
  most of the one-minute `ctrl_loss_tmo` for the reconnects that follow.
- When they differ, it lists the pool's volumes, fetches the connect string of
  each attached subsystem of the pool for the host NQN its controllers present,
  and writes the keys into `/sys/class/nvme/nvmeX/dhchap_secret` and
  `dhchap_ctrl_secret` of every controller of that subsystem
  (`nvmeof.RefreshDHCHAPKeys` in atlas-lib). The kernel keeps them for the next
  reconnect and re-authenticates the live controller at once. Other subsystems
  are not touched, and neither is a key a controller already holds.
- The first sight of a pool is such a pass too, so a plugin that restarted
  after a rotation catches up. A rotation that settles (`rotation_pending`
  turning false) gets one more pass, for a volume staged while it was under
  way. A pass that fails is not recorded and runs again on the next tick.

It polls rather than watching the pool event stream because the node plugin's
control-plane client is request and response only. Comparing connect strings
instead would have the control plane read every attached volume's keys out of
its KMS on every tick.

Nothing else on the node holds key material. `NodeStageVolume` reads the keys
from the control plane on every attach and keeps them in memory only: the
stashed volume context carries none, and the stack record names a `secretRef`
rather than a secret. The kernel's controller options are the one durable copy,
and they are what the watcher updates. The secrets are never logged.

## Failure mode: Pod scheduled to a disallowed node

If a future bug let a Pod using this PVC/PV land on a node outside
`AllowedNodes` anyway, `nvme connect` itself is never reached. `NodeStageVolume`
on that node computes *its own* host NQN and calls the control plane's
`/connect?host_nqn=...`; since that node's NQN was never added to the pool's
`allowed_hosts`, `HostConnectAuth.resolve` (sbcli) raises before any connect
command is even built:

```
Host NQN nqn.2014-08.io.simplyblock:uuid:<wrong-node-UID> not found in allowed hosts for volume <lvol-id>
```

`/connect` returns this as an HTTP `404`. The CSI driver surfaces it wrapped
as an `HTTPError`, visible as a `FailedMount`/`MountVolume.MountDevice failed`
Pod event:

```
rpc error: code = Internal desc = ... failed to fetch connection: GET 404: Host NQN nqn.2014-08.io.simplyblock:uuid:<wrong-node-UID> not found in allowed hosts for volume <lvol-id>
```
