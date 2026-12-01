# Runbook: volume group snapshot CRDs and the upgrade to OpenShift 5

The upgrade from OpenShift 4 to OpenShift 5 stops when the cluster carries the volume group snapshot CRDs
(`groupsnapshot.storage.k8s.io`) that simplyblock installed up to external-snapshotter 8.2. This runbook says how to
tell, what the operator does about it, and what is left to a person.

## What goes wrong

OpenShift owns the API group. From 5.0 its `cluster-csi-snapshot-controller-operator` applies the three CRDs with
`v1` as their only version. The CRDs simplyblock installed earlier have `v1beta1` as their only version, and their
`status.storedVersions` says `v1beta1`. An API server refuses a CRD update that drops a version still listed there:

```
The CustomResourceDefinition "volumegroupsnapshots.groupsnapshot.storage.k8s.io" is invalid:
status.storedVersions[0]: Invalid value: "v1beta1": must appear in spec.versions
```

The `csi-snapshot-controller` cluster operator goes Degraded on it, and the cluster version stays at about three
quarters of the upgrade. Volumes and volume snapshots keep working in that state.

Nothing about this is specific to OpenShift. Any platform that takes the group over at a version the stored objects
are not at is refused the same way.

## What the operator does

A release that ships the group's CRDs with all three versions (`v1`, `v1beta2`, `v1beta1`) and **`v1` as the storage
version** migrates the CRDs of an earlier release by itself (`internal/groupsnapshot`):

1. It applies the shipped CRDs over the ones it finds. `storedVersions` becomes `[v1beta1, v1]`.
2. It converts every `VolumeGroupSnapshotContent`. `v1beta1` lists the members of a group snapshot in
   `status.volumeSnapshotHandlePairList`; `v1beta2` and `v1` list them in `status.volumeSnapshotInfoList`, and the
   CRDs convert between versions by changing `apiVersion` only. A content stored at `v1beta1` and read at `v1`
   therefore has no members until they are written in the new place.
3. It names the owner of every member `VolumeSnapshot` at `v1`. A member names its group snapshot as its owner, at
   the version the group snapshot had when the member was made. On a cluster that serves `v1` only, an owner named at
   `v1beta1` cannot be resolved: the garbage collector leaves the members behind when the group snapshot is deleted,
   and the snapshot controller no longer takes them for members of a group.
4. It writes every object of the three kinds again, unchanged, so each is stored at `v1`.
5. It sets `storedVersions` to `[v1]`, per CRD, and only in a pass that rewrote every object of that kind.
6. It restarts `kube-system/simplyblock-snapshot-controller`, which looks for the CRDs when it starts.

It does this only for CRDs simplyblock installed: those the operator applied as a prerequisite, and those a Helm
release in the operator's namespace installed. CRDs of a platform or of a cluster administrator are never touched.

After step 5 the platform's `v1`-only CRDs are an update the API server accepts. Group snapshots, their contents and
their classes stay, and so do the `VolumeSnapshot` objects of their members.

## Checking a cluster

```bash
kubectl get crd \
    volumegroupsnapshots.groupsnapshot.storage.k8s.io \
    volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
    volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io \
    -o custom-columns='NAME:.metadata.name,STORED:.status.storedVersions,VERSIONS:.spec.versions[*].name'
```

| `STORED`          | Meaning                                                                                              |
|-------------------|------------------------------------------------------------------------------------------------------|
| `NotFound`        | The cluster does not carry the CRDs. Nothing to do.                                                    |
| `[v1]`            | Migrated, or the platform's own. An upgrade to OpenShift 5 is not held by these CRDs.                  |
| `[v1beta1 v1]`    | The migration is under way. It finishes within a minute or two; see the operator log if it does not.   |
| `[v1beta1]`       | Not migrated. Either the operator is of a release before the migration, or the CRDs are not simplyblock's (below). |

The operator logs every pass that changed something, and every failure, under the logger
`groupsnapshot-handover`:

```bash
kubectl -n simplyblock logs deploy/simplyblock-operator | grep groupsnapshot-handover
```

## Before an upgrade to OpenShift 5

Upgrade simplyblock to a release with the migration first, and wait for `STORED` to read `[v1]` on all three CRDs.
Then upgrade OpenShift. Nothing has to be deleted.

The snapshot controller has to move with the CRDs. `helm upgrade --reuse-values` keeps the defaults of the chart
the release was installed with, the snapshot controller's image tag among them, so the controller stays on the
release that speaks `v1beta1`. Upgrade with `--reset-then-reuse-values` (Helm 3.14 or later), which takes the new
chart's defaults and keeps the values that were set, or set `image.csiSnapshotterController.tag` to the new chart's.
Check afterward:

```bash
kubectl -n kube-system get deployment simplyblock-snapshot-controller     -o jsonpath='{.spec.template.spec.containers[0].image}{"
"}'
```

A controller left on 8.2 keeps working for as long as the CRDs serve `v1beta1`, and stops when a platform takes them
over at `v1`.

## A cluster that already stopped in the upgrade

The same: upgrade simplyblock. The operator migrates the CRDs, the `csi-snapshot-controller` operator's next apply
is accepted, and the upgrade continues without anything further. Expect a few minutes between `[v1]` and the cluster
operator leaving Degraded.

## CRDs that are not simplyblock's

`[v1beta1]` that stays, with this line in the operator log, means somebody else installed the CRDs:

```
a VolumeGroupSnapshot CRD stores a version older than v1 and was not installed by simplyblock; it is left to whoever installed it
```

That is theirs to migrate, with the same steps as above and the conversion of the contents included. A storage
version migration that only rewrites objects loses the members of every group snapshot content.

## What not to do

- **Do not delete the CRDs to get through the upgrade.** Deleting a CRD deletes every object of its kind, and a
  `VolumeGroupSnapshot` owns the `VolumeSnapshot` objects of its members: they go with it.
- **Do not set `storedVersions` by hand.** It is a statement about what etcd holds. Made while an object is still
  stored at `v1beta1`, it lets the platform drop that version, and the object can then be neither read nor deleted
  (`request to convert CR from an invalid group/version`).

## Limits

- **OpenShift 4.22 with TechPreview feature gates** applies the CRDs with `v1beta2` as the only version. CRDs that
  store `v1` are refused there for the same reason `v1beta1` ones are refused on 5.0. A TechPreview cluster cannot
  be upgraded, so this is not migrated around.
- **A snapshot controller of the earlier release still running** while the migration runs can write a content in the
  old shape. The operator converts contents on every pass for as long as `v1beta1` is served, so such a content is
  picked up on the next one.
- **Manifests written at `v1beta1` or `v1beta2`** keep working on CRDs simplyblock ships. On a platform that serves
  `v1` only they have to say `v1`.
