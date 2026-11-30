# Group snapshot CRDs on OpenShift, and the upgrade to OpenShift 5

OpenShift owns the API group `groupsnapshot.storage.k8s.io`. From OpenShift 5.0
its `csi-snapshot-controller` operator applies the three CRDs of the group at
`v1`. It cannot replace CRDs that hold `v1beta1` as their stored version, so a
cluster that carries such CRDs stops in the middle of the upgrade to 5.0.

The chart no longer installs these CRDs on OpenShift
(`snapshotcontroller.groupSnapshotCRDs`, default `auto`). A cluster installed on
OpenShift 4 from a chart that did still carries them: the chart marks them
`helm.sh/resource-policy: keep`, so no later `helm upgrade` removes them, and
nothing else does. Remove them before the upgrade.

Every `helm upgrade` in this runbook is with a chart whose `values.yaml` has
`snapshotcontroller.groupSnapshotCRDs`. An older chart, run against an
OpenShift 4 cluster after the CRDs are gone, installs them again.

## Does this cluster carry them

```sh
oc get crd \
  volumegroupsnapshots.groupsnapshot.storage.k8s.io \
  volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
  volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io \
  -o custom-columns='NAME:.metadata.name,STORED:.status.storedVersions,RELEASE:.metadata.annotations.meta\.helm\.sh/release-name,PREREQUISITE:.metadata.labels.storage\.simplyblock\.io/installed-prerequisite'
```

`STORED` of `[v1beta1]` on a cluster below 5.0 means the upgrade will stop on
them. `RELEASE` names the Helm release that installed them, and `PREREQUISITE`
is set on ones the simplyblock operator installed itself. A CRD with neither was
applied by someone else, and is theirs to decide about.

## What a cluster that hits it looks like

The upgrade stays at about three quarters. `oc get clusterversion` reports
`Unable to apply 5.0.x`, and `oc get co csi-snapshot-controller` is degraded on
the `volumegroupsnapshot*` CRDs. Everything already running keeps running,
simplyblock volumes and volume snapshots included.

## Before removing them: what the cluster holds

Deleting a CRD deletes every object of its kind.

```sh
oc get volumegroupsnapshots -A
oc get volumegroupsnapshotcontents
oc get volumegroupsnapshotclasses
```

If the first two are empty, there is nothing to lose: go to the removal.

If there are group snapshots, removing the CRDs removes them, **and the
`VolumeSnapshot` objects they produced with them**. Each member snapshot is
owned by its `VolumeGroupSnapshot`, and is deleted when the group is. Setting
`deletionPolicy: Retain` on a `VolumeGroupSnapshotContent` does not keep them:
each member's own `VolumeSnapshotContent` took its deletion policy from the
`VolumeGroupSnapshotClass` when the group snapshot was taken, and what is left
after a retained delete is data in the storage cluster with no object in
Kubernetes to restore it from.

So for every group snapshot that is still wanted as a restore point, make
something that does not belong to the group, before anything is deleted:

- restore the member snapshots that matter into new volumes (a
  `PersistentVolumeClaim` with the member `VolumeSnapshot` as its
  `dataSource`), or
- take an ordinary `VolumeSnapshot` of each volume now, if the current state of
  the volumes is what is to be kept.

Then delete the group snapshots themselves, while the snapshot controller is
still running:

```sh
oc delete volumegroupsnapshots -A --all
oc get volumegroupsnapshots -A
oc get volumegroupsnapshotcontents
```

Both lists have to come back empty before the CRDs are removed. An object that
stays in `Terminating` holds a finalizer that only a running snapshot
controller and the driver's `csi-snapshotter` sidecar remove; check that
`simplyblock-snapshot-controller` in `kube-system` and the
`simplyblock-csi-controller` pod are running. A CRD deleted while such objects
remain waits on them, and does not finish by itself once the controller is
gone.

The `VolumeGroupSnapshotClass` objects hold no data. Keep a copy if they are to
be written again after the upgrade; they are `v1beta1` objects and have to be
rewritten as `v1`, not applied back as they are:

```sh
oc get volumegroupsnapshotclasses -o yaml > volumegroupsnapshotclasses.yaml
```

## Removing them before the upgrade

On a cluster still on OpenShift 4, in this order:

1. Delete the CRDs.

   ```sh
   oc delete crd \
     volumegroupsnapshots.groupsnapshot.storage.k8s.io \
     volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
     volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io
   ```

2. Run `helm upgrade` on the simplyblock release right away, with the values it
   was installed with. Until it has run, the chart's snapshot controller still
   expects the CRDs and restarts in a loop; volume snapshots wait for it. The
   upgrade renders it without group snapshots, and takes the CRDs out of the
   release.

3. Upgrade OpenShift. Nothing is left to do afterwards: the platform applies
   its own CRDs, and the release no longer names them.

## A cluster already stopped in the upgrade

1. Check what the cluster holds, as above, and delete the CRDs as in step 1
   above. The `csi-snapshot-controller` operator applies its own within a
   minute or two and the upgrade carries on by itself.

2. When the upgrade has finished, put Helm's keep policy on the three CRDs,
   which are OpenShift's now:

   ```sh
   oc annotate crd \
     volumegroupsnapshots.groupsnapshot.storage.k8s.io \
     volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
     volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io \
     helm.sh/resource-policy=keep --overwrite
   ```

   **Do this before the next step, not after.** The release still lists the
   CRDs it installed and the new render does not, and Helm deletes what a
   release drops unless the object in the cluster carries that annotation.
   OpenShift's CRDs do not carry it.

3. Run `helm upgrade` on the simplyblock release, with the values it was
   installed with. Until then the chart's snapshot controller still watches
   `v1beta1`, which the cluster no longer serves, and restarts in a loop.

4. Check that the CRDs are still there and the controller is running:

   ```sh
   oc get crd | grep groupsnapshot.storage.k8s.io
   oc get pods -n kube-system | grep simplyblock-snapshot-controller
   ```

## Group snapshots on OpenShift 4 after this

`snapshotcontroller.groupSnapshotCRDs: true` installs the CRDs on OpenShift 4 as
before. A cluster that sets it takes on this runbook: the CRDs are to be removed,
and the value set back to `auto`, before the upgrade to OpenShift 5.
