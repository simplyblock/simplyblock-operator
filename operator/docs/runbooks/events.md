<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

<!--
Runbook: reading what happened to an install from its events. Written for
administrators and for support. The commands were run on a live cluster; the
output shown has its object names shortened and its messages cut.
-->

# Reading the events of an install

`kubectl get events` in the install's namespace already lists the events of
every simplyblock object together. Two sources are in that one list:

- **The operator's own events**, on the objects it reconciles.
- **The control plane's log entries**, which the operator records as events on
  the object each is about. Their reason starts with `ControlPlane`, and their
  reporting component is `simplyblock.io/control-plane-bridge`.

This page has the commands that narrow that list, and says which event ends
which failure.

## The commands

In order of time. Without `--sort-by` the list is in no useful order:

```sh
kubectl get events -n simplyblock --sort-by=.metadata.creationTimestamp
```

Only the warnings:

```sh
kubectl get events -n simplyblock --field-selector type=Warning \
  --sort-by=.metadata.creationTimestamp
```

Only the control plane's entries:

```sh
kubectl get events -n simplyblock \
  --field-selector reportingComponent=simplyblock.io/control-plane-bridge
```

Only one kind of object, or one object:

```sh
kubectl get events -n simplyblock --field-selector involvedObject.kind=StorageNode
kubectl get events -n simplyblock \
  --field-selector involvedObject.kind=StorageNode,involvedObject.name=<node>
```

Every namespace. An entry about a volume is on its PersistentVolumeClaim,
wherever that is:

```sh
kubectl get events -A \
  --field-selector reportingComponent=simplyblock.io/control-plane-bridge
```

## Criticality

A Kubernetes event has two types, `Normal` and `Warning`. The control plane
has four levels: Info, Warning, Error and Critical. The operator records an
Info entry as `Normal` and the other three as `Warning`, and keeps the entry's
own level on the event, in the annotation
`storage.simplyblock.io/control-plane-level`.

The level as a column:

```sh
kubectl get events -n simplyblock \
  --field-selector reportingComponent=simplyblock.io/control-plane-bridge \
  -o 'custom-columns=TIME:.metadata.creationTimestamp,LEVEL:.metadata.annotations.storage\.simplyblock\.io/control-plane-level,KIND:.involvedObject.kind,OBJECT:.involvedObject.name,REASON:.reason'
```

```text
TIME                   LEVEL   KIND            OBJECT                 REASON
2026-12-23T12:11:49Z   Error   StorageDevice   prod-vm14-be1f7507     ControlPlaneDeviceStatus
```

Only the entries of one level, `Error` here:

```sh
kubectl get events -n simplyblock -o 'jsonpath={range .items[?(@.metadata.annotations.storage\.simplyblock\.io/control-plane-level=="Error")]}{.metadata.creationTimestamp}{"\t"}{.involvedObject.kind}/{.involvedObject.name}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
```

The operator's own events carry no such annotation: they are `Normal` or
`Warning` only. An event recorded by an operator from before the annotation
has none either.

## Which event ends which failure

An event is not linked to the one that ends it. A failure and its recovery are
two events on the same object, and this table says which reasons belong
together. A failure with no later event of its recovery on the same object is
still open.

| Failure                                                                         | Ended by                     |
|---------------------------------------------------------------------------------|------------------------------|
| `NodeOffline`, `NodeFailed`, `NodeDegraded`, `NodeRestarting`                   | `NodeOnline`                 |
| `ClusterDegraded`, `ClusterReadOnly`, `ClusterSuspended`, `ClusterUnavailable`  | `ClusterRecovered`           |
| `PoolInactive`                                                                  | `PoolActive`                 |
| `DeviceFailed`, `DeviceDegraded`, `DeviceStateUnknown`                          | `DeviceOnline`               |
| `DeviceSMARTFailing`, `DeviceSMARTWarning`                                      | `DeviceSMARTRecovered`       |
| `DeviceSlow`                                                                    | `DevicePerformanceRecovered` |
| `WorkerAway`                                                                    | `WorkerReturned`             |
| `NetworkAttachmentLost`, `NetworkAttachmentFailed`, `NetworkAttachmentNotFound` | `NetworkAttached`            |
| `AllowedNodesUnresolved`                                                        | `AllowedNodesResolved`       |
| `DriverDegraded`, `DriverUnavailable`                                           | `DriverReady`                |

The events of one object in order show both:

```text
$ kubectl get events -n simplyblock --field-selector involvedObject.kind=StorageNode \
    --sort-by=.metadata.creationTimestamp
LAST SEEN   TYPE      REASON           OBJECT                  MESSAGE
9m38s       Warning   NodeOffline      storagenode/prod-vm14   node 8aa90897-... on worker vm14 is offline: ...
9m24s       Normal    NodeRestarting   storagenode/prod-vm14   node 8aa90897-... on worker vm14 is restarting (was Offline)
8m10s       Normal    NodeOnline       storagenode/prod-vm14   node 8aa90897-... on worker vm14 is online again
```

A node that goes offline takes its devices to `DeviceStateUnknown` and its
cluster to `ClusterDegraded`. Each is ended by its own recovery, on its own
object.

## What the events do not show

- **Events Kubernetes no longer keeps.** An event is kept for an hour by
  default. Older entries of the control plane's log are read from the
  management API, `GET /api/v2/clusters/<cluster id>/logs`, or with
  `sbctl cluster get-logs <cluster id>`.
- **What is wrong now.** A failure that started before the events that are
  kept is in no event. The alerts ([state-alerts.md](state-alerts.md)) and each
  object's conditions say what is wrong now, however long ago it started.
- **Informational entries of the control plane's log.** The operator records
  an entry as an event when it is a warning, an error or critical. Of the
  informational ones it records a few: a node, device or pool created or
  deleted, a floor violation, a LUN takeover, a fence loop. The rest, the
  status changes the operator reports itself and the entries of volumes,
  snapshots and tasks, are in the control plane's log only.
