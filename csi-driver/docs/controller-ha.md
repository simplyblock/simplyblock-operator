<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Running the CSI controller with more than one replica

The controller plugin provisions, attaches, snapshots, and resizes volumes.
While no controller pod is running, none of that happens, and a pod whose
volume has to move waits. Running two or three controller replicas keeps one
available through a node failure or a drain.

## Turning it on

With the `spdk-csi` chart:

```yaml
controller:
  replicas: 2
```

With the operator, set `spec.controllerReplicas` on the `SimplyblockDriver`.
Both render the same `StatefulSet`, `simplyblock-csi-controller`.

The replicas are placed on different nodes (required pod anti-affinity on
`kubernetes.io/hostname`), so the cluster needs at least as many nodes matching
`controller.nodeSelector` (or `spec.controllerNodeSelector`) as replicas. A
replica with no node left to run on stays `Pending`.

## How it behaves

- **One replica acts.** Every CSI sidecar (provisioner, attacher, resizer,
  snapshotter, health monitor) and the controller plugin hold a
  `coordination.k8s.io` Lease in the release namespace. The replica holding a
  Lease acts on it, and the others wait. List them with
  `kubectl -n <namespace> get leases`.
- **Takeover.** A standby takes a Lease over once the leader stops renewing
  it and it expires, after 15 seconds. The leader's pod does not release its
  Leases when it stops, so a graceful stop and a dead node take about as long:
  on a lab cluster, 18 to 24 seconds from the leader going away to the first
  volume provisioned by the standby.
- **Drains.** A `PodDisruptionBudget` lets a drain evict one controller pod at
  a time, so a standby keeps serving while the evicted pod is rescheduled.
- **Node failure.** A standby on another node takes over once the Leases
  expire, with no manual action. The pod on the dead node is not replaced:
  a `StatefulSet` waits until that pod is confirmed gone, so it stays
  `Terminating` and the controller runs one replica short. Recover it with the
  out-of-service taint below, or by force-deleting the pod once the node is
  known to be off.
- **Rollouts** replace one pod at a time and start no extra pod, so they do
  not need a spare node. A pod stuck on a dead node holds a rollout until it
  is recovered as above.
- **One replica** behaves as before, including on node failure: no controller
  runs until the stuck pod is recovered. The Leases are still taken. A
  restarted pod takes them back at once when it has the identity they name
  (below), and otherwise once they expire. The provisioner never has the same
  identity twice, so a restarted pod provisions nothing for about 15 seconds,
  even as the only replica.

### Who holds a Lease

Each holder is named in its Lease (`kubectl get lease -o
jsonpath='{.spec.holderIdentity}'`), and the names differ by install:

| Holder                                                              | Name in the Lease, operator | Name in the Lease, `spdk-csi` chart |
|---------------------------------------------------------------------|-----------------------------|-------------------------------------|
| Provisioner                                                         | a new ID at each start      | a new ID at each start              |
| Other CSI sidecars (attacher, resizer, snapshotter, health monitor) | the pod name                | the node name                       |
| Controller plugin (consistency-group label watcher)                 | the pod name                | the pod name                        |

The provisioner (csi-provisioner v5.1.0) names itself `<start time in
ms>-<random>-csi-simplyblock-io`, generated each time it starts, so its Lease
is always waited out after a restart. The other sidecars name themselves by the
pod's hostname (csi-lib-utils). The chart's controller runs with `hostNetwork:
true`, so that hostname is the node name. The operator's controller does not
run on the host network. Either name is unique, because required anti-affinity
puts each replica on its own node. A chart replica rescheduled to another node
therefore holds a new name and waits for its old Leases to expire like any
standby, while one restarted on the same node takes them back at once.

### CSI-Addons

With CSI-Addons enabled (`spec.enableCSIAddons` on the SimplyblockDriver),
every replica runs the csi-addons sidecar and registers its own
`CSIAddonsNode`. The sidecar elects a leader of its own, on the Lease
`<driver>-csi-addons`, naming itself by pod name, and the csi-addons controller
sends controller requests (replication, for one) only to the holder of that
Lease (`GetLeaderByDriver`, csi-addons v0.15.0). The other replicas keep their
connections and serve nothing until they hold it. This follows from the
upstream code. It has not been run with more than one replica on a cluster. The
`spdk-csi` chart does not deploy the sidecar.

## Upgrading from a release without leader election

Earlier releases ran the controller with leader election off. The upgrade
keeps the same `StatefulSet` and rolls its pods, one at a time.

Upgrade at the current replica count, normally 1, and raise it afterward.
Raising it in the same upgrade starts a new, electing pod while the old pod,
which does not elect, is still running, and for that time both can act on the
same request. That is safe for volumes (the control plane refuses a second
volume of the same name and the driver reuses the first, deleting a volume that
is already gone succeeds, and attaching makes no control-plane call), but there
is no reason to have the overlap.

The controller plugin is now always started with `--leader-election`, by the
operator and by the `spdk-csi` chart alike. A plugin built before leader
election does not know the flag, exits, and crash-loops. Before upgrading,
check that no older driver is pinned:

- Operator: clear `spec.image` on the `SimplyblockDriver` so it follows the
  operator's release, or set it to a driver of the same release.
- `spdk-csi` chart: set `image.csi.tag` to a driver with leader election. The
  chart's default, `v26.2.6`, was released before it and does not have the
  flag.

## What it does not fix: RWO volumes on a dead node

More controller replicas do not speed up moving a ReadWriteOnce volume off a
node that has died. Kubernetes does not attach the volume to the new node while
the old `VolumeAttachment` exists, and it releases that only after the
force-detach timeout, about six minutes.

Once the node is confirmed down and will not come back on its own
(powered off, not just unreachable), taint it out of service:

```bash
kubectl taint node <node> node.kubernetes.io/out-of-service=nodeshutdown:NoExecute
```

Kubernetes then deletes the node's pods and detaches their volumes right away,
and the workloads start on other nodes. Remove the taint once the node is back
and healthy:

```bash
kubectl taint node <node> node.kubernetes.io/out-of-service=nodeshutdown:NoExecute-
```

Do not apply the taint to a node that may still be running and writing to its
volumes. The taint tells Kubernetes the node is safely stopped, and Kubernetes
does not check.

The same taint also recovers a controller pod stuck on a dead node, which
otherwise stays `Terminating` and is never replaced.
