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
an ISO 8601 duration). It bumps the pool's key generation first, and from then
on every connect string carries the new pair. Then it switches the pool's
subsystems on the storage nodes to the new pair, node by node, which on a large
pool takes minutes; `dhchap_keys.rotation_pending` holds until every subsystem
on every storage node that is not removed has switched. SPDK holds one key per
host, so a target accepts the old pair until it switches and only the new pair
after. A controller attached under the old pair stays connected, but its next
authentication after its target switched, the reconnect after a path flap
included, is refused. A controller given the new pair before its target
switched is refused the same way. What the kernel does with a refused key
depends on its version: Rocky 9.5 retries until `ctrl_loss_tmo`, 6.12 removes
the controller at once.

The CSI node plugin follows a rotation without a restage
(`csi-driver/internal/keyrotation`):

- Every 15 seconds it reads the pool list of each cluster it has a DHCHAP
  subsystem attached from. A pool whose `dhchap_keys` is null has no keys to
  follow.
- A pool whose `rotation_pending` holds is left alone, single-path volumes
  included. The control plane publishes no per-node or per-subsystem switch
  state, so the settled pool is the first moment at which every path's target
  is known to serve the new pair.
- Once a pool is settled at a generation other than the one last applied, it
  lists the pool's volumes and goes through the attached subsystems of the pool
  one at a time. For each, it fetches the connect string for the host NQN its
  controllers present, reads the pool list again to confirm that the generation
  has not moved and no new rotation started, and writes the keys into
  `/sys/class/nvme/nvmeX/dhchap_secret` and `dhchap_ctrl_secret`
  (`nvmeof.Rekeyer` in atlas-lib). Other subsystems are not touched, and
  neither is a key a controller already holds.
- The paths that are down (`connecting`, `resetting`) are written first, and
  none of them is waited for. A down path carries no I/O, so its write takes
  nothing away, and it needs the new pair most: its next reconnect presents
  whatever pair it holds, and its switched target refuses the old one (Rocky
  9.5 then removes it at `ctrl_loss_tmo`, 6.12 at once). The kernel's
  re-authentication skips a controller that is not `live`, and the reconnect
  authenticates with the pair just written (`nvme_ctrl_auth_work` returns early
  unless the controller is live; the sysfs store replaces the controller's
  host and controller keys either way). A controller that is `deleting` or
  `dead` never authenticates again and is left alone. A write to a down path
  that fails fails the pass, which is retried on the next tick, but neither
  stops the subsystem's other paths nor holds the pool.
- Then the live paths, one at a time. Each rekey starts a re-authentication
  that can take its path down for a moment (about two seconds measured on
  Rocky 9.5), so a rekeyed controller has to stay `live` for three seconds,
  within thirty, before the next live path is touched. Down paths do not hold
  this back: a path stuck reconnecting, for up to its `ctrl_loss_tmo` (which
  a connect string can set to 3600 seconds), would otherwise keep the
  subsystem's live paths on a pair their targets no longer accept until it
  came back. Which paths are waited for is decided by each one's state right before its write,
  so a live path that went down while an earlier one was waited for is written
  as a down one.
- A live path that does not come back after its rekey ends the pool's pass,
  and the pool is left alone at that generation for ten minutes. That bounds
  the damage of a pair the targets refuse to one live path per pool in that
  time; without the hold, the next tick would rekey the subsystem's next live
  path with the same pair, whether the kernel removed the refused controller
  (6.12) or keeps retrying it (Rocky 9.5).
- The hold outlives the plugin. It is kept in
  `/var/lib/simplyblock/guardian/dhchap-key-holds.json` on the host (the
  guardian's state directory, which the node DaemonSet already mounts), and
  names the cluster, the pool, the generation, the deadline, and the path that
  failed. It is written before a subsystem's keys are and dropped once every
  live path written to came back, so a plugin that restarts, or dies while it
  waits for a rekeyed path, leaves its successor the hold rather than a pool
  to rekey. A file that cannot be read holds every pool for ten minutes.
- The first sight of a settled pool is such a pass too, so a plugin that
  restarted after a rotation catches up. A pass that fails is not recorded and
  runs again on the next tick.

Not covered yet: volumes moved by a migration
([#1247](https://github.com/simplyblock/simplyblock-operator/issues/1247)) and
the volumes behind NFS exports
([#1248](https://github.com/simplyblock/simplyblock-operator/issues/1248)).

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
