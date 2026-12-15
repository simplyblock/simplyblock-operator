<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Running the CSI controller with more than one replica

The controller plugin provisions, attaches, snapshots, and resizes volumes.
While no controller pod is running, none of that happens, and a pod whose
volume has to move waits. The controller runs three replicas by default, which
keeps one available through a node failure or a drain.

## Setting the replica count

With the `spdk-csi` chart, `controller.replicas` (default 3):

```yaml
controller:
  replicas: 2
```

With the operator, `spec.controllerReplicas` on the `SimplyblockDriver`
(default 3), which the operator chart sets from `driver.controllerReplicas`.
Both render the same `StatefulSet`, `simplyblock-csi-controller`. Set 1 to run
a single controller, as releases before leader election did.

The replicas are placed on different nodes (required pod anti-affinity on
`kubernetes.io/hostname`), so the cluster needs at least as many nodes matching
`controller.nodeSelector` (or `spec.controllerNodeSelector`) as replicas. A
replica with no node left to run on stays `Pending`, and the others serve: on
a cluster with two eligible nodes, the default of 3 runs two.

## How it behaves

- **One replica acts.** Every CSI sidecar (provisioner, attacher, resizer,
  snapshotter, health monitor) and the controller plugin hold a
  `coordination.k8s.io` Lease in the release namespace. The replica holding a
  Lease acts on it, and the others wait. List them with
  `kubectl -n <namespace> get leases`.
- **Takeover.** When the leader's pod stops, its Leases are released and a
  standby takes over at its next retry. When the leader's node dies, the
  Leases expire first. Either way the handover takes about 15 to 40 seconds.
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
  runs until the stuck pod is recovered. The Leases are still taken, and a
  restarted pod takes them back at once.

## Upgrading from a release without leader election

Earlier releases ran the controller with leader election off. The upgrade
keeps the same `StatefulSet` and rolls its pods, one at a time.

Upgrade at the current replica count, normally 1, and raise it afterward. The
default is now 3, so an upgrade that keeps the defaults raises it in the same
step: set `controller.replicas=1` (spdk-csi) or `driver.controllerReplicas=1`
(operator chart) for the upgrade, and drop the override once the controller
pod has rolled. Raising it in the same upgrade starts a new, electing pod while the old pod,
which does not elect, is still running, and for that time both can act on the
same request. That is safe for volumes (the control plane refuses a second
volume of the same name and the driver reuses the first, deleting a volume that
is already gone succeeds, and attaching makes no control-plane call), but there
is no reason to have the overlap.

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
