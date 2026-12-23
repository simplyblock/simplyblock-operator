<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

<!--
Runbook: reading what happened to an install from its events, in one view.
Written for administrators and for support. Keep it in step with
helm-charts/scripts/kubectl-simplyblock-events.
-->

# The events of an install, in one view

`kubectl simplyblock events` lists the events of every simplyblock object in a
namespace together. Without it they are read one object at a time, with
`kubectl describe` on each StorageNode, StorageDevice and StoragePool, and the
control plane's log through its API.

It reads two sources that are already events in the cluster:

- **The operator's own events**, on the objects it reconciles.
- **The control plane's log entries**, which the operator records as events on
  the object each is about. Their reason starts with `ControlPlane`.

It needs nothing installed in the cluster and only reads: every call is a
`kubectl get`, with the caller's own kubeconfig.

## Installing it

The script is `helm-charts/scripts/kubectl-simplyblock-events`. Put it on the
`PATH` under that name and kubectl runs it as a plugin. It needs `bash`, `awk`
and `sort`.

## What it shows

```text
$ kubectl simplyblock events -n simplyblock
StorageCluster/prod
  2026-12-23 11:00:05Z  warning   operator       ClusterDegraded  [ended after 7m55s by ClusterRecovered]  The cluster is degraded
  StorageNode/vm02
    2026-12-23 11:00:00Z  warning   operator       NodeOffline  [ended after 7m30s by NodeOnline]  Storage node vm02 is offline
    2026-12-23 11:01:00Z  critical  control-plane  ControlPlaneDistrError (x14)  [-]  distr error (cp-event 3f2a...)
    StorageDevice/vm02-d1
      2026-12-23 11:00:07Z  warning   operator       DeviceFailed  [open for 59m53s]  Device vm02-d1 failed
  StoragePool/pool1
    2026-12-23 11:20:00Z  info      operator       PoolCreated  [-]  Pool pool1 created
```

A line is one event: when it was last seen, its level, who recorded it, its
reason, how often it was seen where that is more than once, its state, and its
message.

**Nesting.** A cluster is followed by its nodes and pools, and a node by its
devices. An object with no event to show is left out, unless one below it has
one. An object that is part of no cluster, such as a PersistentVolumeClaim or
the ControlPlane, comes after the clusters.

**State.** A failure is shown with the event that ended it:

| State                       | Means                                                             |
|-----------------------------|-------------------------------------------------------------------|
| `[ended after 7m30s by …]`  | a later event on the same object ended the failure                |
| `[open for 59m53s]`         | no event has ended it yet                                         |
| `[-]`                       | the event is no failure that another event ends                   |

The event that ended a failure is told on the failure's line and not listed
again. The failures the view pairs:

| Failure                                                              | Ended by                     |
|----------------------------------------------------------------------|------------------------------|
| `NodeOffline`, `NodeFailed`, `NodeDegraded`, `NodeRestarting`        | `NodeOnline`                 |
| `ClusterDegraded`, `ClusterReadOnly`, `ClusterSuspended`, `ClusterUnavailable` | `ClusterRecovered` |
| `PoolInactive`                                                       | `PoolActive`                 |
| `DeviceFailed`, `DeviceDegraded`, `DeviceStateUnknown`               | `DeviceOnline`               |
| `DeviceSMARTFailing`, `DeviceSMARTWarning`                           | `DeviceSMARTRecovered`       |
| `DeviceSlow`                                                         | `DevicePerformanceRecovered` |
| `WorkerAway`                                                         | `WorkerReturned`             |
| `NetworkAttachmentLost`, `NetworkAttachmentFailed`, `NetworkAttachmentNotFound` | `NetworkAttached` |
| `AllowedNodesUnresolved`                                             | `AllowedNodesResolved`       |
| `DriverDegraded`, `DriverUnavailable`                                | `DriverReady`                |

The control plane's entries are not paired: `open` and `ended` are said of the
operator's events only.

## Filtering

| Option               | Shows                                                                                  |
|----------------------|----------------------------------------------------------------------------------------|
| `--level warning`    | events of that level and the more severe: `info`, `warning`, `error`, `critical`       |
| `--since 6h`         | events of the last 30m, 6h, 2d and so on; a failure from before that ended since is kept |
| `--unresolved`       | only the failures nothing has ended                                                    |
| `--flat`             | one list in order of time, each line naming its object                                 |
| `-A`                 | every namespace: an entry about a volume is on its PersistentVolumeClaim, wherever that is |

**Levels.** The operator's events are `info` (Normal) or `warning`. `error`
and `critical` are the control plane's levels, which the operator keeps on the
event in the annotation `storage.simplyblock.io/control-plane-level`. An event
recorded by an operator from before that annotation is `warning` or `info` by
its type.

## What it does not show

- **Events Kubernetes no longer keeps.** An event is kept for an hour by
  default. Older entries of the control plane's log are read from the
  management API, by level:
  `GET /api/v2/clusters/<cluster id>/logs?level=warning`, or
  `sbctl cluster get-logs <cluster id> --level warning`.
- **What is wrong now.** A failure that started before the events that are
  kept is in no event. The alerts ([state-alerts.md](state-alerts.md)) and each
  object's conditions say what is wrong now, however long ago it started.
- **Informational entries of the control plane's log.** The operator records
  an entry as an event when it is a warning, an error or critical. Of the
  informational ones it records a few: a node, device or pool created or
  deleted, a floor violation, a LUN takeover, a fence loop. The rest, the
  status changes the operator reports itself and the entries of volumes,
  snapshots and tasks, are in the control plane's log only.
