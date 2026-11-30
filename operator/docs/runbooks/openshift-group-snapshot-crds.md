# Group snapshot CRDs on OpenShift, and the upgrade to OpenShift 5

OpenShift owns the API group `groupsnapshot.storage.k8s.io`. From OpenShift 5.0
its `csi-snapshot-controller` operator applies the three CRDs of the group at
`v1`. It cannot replace CRDs that hold `v1beta1` as their stored version, so a
cluster that carries such CRDs stops in the middle of the upgrade to 5.0.

The chart no longer installs these CRDs on OpenShift. A cluster installed from a
chart that did, on OpenShift 4, still carries them: Helm keeps a CRD it once
installed, and nothing else removes them. Remove them before the upgrade.

## Does this cluster carry them

```sh
oc get crd \
  volumegroupsnapshots.groupsnapshot.storage.k8s.io \
  volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
  volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io \
  -o custom-columns='NAME:.metadata.name,STORED:.status.storedVersions,RELEASE:.metadata.annotations.meta\.helm\.sh/release-name'
```

`STORED` of `[v1beta1]` on a cluster below 5.0 means the upgrade will stop on
them. `RELEASE` names the Helm release that installed them; a CRD with no
release was applied by someone else, and is theirs to decide about.

## What a cluster that hits it looks like

The upgrade stays at about three quarters. `oc get clusterversion` reports
`Unable to apply 5.0.x`, and `oc get co csi-snapshot-controller` is degraded on
the `volumegroupsnapshot*` CRDs. Everything already running keeps running,
simplyblock volumes and volume snapshots included.

## Remove them

Deleting a CRD deletes every object of its kind. Look first:

```sh
oc get volumegroupsnapshots -A
oc get volumegroupsnapshotcontents
oc get volumegroupsnapshotclasses
```

A `VolumeGroupSnapshot` is a record of volume snapshots taken together. The
`VolumeSnapshot` objects it produced are objects of their own and stay
restorable after the group's record is gone, provided the
`VolumeGroupSnapshotContent` does not delete them on its way out: set
`spec.deletionPolicy: Retain` on every content before deleting anything, and
keep a copy of what is there.

```sh
oc get volumegroupsnapshots -A -o yaml > volumegroupsnapshots.yaml
oc get volumegroupsnapshotcontents -o yaml > volumegroupsnapshotcontents.yaml
oc get volumegroupsnapshotclasses -o yaml > volumegroupsnapshotclasses.yaml

oc delete crd \
  volumegroupsnapshots.groupsnapshot.storage.k8s.io \
  volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
  volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io
```

On a cluster already stopped in the upgrade, the `csi-snapshot-controller`
operator applies its own CRDs within a minute or two of the delete and the
upgrade carries on by itself.

## After the upgrade

Run `helm upgrade` on the simplyblock release once, with the values it was
installed with. The chart reads the versions the cluster serves when it is
rendered, so until then its own snapshot controller still watches `v1beta1`,
which the cluster no longer serves, and restarts in a loop. Volume snapshots are
not affected by that; group snapshots are.

Before that `helm upgrade`, put Helm's keep policy on the three CRDs:

```sh
oc annotate crd \
  volumegroupsnapshots.groupsnapshot.storage.k8s.io \
  volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
  volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io \
  helm.sh/resource-policy=keep --overwrite
```

The release still lists the CRDs it installed, the new render does not, and
Helm deletes what a release drops unless the live object carries that
annotation. The CRDs there now are OpenShift's, which do not.
