<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Test Plan: Node-Local Storage for the Control Plane

Related design: [`designs/design-controlplane-storage.md`](../designs/design-controlplane-storage.md)
Harness: [`test/framework`](../../../test/framework)

Scope: the `controlplane-storage` driver, the `atlas-lib/loopdev` package, and the ControlPlane reconciler's part of the design. fdb-kubernetes-operator, the prometheus-operator, external-provisioner, and the kubelet are dependencies: their behavior is an input here, faked at the boundary where a unit or integration test needs it.

Scenario IDs are permanent: `U-` unit (no cluster: pure functions, a temporary root directory, a scripted command runner, a fake `client.Client`), `L-` unit tests of the `atlas-lib` packages, `I-` integration (the ControlPlane reconcile loop against `envtest`), `E-` end-to-end (live cluster, real nodes), `M-` manual (needs a platform or failure injection the suites cannot provide yet). Types are `Positive`, `Negative`, `Boundary`, `Regression`. The `Test` column names the implementing function, or `—` when the scenario is not yet covered. Every `—` also appears in §8.

The design is a draft and nothing of it is implemented, so every row but those pinned to existing tests is uncovered.

**Selected axes:** storage-cluster topology as the number of nodes eligible for the control plane (1, 3, at least 5, and asymmetric free space), namespace scope (the control plane's namespace, any other, the plugin's own, and namespace deletion), object scale (0, 1, and several volumes per node), lifecycle (reboot, plugin restart, operator restart, node deletion, and upgrade), actor (scheduler, kubelet, a user creating a claim, and an administrator editing the class), backing (`LoopFile`, `Directory`), encryption (none, the `Secret` key store, a rotated KEK, and a lost KEK), and platform (vanilla Kubernetes or Talos, OpenShift, Amazon EKS, Google GKE, Azure AKS, Oracle OKE, and OpenShift on AWS).

**Excluded axes:** StorageCluster count, because the driver and the class serve the one control plane of a Kubernetes cluster and read no StorageCluster. Cross-cluster, because nothing in the design spans Kubernetes clusters. Failure domains, because the driver places nothing: FoundationDB's fault domain is the hostname, and the scheduler and fdb-kubernetes-operator decide placement as they do today. Component version skew beyond one row (E-09), because the plugin's image is derived from the operator's and the two roll together.

---

## 1. Unit Tests

The driver's services run against a temporary root directory and a scripted command runner, so what is asserted is the files created and the argv of `fallocate`, `mkfs.ext4`, `mount`, and the loop calls. The operator's builders and status derivation run against a fake `client.Client`. Numbering runs continuously across the groups below.

### Capacity and the Reserve (design §5.4)

File: `csi-driver/internal/controlplanestorage/capacity_test.go` (planned)

| #    | Scenario                                                                                                                            | Type     | Test                                              |
|------|-------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------|
| U-01 | Loop-file volumes only: `available = free − 15% of size`, and the loop files are not counted a second time                          | Positive | `TestAvailableDoesNotCountLoopFilesTwice`         |
| U-02 | Two directory volumes: their requested sizes are subtracted in full                                                                 | Positive | `TestAvailableSubtractsDirectoryVolumesInFull`    |
| U-03 | Empty root, no volumes: `available = free − reserve`                                                                                | Boundary | `TestAvailableOnAnEmptyRootIsFreeLessTheReserve`  |
| U-04 | A request exactly equal to `available` is accepted                                                                                  | Boundary | `TestARequestExactlyEqualToAvailableIsAdmitted`   |
| U-05 | A request one byte larger than `available` fails `ResourceExhausted`, and no file, directory, or metadata is created                | Boundary | `TestARequestBeyondAvailableCreatesNothing`       |
| U-06 | `free` below the reserve: `available` is zero, never negative, and every request is refused                                         | Boundary | `TestFreeBelowTheReserveOffersNothing`            |
| U-07 | `GetCapacity` returns `available` as both `available_capacity` and `maximum_volume_size`                                            | Positive | `TestGetCapacityReportsAvailableAsBothFields`     |
| U-08 | Two concurrent `CreateVolume` calls, each fitting alone but not together: exactly one succeeds, the other fails `ResourceExhausted` | Negative | `TestConcurrentCreatesCannotBothTakeTheLastSpace` |
| U-09 | `--reserve-percent` of 0 is accepted, and 100 or more, or a negative value, makes the binary exit at startup with the flag named    | Boundary | `TestReservePercentIsValidatedAtStartup`          |
### Backing Selection (design §5.3.3)

File: `csi-driver/internal/controlplanestorage/backing_test.go` (planned)

| #    | Scenario                                                                                                               | Type     | Test                                                  |
|------|------------------------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------------|
| U-10 | `/dev/loop-control` opens and `LOOP_CTL_GET_FREE` returns an index: `LoopFile`                                         | Positive | `TestTheProbeChoosesTheBacking`                       |
| U-11 | `/dev/loop-control` is missing: `Directory`, and the error is logged                                                   | Negative | `TestTheProbeChoosesTheBacking`                       |
| U-12 | `LOOP_CTL_GET_FREE` fails: `Directory`                                                                                 | Negative | `TestTheProbeChoosesTheBacking`                       |
| U-13 | The backing in the volume context and in the metadata file agree for both backings                                     | Positive | `TestTheVolumeContextAndTheMetadataAgreeOnTheBacking` |
| U-14 | The probe runs per call: a probe failing on one call and succeeding on the next yields `Directory` and then `LoopFile` | Boundary | `TestTheProbeRunsOnEveryCall`                         |
### CreateVolume and DeleteVolume (design §5.5)

File: `csi-driver/internal/controlplanestorage/controller_test.go` (planned)

| #     | Scenario                                                                                                                                                             | Type     | Test                                                 |
|-------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------------------------------------------------------|
| U-15  | Loop file: `fallocate` with the rounded size, `mkfs.ext4 -m 0` on the file, metadata written, topology segment set to the node                                       | Positive | `TestALoopFileIsAllocatedAndFormatted`               |
| U-16  | Directory: the directory and the metadata are created, nothing is formatted                                                                                          | Positive | `TestADirectoryVolumeIsCreatedAndNotFormatted`       |
| U-17  | Repeated call with an identical name and size: the existing volume is returned, and the runner records no second `fallocate` or `mkfs.ext4`                          | Negative | `TestARepeatedCreateReturnsTheExistingVolume`        |
| U-18  | Repeated call, same name, different size: `AlreadyExists`, the existing volume unchanged                                                                             | Negative | `TestARepeatedCreateWithAnotherSizeIsRefused`        |
| U-19  | Image present without metadata, left by an interrupted create: the image is removed and the volume created again                                                     | Negative | `TestAnImageWithoutMetadataIsRemovedAndCreatedAgain` |
| U-20  | Namespace equal to `--allowed-namespace`: accepted. Another namespace, or the parameter absent: `PermissionDenied`, and nothing created                              | Negative | `TestOnlyTheAllowedNamespaceMayCreate`               |
| U-21  | Block access type, or a multi-node access mode: `InvalidArgument`                                                                                                    | Negative | `TestBlockAndSharedAccessAreRefused`                 |
| U-22  | No `required_bytes`: `InvalidArgument`. A size of 4 KiB plus one byte rounds up to 8 KiB                                                                             | Boundary | `TestTheSizeIsRequiredAndRoundedToFourKiB`           |
| U-23  | `fallocate` fails with `ENOSPC`: the error is returned and the partial image is removed                                                                              | Negative | `TestAFailedAllocationLeavesNoImage`                 |
| U-24  | `mkfs.ext4` fails: the error is returned and the image is removed                                                                                                    | Negative | `TestAFailedFormatLeavesNoImage`                     |
| U-25  | `DeleteVolume` of an unattached loop file: the image and the metadata are removed                                                                                    | Positive | `TestDeletingAnUnattachedLoopFileRemovesIt`          |
| U-26  | `DeleteVolume` of a loop file still attached: `FailedPrecondition`, nothing removed                                                                                  | Negative | `TestDeletingAnAttachedLoopFileIsRefused`            |
| U-27  | `DeleteVolume` of a directory volume removes the directory and its contents                                                                                          | Positive | `TestDeletingADirectoryVolumeRemovesItsContents`     |
| U-28  | `DeleteVolume` of a volume that does not exist succeeds, with no runner call                                                                                         | Negative | `TestDeletingAVolumeThatDoesNotExistSucceeds`        |
| U-29  | The metadata file is written to a temporary name and renamed: an interrupted write leaves no partial metadata file                                                   | Negative | `TestAnInterruptedMetadataWriteLeavesNoPartialFile`  |
| U-112 | A volume ID that is not a plain name (`../etc`, `a/b`, a leading dot, empty) is refused with `InvalidArgument` by both calls, so nothing outside the root is touched | Negative | `TestAVolumeIDThatIsNotAPlainNameIsRefused`          |
### Node Service (design §5.3, §5.5)

File: `csi-driver/internal/controlplanestorage/node_test.go` (planned)

| #     | Scenario                                                                                                                                       | Type     | Test                                                |
|-------|------------------------------------------------------------------------------------------------------------------------------------------------|----------|-----------------------------------------------------|
| U-30  | `NodeStageVolume`, loop file, no device attached: attach with direct I/O and autoclear, mount ext4 at the staging path                         | Positive | `TestStagingALoopFileAttachesAndMountsIt`           |
| U-31  | `NodeStageVolume`, loop file, a device already attached to the file: that device is mounted, and no second attach is recorded                  | Negative | `TestStagingMountsTheDeviceAlreadyAttached`         |
| U-32  | `NodeStageVolume`, already mounted at the staging path: success, no runner call                                                                | Negative | `TestStagingWhatIsAlreadyMountedDoesNothing`        |
| U-33  | `NodeStageVolume`, loop file, no loop devices on the node: `FailedPrecondition` naming the cause                                               | Negative | `TestStagingALoopFileWithoutLoopDevicesFails`       |
| U-34  | `NodeStageVolume`, directory: success, no runner call                                                                                          | Positive | `TestStagingADirectoryDoesNothing`                  |
| U-35  | `NodePublishVolume` bind-mounts the staging path (loop file) or the directory (directory) onto the target path                                 | Positive | `TestPublishingBindMountsTheVolume`                 |
| U-36  | `NodePublishVolume` with the target already mounted: success, no runner call                                                                   | Negative | `TestPublishingWhatIsAlreadyMountedDoesNothing`     |
| U-37  | `NodeUnpublishVolume` and `NodeUnstageVolume` on a path that is not mounted: success                                                           | Negative | `TestUnmountingWhatIsNotMountedSucceeds`            |
| U-38  | `NodeGetVolumeStats` of a directory volume walks the directory at most once a minute: a second call within the minute returns the cached usage | Boundary | `TestADirectoryIsWalkedAtMostOnceAMinute`           |
| U-113 | `NodeUnpublishVolume` and `NodeUnstageVolume` unmount what is mounted, leaving no mount at the target or the staging path                      | Positive | `TestUnpublishingAndUnstagingUnmount`               |
| U-39  | `NodeGetInfo` returns the node name and the segment `topology.controlplane-storage.csi.simplyblock.io/node=<node>`                             | Positive | `TestTheDriverReportsItsNodeSegmentAndCapabilities` |
| U-40  | The advertised capabilities are exactly those of design §5.7: no expansion, snapshot, or clone capability                                      | Negative | `TestTheDriverReportsItsNodeSegmentAndCapabilities` |
### Class Choice (design §6.6)

File: `operator/internal/controllers/controlplane/controlplane_storage_test.go` (planned), and the existing `prerequisites_eks_test.go` and `install_test.go`

| #    | Scenario                                                                                                                                                       | Type     | Test                                                                                                                                          |
|------|----------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|-----------------------------------------------------------------------------------------------------------------------------------------------|
| U-41 | `spec.source.local.foundationDB.storageClassName` set: it is used, and `status.storageClassName` is not written                                                | Positive | `TestAClassAlreadyDecidedIsNotChosenAgain`                                                                                                    |
| U-42 | `status.storageClassName` set: it is used                                                                                                                      | Positive | `TestAClassAlreadyDecidedIsNotChosenAgain`                                                                                                    |
| U-43 | Fresh install on a platform without a block-storage driver (vanilla, Talos, OpenShift on bare metal): `simplyblock-controlplane-storage` is recorded in status | Positive | `TestTheAllowlistChoosesThePlatformsClass`                                                                                                    |
| U-44 | Fresh install on EKS: gp3 is chosen and the driver's objects are not applied                                                                                   | Negative | `TestEKSWantsTheEBSDriverAndAGP3ClassInsteadOfLocalPath`, `TestTheEBSClassIsChosenOnlyOnEKSBeforeTheDatabaseExists`, `TestEKSKeepsItsGP3Path` |
| U-45 | `FoundationDBCluster` exists and no class is set anywhere: nothing is recorded, and the claim templates keep naming no class                                   | Negative | `TestAnUnsetStorageClassIsAbsentRatherThanEmpty`, `TestAClassAlreadyDecidedIsNotChosenAgain`                                                  |
| U-46 | The spec names `simplyblock-controlplane-storage`: the driver's objects are applied                                                                            | Positive | `TestOnlyTheLocalClassBringsTheDriver`                                                                                                        |
| U-47 | The spec names another class: the driver's objects are not applied, and no object of the driver is read or written                                             | Negative | `TestOnlyTheLocalClassBringsTheDriver`                                                                                                        |
### Driver Objects and Placement (design §6.1 to §6.5)

File: `operator/internal/controllers/controlplane/controlplane_storage_test.go` (planned)

| #         | Scenario                                                                                                                                                           | Type                | Test                                                                                |
|-----------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------|-------------------------------------------------------------------------------------|
| U-48      | Both placements set: the DaemonSet carries a required node affinity with one term per placement and the holders' term                                              | Positive            | `TestThePluginRunsWhereEitherPlacementRuns`                                         |
| U-49      | One of the two selectors empty, or both: no node affinity is set                                                                                                   | Boundary            | `TestAnUnconstrainedPlacementPlacesThePluginEverywhere`                             |
| U-50      | The holders share one term on the holder label, and no term names a node                                                                                           | Boundary            | `TestNodesHoldingVolumesKeepThePlugin`                                              |
| U-51      | Tolerations are the union of both lists, with duplicates removed                                                                                                   | Positive            | `TestThePluginToleratesBothPlacements`                                              |
| U-52      | Plugin container privileged with Bidirectional kubelet mounts and the host's `/dev`, sidecars unprivileged, priority `system-node-critical`                        | Positive            | `TestOnlyThePluginContainerIsPrivileged`                                            |
| U-53      | Plugin arguments: `--allowed-namespace` is the ControlPlane's namespace, `--reserve-percent=15`, `--root` the fixed path                                           | Positive            | `TestThePluginIsConfiguredForTheControlPlane`                                       |
| U-54      | Image is the operator's `spdkcsi` sibling with entrypoint `/app/controlplane-storage`. Without the operator's image variable the step fails with that cause        | Negative            | `TestThePluginImageIsTheOperatorsDriverSibling`                                     |
| ~~U-55~~  | Namespace carries the privileged enforcement label. Withdrawn: the plugin runs in the control plane's namespace (U-131)                                            | —                   | —                                                                                   |
| U-56      | The CSIDriver's spec is the one of design §6.3                                                                                                                     | Positive            | `TestTheCSIDriverIsTheDesigns`                                                      |
| U-57      | The StorageClass is `WaitForFirstConsumer`, `Delete`, not expandable, and carries no default annotation                                                            | Positive            | `TestTheClassIsLocalAndNeverDefault`                                                |
| U-58      | A default-class annotation added to the class by someone else is removed on the next pass                                                                          | Negative            | `TestADefaultMarkOnTheClassIsRemoved`                                               |
| U-59      | The policy binding's `namespaceSelector` excludes the ControlPlane's namespace and no other                                                                        | Positive            | `TestThePolicyExemptsOnlyTheControlPlanesNamespace`                                 |
| U-60      | The SCC RoleBinding is built on OpenShift only                                                                                                                     | Negative            | `TestTheSCCBindingIsBuiltOnOpenShiftOnly`                                           |
| ~~U-114~~ | The operator's own grant in the plugin's namespace. Withdrawn: the operator writes the plugin's DaemonSet with the grant it holds in its namespace (U-131)         | —                   | —                                                                                   |
| U-115     | The objects are applied namespace first, the operator's grant before the DaemonSet, and the policy before the class                                                | Positive            | `TestThePolicyIsAppliedBeforeTheClass`                                              |
| U-116     | The steady state re-applies the driver's objects while its class is in use, and neither reads its volumes nor writes its objects for another class or none         | Positive + Negative | `TestSteadyStateReappliesTheDriverOnlyForItsClass`                                  |
| U-117     | A node holding a volume of the driver is labeled as a holder, read from the PV's node affinity, and the DaemonSet selects the label                                | Positive            | `TestTheDriversVolumesPlaceThePlugin`                                               |
| U-229     | A holder that a placement already selects is labeled as well                                                                                                       | Positive            | `TestAHolderThePlacementSelectsIsLabeledToo`                                        |
| U-230     | A first volume on a node leaves the plugin's pod template unchanged                                                                                                | Regression          | `TestHoldersComeAndGoWithoutAChangeToThePlugin`                                     |
| U-231     | The holder label stays while a volume is left on the node and comes off with the last                                                                              | Positive + Negative | `TestTheHolderLabelComesOffWithTheLastVolume`                                       |
| U-232     | A holder outside both placements that cannot be labeled leaves the DaemonSet unwritten, and the rest of the driver is applied                                      | Negative            | `TestAHolderThatCannotBeLabeledHoldsThePluginBack`                                  |
| U-233     | A holder whose Node is gone is passed over and the driver is still applied                                                                                         | Boundary            | `TestAHolderWhoseNodeIsGoneIsPassedOver`                                            |
| U-234     | A volume of another driver labels no node                                                                                                                          | Negative            | `TestAnotherDriversVolumeMakesNoHolder`                                             |
| U-235     | Only a holder label put on or taken off, or a Node appearing with it, reaches the control plane, and no Node event reads the volumes                               | Positive + Negative | `TestOnlyAChangedHolderLabelReachesTheControlPlane`                                 |
| U-236     | A control plane on a platform class is not woken for a holder                                                                                                      | Negative            | `TestAPlatformClassIsNotWokenForAHolder`                                            |
| U-237     | A PV of the driver that is created or deleted reaches the control plane. Another driver's PV and an update do not                                                  | Positive + Negative | `TestAVolumeOfTheDriverReachesTheControlPlane`                                      |
| U-238     | A holder a placement selects, or one of an unconstrained placement, that cannot be labeled does not end the pass                                                   | Boundary            | `TestAHolderThePluginReachesAnywayDoesNotHoldThePassBack`                           |
| U-239     | The holder label stays while a pod that has not ended names a claim of the class, or a gone claim in the control plane's namespace. An ended pod and a gone claim elsewhere hold nothing | Positive + Negative | `TestTheHolderLabelStaysWhileAPodStillUsesAVolume`                                  |
| U-240     | A steady-state pass with a holder it cannot label applies the database and the API, writes no DaemonSet, and returns the failure                                                         | Negative            | `TestAHolderThatCannotBeLabeledDoesNotStopTheSteadyStatePass`                       |
| U-241     | The pods are listed once in a pass where a label may come off, and not at all otherwise                                                                                                  | Boundary            | `TestAPassWithNoFormerHolderReadsNoPods`                                            |
| ~~U-118~~ | Objects in the plugin's namespace carry no cross-namespace owner reference. Withdrawn: superseded by U-132                                                         | —                   | —                                                                                   |
| U-119     | The steady state publishes `status.localStorage` and the `controlplane-storage` component while the driver's class is in use, and neither for another class        | Positive + Negative | `TestSteadyStatePublishesLocalStorage`                                              |
| U-120     | The three `simplyblock_controlplane_storage_*` metrics carry the labels of design §9 and the counts of the pass                                                    | Positive            | `TestTheDriversMetricsCarryTheirLabels`                                             |
| U-121     | A directory volume is announced with `ControlPlaneVolumeUnbounded` once per operator process, however many passes see it                                           | Boundary            | `TestAnUnboundedVolumeIsAnnouncedOncePerProcess`                                    |
| U-122     | The plugin's ClusterRole grants `update` on claims, which external-provisioner needs to send a claim a node refused for capacity back to the scheduler             | Positive            | `TestThePluginCanSendAClaimBackToTheScheduler`                                      |
| U-123     | The manager role grants `patch` and `delete` on PersistentVolumes, and exactly `get`, `create`, and `patch` on namespaces and the admission policy kinds           | Positive + Negative | `TestTheManagerCanRemoveAnOrphanedVolume, TestTheLocalStorageObjectsAreOnlyApplied` |
| U-124     | Holes a trim punched in a LoopFile image stay promised: `available` falls by the bytes the image does not occupy                                                   | Regression          | `TestHolesInALoopFileStayPromised`                                                  |
| U-125     | A LoopFile image is formatted with `-E nodiscard`, so mke2fs does not punch out the space `fallocate` reserved                                                     | Regression          | `TestALoopFileIsAllocatedAndFormatted`                                              |
| U-126     | A Directory volume's bind mount, which a device-number check misses on kernels before 5.8, is found in the mount table and unmounted on unpublish                  | Regression          | `TestABindMountOnTheSameFilesystemIsUnpublished`                                    |
| U-127     | The plugin mounts the host's `/etc` as an existing directory and nothing below it, so no missing host path is created on a read-only `/etc`                        | Regression          | `TestThePluginMountsTheHostsEtcAndNothingBelowIt`                                   |
| U-128     | A host without `/etc/modprobe.d`: `modprobe loop` runs without `-C`, and the volume gets `LoopFile`                                                                | Boundary            | `TestModprobeRunsPlainWithoutAHostConfiguration`                                    |
| U-129     | The plugin container is pulled with the ControlPlane's `spec.source.local.imagePullPolicy`, for both `Always` and `IfNotPresent`                                   | Regression          | `TestThePluginIsPulledLikeTheControlPlane`                                          |
| U-130     | An install in `AwaitingStorage` whose plugin DaemonSet is stale gets the current DaemonSet applied on the next pass, and keeps waiting while no plugin is ready    | Regression          | `TestAwaitingStorageRepairsAStalePlugin`                                            |
| U-131     | Every namespaced object of the driver is in the ControlPlane's namespace, no Namespace is applied, and no RoleBinding binds anyone but the plugin's ServiceAccount | Positive            | `TestThePluginRunsInTheControlPlanesNamespace`                                      |
| U-132     | The plugin's DaemonSet in the ControlPlane's namespace carries the managed-by label and no owner reference, so deleting the ControlPlane does not collect it       | Positive            | `TestTheLocalClassIsRecordedAndItsDriverApplied`                                    |
### Status and Orphaned PVs (design §4.2, §6.8)

File: `operator/internal/controllers/controlplane/controlplane_storage_test.go` (planned)

| #    | Scenario                                                                                                                                 | Type     | Test                                            |
|------|------------------------------------------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------|
| U-61 | No PVs of the driver: `status.localStorage.unboundedNodes` is empty                                                                      | Boundary | `TestUnboundedNodesAreTheDirectoryVolumesNodes` |
| U-62 | A directory PV on node B and a loop-file PV on node A: `unboundedNodes` is `[B]`                                                         | Positive | `TestUnboundedNodesAreTheDirectoryVolumesNodes` |
| U-63 | Two directory PVs on one node: the node is listed once, and the list is sorted                                                           | Boundary | `TestUnboundedNodesAreTheDirectoryVolumesNodes` |
| U-64 | PVs of other drivers are ignored, even with the backing attribute set                                                                    | Negative | `TestUnboundedNodesAreTheDirectoryVolumesNodes` |
| U-65 | Component `controlplane-storage` at zero ready makes the control plane Degraded, not Unavailable                                         | Boundary | `TestAPluginAtZeroDegradesTheControlPlane`      |
| U-66 | A `Released` PV whose node has no `Node` object: the finalizer is removed, the PV deleted, and `ControlPlaneVolumeOrphanRemoved` emitted | Positive | `TestAReleasedVolumeOfAGoneNodeIsRemoved`       |
| U-67 | The node exists but is `NotReady`: the PV is untouched, with no write recorded by the fake client                                        | Negative | `TestVolumesThatMayStillServeAreLeftAlone`      |
| U-68 | The node is gone but the PV is `Bound`: untouched                                                                                        | Negative | `TestVolumesThatMayStillServeAreLeftAlone`      |
| U-69 | A PV of another driver whose node is gone: untouched                                                                                     | Negative | `TestVolumesThatMayStillServeAreLeftAlone`      |
### local-path Retirement (design §4.3, §11)

File: `operator/internal/controllers/controlplane/prerequisites_test.go`

| #    | Scenario                                                                                                                                                   | Type       | Test                                                    |
|------|------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|---------------------------------------------------------|
| U-70 | A fresh install never installs local-path-provisioner. `TestMissingPrerequisitesAreInstalledByDefault` asserts the opposite today and is rewritten to this | Regression | `TestMissingPrerequisitesAreInstalledByDefault`         |
| U-71 | A local-path-provisioner the operator installed, a PV of `rancher.io/local-path`, and the flag on: it is upgraded                                          | Positive   | `TestAnInstalledLocalPathIsUpgradedWhileItHoldsVolumes` |
| U-72 | The last PV of `rancher.io/local-path` is gone: no further upgrade, and `LocalPathProvisionerReleased` is emitted once                                     | Boundary   | `TestLocalPathIsReleasedWithItsLastVolume`              |
| U-73 | The flag off: an operator-installed local-path-provisioner is neither upgraded nor touched                                                                 | Negative   | `TestLocalPathIsLeftAloneWhenItIsNotOurs`               |
| U-74 | An existing install whose claims name no class, and no `rancher.io/local-path` class: `LocalPathProvisionerMissing`, nothing installed                     | Negative   | `TestAMissingLocalPathIsReportedAndNotInstalled`        |
| U-75 | A local-path-provisioner without the operator's installed-by label is never upgraded, whatever the flag says                                               | Negative   | `TestLocalPathIsLeftAloneWhenItIsNotOurs`               |
### Platform Storage (design §6.6)

File: `operator/internal/controllers/controlplane/controlplane_storage_test.go` (planned)

| #        | Scenario                                                                                                                                                                                                 | Type     | Test                                       |
|----------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------|
| U-76     | GKE with `standard-rwo` of `pd.csi.storage.gke.io` as the default class: it is recorded, and no object of this driver is built                                                                           | Positive | `TestTheAllowlistChoosesThePlatformsClass` |
| U-77     | AKS whose default class is of another driver, with `managed-csi` present: `managed-csi` is recorded                                                                                                      | Boundary | `TestTheAllowlistChoosesThePlatformsClass` |
| U-78     | OKE: `oci-bv` is recorded                                                                                                                                                                                | Positive | `TestTheAllowlistChoosesThePlatformsClass` |
| ~~U-79~~ | ~~A vanilla distribution whose default class is provisioned by `ebs.csi.aws.com`: the default class is recorded~~ Superseded by U-104 and U-106: the platform class comes from the environment allowlist | —        | —                                          |
| U-80     | A vanilla distribution whose default class is of a driver outside the table (Longhorn): `simplyblock-controlplane-storage` is recorded                                                                   | Negative | `TestTheAllowlistChoosesThePlatformsClass` |
| U-81     | GKE with no class of `pd.csi.storage.gke.io`: `simplyblock-controlplane-storage` is recorded                                                                                                             | Negative | `TestTheAllowlistChoosesThePlatformsClass` |
| U-82     | Two default classes: the most recently created one decides                                                                                                                                               | Boundary | `TestTheAllowlistChoosesThePlatformsClass` |
| U-83     | No default class and a vanilla distribution: `simplyblock-controlplane-storage` is recorded                                                                                                              | Boundary | `TestTheAllowlistChoosesThePlatformsClass` |
### Install Steps (design §6.9)

File: `operator/internal/controllers/controlplane/graphs_test.go` and `controlplane_storage_test.go` (planned)

| #    | Scenario                                                                                                                                | Type     | Test                                                                 |
|------|-----------------------------------------------------------------------------------------------------------------------------------------|----------|----------------------------------------------------------------------|
| U-84 | The installation graph starts at `ApplyingStorage` and runs `AwaitingStorage` before `ApplyingFoundationDB`, one successor each         | Positive | `TestTheInstallBeginsWithStorage`, `TestTheInstallationGraphIsALine` |
| U-85 | `ApplyingStorage` with a platform class: the class is recorded, and the fake client records no write of a driver object                 | Negative | `TestAPlatformClassIsRecordedAndNothingOfTheDriverWritten`           |
| U-86 | `AwaitingStorage` with a platform class finishes on its first pass, reading no DaemonSet                                                | Negative | `TestAPlatformClassIsNotWaitedOn`                                    |
| U-87 | `AwaitingStorage` holds while `numberReady` is below `min(desiredNumberScheduled, coordinators + 1)`, and the message names both counts | Negative | `TestAwaitingStorageCountsReadyPlugins`                              |
| U-88 | `numberReady` exactly equal to the needed count, with capacity published: the step finishes                                             | Boundary | `TestAwaitingStorageCountsReadyPlugins`                              |
| U-89 | One eligible node: a single ready plugin pod suffices                                                                                   | Boundary | `TestAwaitingStorageCountsReadyPlugins`                              |
| U-90 | `desiredNumberScheduled` of zero: the step holds and names the placement                                                                | Negative | `TestAwaitingStorageCountsReadyPlugins`                              |
| U-91 | Fewer nodes than needed publish capacity of at least 10G: the step holds and names how many have room. A node at exactly 10G counts     | Boundary | `TestAwaitingStorageCountsReadyPlugins`                              |
| U-92 | Recorded at `ApplyingFoundationDB` with no `FoundationDBCluster` and no class: the machine moves back to `ApplyingStorage`              | Positive | `TestAnInterruptedInstallChoosesItsClassFirst`                       |
| U-93 | Recorded at `ApplyingFoundationDB` with the `FoundationDBCluster` present: the step is kept                                             | Negative | `TestAnInstallWithADatabaseKeepsItsStep`                             |
| U-94 | The two new steps carry the 10 and 15 minute budgets in `installStepBudgets`                                                            | Positive | `TestTheStorageStepsCarryTheirBudgets`                               |
### Reserve Configuration (design §4.5, §5.4)

File: `operator/internal/controllers/controlplane/controlplane_storage_test.go` (planned), and a `helm template` render of the chart

| #    | Scenario                                                                                                         | Type     | Test                                                      |
|------|------------------------------------------------------------------------------------------------------------------|----------|-----------------------------------------------------------|
| U-95 | `reservePercent` reaches the plugin as `--reserve-percent`, and an unset field gives `15`                        | Positive | `TestThePluginIsConfiguredForTheControlPlane`             |
| U-96 | A changed `reservePercent` changes the DaemonSet's argument, and nothing else in the pod template                | Positive | `TestAChangedReserveChangesOnlyTheArgument`               |
| U-97 | The chart renders `controlplane.localStorage.reservePercent` into the ControlPlane, and its default renders `15` | Positive | `helm-charts/scripts/test-controlplane-storage-values.sh` |
### Loop Detection and SELinux (design §5.3.2, §5.3.3)

File: `csi-driver/internal/controlplanestorage/backing_test.go` (planned)

| #     | Scenario                                                                                                                                | Type                | Test                                          |
|-------|-----------------------------------------------------------------------------------------------------------------------------------------|---------------------|-----------------------------------------------|
| U-98  | `/sys/module/loop` exists: no `modprobe` is run, as the runner's call count shows                                                       | Negative            | `TestALoadedModuleIsNotLoadedAgain`           |
| U-99  | `/sys/module/loop` absent, `modprobe loop` succeeds and the module appears: `LoopFile`                                                  | Positive            | `TestAnUnloadedModuleIsLoaded`                |
| U-100 | `/sys/module/loop` absent and `modprobe loop` fails: `Directory`, with the failing step logged                                          | Negative            | `TestAModuleThatWillNotLoadGivesADirectory`   |
| U-101 | `modprobe loop` exits zero but `/sys/module/loop` is still absent: `Directory`                                                          | Boundary            | `TestAModuleThatDoesNotAppearGivesADirectory` |
| U-109 | The host's `/etc/modprobe.d` refuses `loop`: `modprobe -C` is run with the host's configuration, fails, and the volume gets `Directory` | Negative            | `TestTheHostsModprobeConfigurationIsObeyed`   |
| U-102 | SELinux enforcing: a directory volume is labeled `container_file_t`. Permissive, or no `/sys/fs/selinux`: no label call is made         | Positive + Negative | `TestADirectoryIsLabeledOnAnEnforcingNode`    |
| U-103 | A loop-file volume is never labeled by the driver                                                                                       | Negative            | `TestALoopFileIsNeverLabeled`                 |
### Environment Allowlist (design §6.6)

File: `operator/internal/controllers/controlplane/controlplane_storage_test.go` (planned)

| #     | Scenario                                                                                                                                             | Type     | Test                                       |
|-------|------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------|
| U-104 | OpenShift with provider `aws` and the default class `gp3-csi` of `ebs.csi.aws.com`: it is recorded                                                   | Positive | `TestTheAllowlistChoosesThePlatformsClass` |
| U-105 | OpenShift with provider `gce`, a default class of another driver, and `standard-csi` present: `standard-csi` is recorded                             | Positive | `TestTheAllowlistChoosesThePlatformsClass` |
| U-106 | A vanilla distribution with provider `aws` and a default class of `ebs.csi.aws.com`: not allowlisted, `simplyblock-controlplane-storage` is recorded | Negative | `TestTheAllowlistChoosesThePlatformsClass` |
| U-107 | OpenShift without a provider (bare metal): `simplyblock-controlplane-storage` is recorded                                                            | Negative | `TestTheAllowlistChoosesThePlatformsClass` |
| U-108 | EKS whose nodes carry no `providerID`: not allowlisted, `simplyblock-controlplane-storage` is recorded                                               | Boundary | `TestTheAllowlistChoosesThePlatformsClass` |
### Identity and Configuration (design §5.1, §5.2, §5.7)

File: `csi-driver/internal/controlplanestorage/capacity_test.go`

| #         | Scenario                                                                                                                        | Type     | Test                                          |
|-----------|---------------------------------------------------------------------------------------------------------------------------------|----------|-----------------------------------------------|
| ~~U-110~~ | ~~`NodeGetInfo` reports the node as its own segment, and the capabilities are those of design §5.7~~ Duplicate of U-39 and U-40 | —        | —                                             |
| U-111     | Without `--node-id`, `--root`, or `--allowed-namespace` the binary exits at startup naming the missing flag                     | Negative | `TestValidateRequiresTheNodeRootAndNamespace` |

### Volumes No PV Describes (design §5.8)

File: `csi-driver/internal/controlplanestorage/sweep_test.go`

| #     | Scenario                                                                                                                                              | Type       | Test                                            |
|-------|-------------------------------------------------------------------------------------------------------------------------------------------------------|------------|-------------------------------------------------|
| U-133 | A `LoopFile` volume older than ten minutes with no PV: its image and metadata are deleted, and one `ControlPlaneVolumeLeftoverDeleted` event names it | Positive   | `TestTheSweepDeletesAVolumeNoPVDescribes`       |
| U-134 | A `Directory` volume older than ten minutes with no PV: its directory and metadata are deleted                                                        | Positive   | `TestTheSweepDeletesAVolumeNoPVDescribes`       |
| U-135 | A volume whose PV names this node is kept, its files unchanged and no event emitted                                                                   | Negative   | `TestTheSweepKeepsAVolumeItsPVPlacesHere`       |
| U-136 | A volume whose PV names another node is deleted                                                                                                       | Positive   | `TestTheSweepDeletesAVolumeWhosePVIsElsewhere`  |
| U-137 | A PV of another driver whose volume handle matches does not keep the volume                                                                           | Negative   | `TestTheSweepReadsOnlyThisDriversPVs`           |
| U-138 | A volume whose metadata is five minutes old and has no PV is kept                                                                                     | Negative   | `TestTheSweepWaitsOutTheGracePeriod`            |
| U-139 | A volume whose metadata is exactly ten minutes old is kept, and one a second older is deleted                                                         | Boundary   | `TestTheSweepWaitsOutTheGracePeriod`            |
| U-140 | A `LoopFile` volume with no PV whose image is attached to a loop device is kept                                                                       | Negative   | `TestTheSweepKeepsAVolumeInUse`                 |
| U-141 | A `Directory` volume with no PV whose directory is the source of a bind mount is kept                                                                 | Negative   | `TestTheSweepKeepsAVolumeInUse`                 |
| U-142 | The PV list fails: no volume is deleted and the sweep returns the error                                                                               | Negative   | `TestTheSweepDeletesNothingWithoutThePVList`    |
| U-143 | An image under the root without a metadata file is left alone                                                                                         | Negative   | `TestTheSweepLeavesAnImageWithoutMetadata`      |
| U-144 | An empty root, and a root whose every volume has a PV here: the sweep deletes nothing and emits nothing                                               | Boundary   | `TestTheSweepKeepsAVolumeItsPVPlacesHere`       |
| U-145 | After a `Directory` volume is swept, the node's available capacity grows by its size                                                                  | Positive   | `TestTheSweepReturnsTheCapacity`                |
| U-146 | A volume with no PV whose claim (the UID its name carries) still exists is kept, and one whose claim is gone is deleted                               | Negative   | `TestTheSweepKeepsAVolumeWhoseClaimExists`      |
| U-147 | A repeated `CreateVolume` for an existing volume restarts its grace period, so a sweep right after it deletes nothing                                 | Regression | `TestARepeatedCreateRestartsTheGracePeriod`     |
| U-148 | The claim list fails: no volume is deleted and the sweep returns the error                                                                            | Negative   | `TestTheSweepDeletesNothingWithoutTheClaimList` |

### Encrypted Volumes (design §5.4, §5.9.1, §5.9.2)

File: `csi-driver/internal/controlplanestorage/encryption_test.go`

| #     | Scenario                                                                                                                                                                                                                                                                                                                                          | Type       | Test                                               |
|-------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|----------------------------------------------------|
| U-149 | With `--key-store Secret`, `CreateVolume` allocates the size plus 16 MiB, runs `luksFormat` with `aes-xts-plain64`, a 512-bit key, PBKDF2 at 1000 iterations, and offset 32768 with the 64-byte volume key on standard input, runs `mkfs.ext4` on the mapping, closes it, and writes metadata whose wrapped key unwraps to the key formatted with | Positive   | `TestCreateVolumeEncryptsWithAKeyStore`            |
| U-150 | Without `--key-store`, `CreateVolume` runs no `cryptsetup` and the metadata carries no encryption                                                                                                                                                                                                                                                 | Negative   | `TestCreateVolumeWithoutAKeyStoreRunsNoCryptsetup` |
| U-151 | Encryption on a node without loop devices: `FailedPrecondition`, and no image, directory, or metadata exists                                                                                                                                                                                                                                      | Negative   | `TestEncryptionRefusesANodeWithoutLoopDevices`     |
| U-152 | Encryption with `/sys/module/dm_crypt` absent and `modprobe dm_crypt` failing: `FailedPrecondition` naming `dm_crypt`, and nothing is created                                                                                                                                                                                                     | Negative   | `TestEncryptionRefusesANodeWithoutDMCrypt`         |
| U-153 | `luksFormat` fails: `Internal` with its output, and neither the image nor metadata remains                                                                                                                                                                                                                                                        | Negative   | `TestAFailedLuksFormatLeavesNoVolume`              |
| U-154 | `NodeStageVolume` of an encrypted volume attaches the image, opens `controlplane-storage-<volume>` with the unwrapped key on standard input, and mounts the mapping at the staging path                                                                                                                                                           | Positive   | `TestStageOpensTheMappingAndMountsIt`              |
| U-155 | The mapping is already open: no `cryptsetup open` runs, and the mapping is mounted                                                                                                                                                                                                                                                                | Boundary   | `TestStageUsesAnOpenMapping`                       |
| U-156 | The key store cannot read its Secret: `Unavailable`, no mapping is opened, and nothing is mounted                                                                                                                                                                                                                                                 | Negative   | `TestStageWithoutTheKeyIsUnavailable`              |
| U-157 | The metadata names a key store the plugin does not run: `FailedPrecondition` naming it                                                                                                                                                                                                                                                            | Negative   | `TestStageRefusesAnUnknownKeyStore`                |
| U-158 | `NodeUnstageVolume` unmounts and then closes an open mapping. A repeated call, with nothing mounted and no mapping, succeeds and runs nothing                                                                                                                                                                                                     | Positive   | `TestUnstageClosesTheMapping`                      |
| U-159 | `DeleteVolume` of an encrypted volume zeroes the image's first 16 MiB before removing it, as a hard link to the image shows, then removes the metadata                                                                                                                                                                                            | Positive   | `TestDeleteZeroesTheHeaderBeforeRemoving`          |
| U-160 | `DeleteVolume` of an encrypted volume whose image is attached: `FailedPrecondition`, and the header is intact                                                                                                                                                                                                                                     | Negative   | `TestDeleteRefusesAnOpenEncryptedVolume`           |
| U-161 | An encrypted volume's 16 MiB header counts against capacity: a request that fits only without the header is refused with `ResourceExhausted`                                                                                                                                                                                                      | Boundary   | `TestTheHeaderCountsAgainstCapacity`               |
| U-162 | The sweep zeroes an encrypted volume's header before removing it                                                                                                                                                                                                                                                                                  | Positive   | `TestTheSweepZeroesTheHeader`                      |
| U-176 | A create interrupted with its mapping open, by a plugin that died or by a call canceled during `mkfs`, leaves no mapping open once the retry has run, and the retry closes the leftover before it formats again                                                                                                                                   | Regression | `TestARetriedCreateClosesTheMappingItLeftOpen`     |
| U-177 | A stage that opened the mapping and then failed to mount closes the mapping before it returns                                                                                                                                                                                                                                                     | Regression | `TestAFailedStageMountClosesTheMapping`            |
| U-178 | A stage on a node where `dm_crypt` is not loaded runs `modprobe` before it opens the mapping                                                                                                                                                                                                                                                      | Regression | `TestStageLoadsDMCrypt`                            |
| U-180 | With `--key-store` set, `GetCapacity` reports the available bytes less the header as the largest volume, and a volume of exactly that size is created                                                                                                                                                                                             | Boundary   | `TestGetCapacityLeavesRoomForTheHeader`            |
| U-182 | With a recovery key, `CreateVolume` records a recovery copy under its ID that the private half opens to the key the volume was formatted with                                                                                                                                                                                                     | Positive   | `TestCreateVolumeRecordsARecoveryCopy`             |
| U-183 | Without a recovery key, `CreateVolume` records no recovery copy                                                                                                                                                                                                                                                                                   | Negative   | `TestCreateVolumeWithoutARecoveryKeyRecordsNoCopy` |

### Key Store (design §5.9.3)

File: `csi-driver/internal/controlplanestorage/keystore_test.go`

| #     | Scenario                                                                                                                                                                            | Type       | Test                                            |
|-------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|-------------------------------------------------|
| U-163 | `NewKey` returns 64 bytes and a wrapped key naming the store and the KEK's ID, and `Key` unwraps it to the same bytes                                                               | Positive   | `TestSecretKeyStoreRoundTrip`                   |
| U-164 | A wrapped key presented for another volume's name is refused                                                                                                                        | Negative   | `TestSecretKeyStoreBindsTheKeyToItsVolume`      |
| U-165 | With KEKs of versions 1 and 2, `NewKey` wraps under version 2, and a key wrapped under version 1 still unwraps                                                                      | Positive   | `TestSecretKeyStoreWrapsUnderTheNewestKEK`      |
| U-166 | A key ID the cached Secret lacks makes the store read the Secret once more, and still missing, `Key` fails with `FailedPrecondition` naming the ID                                  | Negative   | `TestSecretKeyStoreRereadsForAnUnknownKeyID`    |
| U-167 | After the first read, `Key` succeeds while the Secret cannot be read                                                                                                                | Positive   | `TestSecretKeyStoreServesFromMemory`            |
| U-168 | A missing Secret, an empty one, or one whose only entry is a KEK that is not 32 bytes or an ID without a version: `NewKey` fails and returns no key                                 | Negative   | `TestSecretKeyStoreRefusesABadSecret`           |
| U-169 | A wrapped key whose ciphertext was altered by one bit is refused                                                                                                                    | Negative   | `TestSecretKeyStoreRefusesATamperedKey`         |
| U-179 | An entry that is no KEK, by its ID or its length, is skipped beside a valid one, which still wraps and unwraps, and a key naming the skipped entry fails with `FailedPrecondition`  | Regression | `TestSecretKeyStoreSkipsAMalformedEntry`        |
| U-199 | `Rewrap` moves a key under the newest KEK, which opens it to the same key, and reports no change once it is there                                                                   | Positive   | `TestSecretKeyStoreRewrapsUnderTheNewestKEK`    |
| U-200 | `Wrap` wraps a key the store did not create under the newest KEK, bound to its volume                                                                                               | Positive   | `TestSecretKeyStoreWrapsAnOutsideKey`           |
| U-207 | `Holds` answers true for an entry in the Secret, valid or malformed, and for another store's wrap, false for a key ID the Secret lacks, and an error when the Secret cannot be read | Positive   | `TestSecretKeyStoreHoldsOnlyTheKEKsOfItsSecret` |

### Key-Encryption Key (design §4.6, §6.10, §7.3)

File: `operator/internal/controllers/controlplane/controlplane_storage_test.go`, and a `helm template` render of the chart

| #     | Scenario                                                                                                                                                                                   | Type       | Test                                                      |
|-------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|-----------------------------------------------------------|
| U-170 | With `keyStore: Secret`, the reconciler creates `simplyblock-controlplane-storage-kek` with one 32-byte entry whose ID is `1-` and eight hexadecimal digits, and the storage labels        | Positive   | `TestTheKEKSecretIsCreatedOnce`                           |
| U-171 | An existing KEK Secret is never changed, whatever it holds                                                                                                                                 | Negative   | `TestTheKEKSecretIsCreatedOnce`                           |
| U-172 | Without `encryption`, no KEK Secret is created                                                                                                                                             | Negative   | `TestNoKEKSecretWithoutEncryption`                        |
| U-173 | The plugin's arguments carry `--key-store=Secret` with encryption and no `--key-store` without it, and `--kek-secret` in both cases                                                        | Positive   | `TestThePluginArgsCarryTheKeyStore`                       |
| U-174 | The plugin's Role grants `get` on `secrets` for the KEK Secret's and the recovery Secret's names only, and no other verb on any Secret                                                     | Positive   | `TestThePluginReadsOnlyTheKeySecrets`                     |
| U-175 | The chart renders `controlplane.localStorage.encryption.keyStore` into the ControlPlane, and renders no `encryption` block when it is unset                                                | Positive   | `helm-charts/scripts/test-controlplane-storage-values.sh` |
| U-181 | The KEK Secret does not carry `storage.simplyblock.io/managed-by`, which marks an object the operator may delete                                                                           | Regression | `TestTheKEKSecretIsCreatedOnce`                           |
| U-201 | The plugin gets `--recovery-secret` always and `--recovery-key` only when `recoveryKey` is set                                                                                             | Positive   | `TestThePluginArgsCarryTheRecoveryKey`                    |
| U-202 | The chart renders `controlplane.localStorage.encryption.recoveryKey`, renders none when it is unset, and fails to render it without a `keyStore` or at another length than 1624 characters | Positive   | `helm-charts/scripts/test-controlplane-storage-values.sh` |
---

### Recovery Key (design §5.9.4)

`csi-driver/internal/recoverykey/recoverykey_test.go` and `csi-driver/cmd/simplyblock-recovery/main_test.go`, with real HPKE keys.

| #     | Scenario                                                                                                                                                                                                              | Type     | Test                                           |
|-------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------------------------------------------------|
| U-184 | A generated key's public half parses, is 1216 bytes, and has the ID of its SHA-256 prefix, and a sealed copy opens with its private half to the sealed key                                                            | Positive | `TestRecoveryKeyRoundTrip`                     |
| U-185 | A copy sealed for one volume does not open as another, and does not open with another private key                                                                                                                     | Negative | `TestARecoveryCopyOpensForItsVolumeAndKeyOnly` |
| U-186 | An empty value, a value that is not base64, a public key of the wrong length, and one whose X25519 half is a low-order point, which parses but seals nothing, are refused                                             | Negative | `TestParseRefusesWhatIsNoKey`                  |
| U-187 | The volume key is recovered from a metadata file and the private key                                                                                                                                                  | Positive | `TestRecoverFromAMetadataFile`                 |
| U-188 | Recovering with another private key, or from a metadata file without a recovery copy, fails                                                                                                                           | Negative | `TestRecoverFromAMetadataFile`                 |
| U-203 | `simplyblock-recovery keygen` writes a key file of mode 0600 and prints the public key and its ID, `simplyblock-recovery key` prints the 64-byte volume key and nothing else, and `key` without `--private-key` fails | Positive | `TestRecoveryCommands`                         |

### Rewrap Pass (design §5.9.5)

`csi-driver/internal/controlplanestorage/rewrap_test.go`, with the Secret key store over a scripted Secret and real recovery keys.

| #     | Scenario                                                                                                                                                                                                                                                    | Type       | Test                                                |
|-------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|-----------------------------------------------------|
| U-189 | After a KEK of a higher version is added, the pass wraps a volume under it, the key opens to the one formatted with, `ControlPlaneVolumeKeyRewrapped` is emitted, and `cryptsetup` is not run                                                               | Positive   | `TestRewrapMovesAVolumeToTheNewestKEK`              |
| U-190 | A volume under the newest KEK and the configured recovery key: the metadata file is not rewritten and no event is emitted                                                                                                                                   | Negative   | `TestRewrapLeavesACurrentVolumeAlone`               |
| U-191 | A volume without a recovery copy gets one under the configured recovery key                                                                                                                                                                                 | Positive   | `TestRewrapSealsUnderTheConfiguredRecoveryKey`      |
| U-192 | A volume whose copy is under another recovery key gets it replaced                                                                                                                                                                                          | Positive   | `TestRewrapSealsUnderTheConfiguredRecoveryKey`      |
| U-193 | With no recovery key configured, an existing recovery copy is kept                                                                                                                                                                                          | Negative   | `TestRewrapKeepsACopyWhenNoRecoveryKeyIsConfigured` |
| U-194 | A volume whose KEK is lost is recovered from its copy with the recovery Secret's private key, wrapped under the new KEK, and `ControlPlaneVolumeKeyRecovered` is emitted                                                                                    | Positive   | `TestRewrapRecoversAVolumeWhoseKEKIsLost`           |
| U-195 | A volume whose KEK is lost without a recovery copy, or without the recovery Secret, keeps its wrap and fails the pass for it alone, and a healthy volume beside it is still rewrapped                                                                       | Negative   | `TestRewrapCannotRecoverWithoutCopyOrSecret`        |
| U-196 | While the KEK Secret cannot be read, no metadata file is written and the recovery Secret is not read                                                                                                                                                        | Negative   | `TestRewrapWritesNothingWhileTheSecretIsUnreadable` |
| U-197 | A volume deleted since the listing is skipped without an error                                                                                                                                                                                              | Boundary   | `TestRewrapSkipsAVolumeDeletedSinceTheListing`      |
| U-198 | A plain volume is not touched                                                                                                                                                                                                                               | Negative   | `TestRewrapLeavesAPlainVolumeAlone`                 |
| U-204 | Two rotations keep the wraps each replaced in `previousEncryption`, newest first, and every kept wrap opens to the volume key                                                                                                                               | Positive   | `TestRewrapKeepsThePreviousWraps`                   |
| U-205 | With the newest KEK removed from the Secret, the volume stages through its previous wrap, and the pass wraps it under the newest KEK left, keeps no wrap under the removed one, emits `ControlPlaneVolumeKeyRewrapped`, and never reads the recovery Secret | Negative   | `TestARemovedNewestKEKFallsBackToThePreviousWrap`   |
| U-206 | A previous wrap whose KEK left the Secret is dropped without an event, the current wrap is unchanged, and the next pass rewrites nothing                                                                                                                    | Boundary   | `TestRewrapDropsAPreviousWrapWhoseKEKIsGone`        |
| U-208 | A create whose directory sync fails after the metadata rename fails and leaves no metadata file, and the retry formats the volume again                                                                                                                     | Regression | `TestACreateWhoseMetadataSyncFailsIsCreatedAgain`   |

### KMIP Key Store (design §5.9.6)

`csi-driver/internal/controlplanestorage/kmipstore/kmipstore_test.go`, against an in-process KMIP server of `github.com/ovh/kmip-go/kmipserver` that holds AES-256 keys and performs `Encrypt` and `Decrypt` with AES-GCM, behind a TLS listener with client authentication.

| #     | Scenario                                                                                                                                                                                                                                               | Type       | Test                                                     |
|-------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|----------------------------------------------------------|
| U-209 | `NewKey` wraps a new volume key through the server's `Encrypt` under the newest active key with the configured Name: the wrap names the store `KMIP` and the key's unique identifier, carries no key in plain form, and `Key` opens it to the same key | Positive   | `TestKMIPWrapsOnTheServer`                               |
| U-210 | A wrapped key presented for another volume is refused with `FailedPrecondition`                                                                                                                                                                        | Negative   | `TestKMIPRefusesAKeyWrappedForAnotherVolume`             |
| U-211 | With two active keys under the Name, the later activation date is the newest: `NewKey` and `Wrap` use it, `Rewrap` moves a key under the older one to it, and reports a key under it unchanged                                                         | Positive   | `TestKMIPRotatesToTheLatestActivatedKey`                 |
| U-212 | No active key with the Name fails `NewKey` with `FailedPrecondition` naming it, and an unreachable server fails `NewKey`, `Key`, and `Holds` with `Unavailable`                                                                                        | Negative   | `TestKMIPFailsWithoutKeyOrServer`                        |
| U-213 | `Holds` answers true for an active, deactivated, or compromised key and for one the server does not find, false for a destroyed one, and `Key` under a destroyed key fails with `FailedPrecondition`                                                   | Boundary   | `TestKMIPHoldsUntilTheKeyIsDestroyed`                    |
| U-214 | The store presents the client certificate of the credentials directory and trusts its `ca.crt`, a certificate renewed in the directory is presented on the next connection, and a server refusing the certificate fails the call with `Unavailable`    | Positive   | `TestKMIPAuthenticatesWithTheMountedCredentials`         |
| U-215 | Against a server offering `X25519MLKEM768`, both key-exchange settings negotiate it and no event is emitted                                                                                                                                            | Positive   | `TestKMIPNegotiatesAPostQuantumKeyExchange`              |
| U-216 | Against a server offering X25519 only, `PostQuantumPreferred` connects and emits `ControlPlaneKMSKeyExchangeClassical` once, and `PostQuantumRequired` fails with `Unavailable`                                                                        | Negative   | `TestKMIPClassicalKeyExchange`                           |
| U-217 | The driver accepts `--key-store` naming a store it runs, `Secret` or `KMIP`, and refuses one it does not run                                                                                                                                           | Negative   | `TestKeyStoreFlagNamesARunningStore`                     |
| U-220 | A server that refuses a `Decrypt` of a destroyed or deactivated key with `PermissionDenied` fails `Key` with `FailedPrecondition`, and one that refuses an active key the same way fails it with `Unavailable`                                         | Negative   | `TestKMIPRefusalOfAnInactiveKeyFallsBack`                |
| U-221 | The store accepts a host name or an address with a port from 1 to 65535, an IPv6 address in brackets, refuses at start any endpoint the CRD refuses, an IPv6 zone and a bracketed host name included, and reaches a server at `[::1]`                  | Boundary   | `TestKMIPEndpointIsHostAndPort`                          |
| U-222 | With no activation date reported, as PyKMIP reports none, the newest of the active keys `"9"` and `"10"` is `"10"`                                                                                                                                     | Regression | `TestKMIPNewestKeyWithoutActivationDates`                |
| U-223 | A TLS 1.2 server, whose key exchange the client cannot see when it checks the connection, is named by its version in the classical key exchange event, never as `CurveID(0)`                                                                           | Regression | `TestKMIPClassicalKeyExchangeOverTLS12`                  |
| U-224 | A plain and an encrypted volume's images are created with mode 0600                                                                                                                                                                                    | Regression | `TestImagesAreReadableOnlyByTheirOwner`                  |
| U-225 | At start the plugin sets an existing root of mode 0755 to 0700, and creates a missing one with 0700                                                                                                                                                    | Regression | `TestPrepareRootClosesTheRootToOtherUsers`               |
| U-226 | Each install step from `ApplyingFoundationDB` to `AwaitingAPI` applies a stale plugin DaemonSet again, as `AwaitingStorage` does                                                                                                                       | Regression | `TestTheLaterInstallStepsReapplyThePlugin`               |
| U-227 | On a platform class the later install steps write no plugin DaemonSet                                                                                                                                                                                  | Negative   | `TestTheLaterInstallStepsWriteNoPluginForAPlatformClass` |
| U-228 | An image that cannot be stated, other than a missing one, fails the attachment check, so `DeleteVolume` and the sweep keep it                                                                                                                          | Regression | `TestAnImageThatCannotBeStatedIsNotReportedUnattached`   |

### KMIP Configuration (design §4.6, §6.10)

`operator/internal/controllers/controlplane/controlplane_storage_kek_test.go` for the plugin, and `helm-charts/scripts/test-controlplane-storage-values.sh` for the chart.

| #     | Scenario                                                                                                                                                                                                                                                                                      | Type     | Test                                                      |
|-------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|-----------------------------------------------------------|
| U-218 | With `encryption.kmip` set, also while `keyStore` is `Secret`, the plugin gets `--kmip-endpoint`, `--kmip-key-name`, `--kmip-credentials`, and `--kmip-key-exchange`, and the credentials Secret mounted at `/etc/simplyblock/kmip`, read-only with mode 0400. Without `kmip` it gets neither | Positive | `TestThePluginMountsTheKMIPCredentials`                   |
| U-219 | The chart renders `controlplane.localStorage.encryption.kmip`, and fails to render a `kmip` block lacking `kmip.endpoint` or `kmip.credentialsSecretRef`, with either key store, or a `kmip` block without a key store                                                                        | Positive | `helm-charts/scripts/test-controlplane-storage-values.sh` |

## 2. `atlas-lib` Unit Tests

`loopdev` runs against a fake `/sys/block` tree and a recorded ioctl layer, so no loop device is touched. `inventory` runs against Node objects built in the test.

### Loop Devices (design §5.1, §5.3.1)

File: `atlas-lib/loopdev/loopdev_test.go` (planned)

| #    | Scenario                                                                                                                  | Type       | Test                                                       |
|------|---------------------------------------------------------------------------------------------------------------------------|------------|------------------------------------------------------------|
| L-01 | The device attached to a file is found by the file's device and inode                                                     | Positive   | `TestFindReturnsTheDeviceAFileIsAttachedTo`                |
| L-02 | No device is attached to the file: not found, and no error                                                                | Negative   | `TestFindReportsAnUnattachedFileAsNotFound`                |
| L-03 | A device holding a deleted file does not match a new file at the same path                                                | Boundary   | `TestFindDoesNotMatchADeletedBackingFile`                  |
| L-04 | Attach requests direct I/O and autoclear, and the recorded flags carry both                                               | Positive   | `TestAttachSetsAutoclearAndDirectIOAndKeepsTheDeviceOpen`  |
| L-05 | `/dev/loop-control` missing: the probe returns an error the driver classifies as "no loop devices"                        | Negative   | `TestProbeWithoutAControlDeviceReportsNoLoopDevices`       |
| L-06 | Attaching succeeds but enabling direct I/O fails: the device is detached again and the error returned                     | Negative   | `TestAttachDetachesAgainWhenDirectIOFails`                 |
| L-16 | The kernel reports the backing file as `/pvc-a.img`, as after a plugin restart: the device still matches by identity      | Regression | `TestFindMatchesByIdentityWhenTheKernelReportsAnotherPath` |
| L-17 | A device whose backing file cannot be read fails the lookup, and one detached meanwhile is skipped                        | Negative   | `TestFindFailsWhenADeviceCannotBeRead`                     |
| L-18 | A device backed by a file of another name is not asked for its identity, so a hung mount behind it cannot hold the lookup | Negative   | `TestFindAsksOnlyDevicesWhoseFileHasTheSameName`           |

### Provider Detection (design §6.6)

File: `atlas-lib/inventory/environment_test.go`

| #    | Scenario                                                                                                               | Type     | Test                                                        |
|------|------------------------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------------------|
| L-07 | `providerID` prefixes `aws://`, `gce://`, `azure://`, and `oci://` give the providers `aws`, `gce`, `azure`, and `oci` | Positive | `TestDetectEnvironmentReadsTheProviderFromTheProviderID`    |
| L-08 | No node carries a `providerID`, or the prefix is unknown: no provider                                                  | Negative | `TestDetectEnvironmentHasNoProviderWithoutAKnownProviderID` |
| L-09 | Two nodes name different providers: no provider. One node without a `providerID` beside others naming `aws`: `aws`     | Boundary | `TestDetectEnvironmentNeedsEveryNodeToNameTheSameProvider`  |

### LUKS2 (design §5.1, §5.9.2)

File: `atlas-lib/luks/luks_test.go`

| #    | Scenario                                                                                                                                                                        | Type       | Test                                        |
|------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|---------------------------------------------|
| L-10 | `Format` runs `cryptsetup luksFormat` with the design's cipher, key size, PBKDF, and offset, and passes the key on standard input and in no argument                            | Positive   | `TestFormatPassesTheKeyOnStandardInput`     |
| L-11 | `Open` runs `cryptsetup open --type luks2 --disable-keyring` with the key on standard input and `DM_DISABLE_UDEV=1` in its environment                                          | Positive   | `TestOpenDisablesTheKeyringAndUdev`         |
| L-12 | `IsOpen` reports a mapping that `/sys/block/dm-*/dm/name` names, and `Close` of a mapping that is not open runs nothing                                                         | Boundary   | `TestCloseOfAMappingNotOpenRunsNothing`     |
| L-13 | A nonzero exit returns an error carrying `cryptsetup`'s output                                                                                                                  | Negative   | `TestAFailedCryptsetupReturnsItsOutput`     |
| L-14 | A node under the mapper directory with no active mapping of that name in `/sys/block/dm-*/dm/name` is not open, and `Close` runs nothing                                        | Regression | `TestALeftoverMapperNodeIsNotAnOpenMapping` |
| L-15 | A device-mapper device the kernel is deleting, whose name reads EINVAL, is skipped: `IsOpen` still finds the mapping asked for beside it, and reports a missing one as not open | Regression | `TestADeviceBeingDeletedIsSkipped`          |
---

## 3. Integration Tests

The ControlPlane reconcile loop runs against `envtest`, whose API server enforces `ValidatingAdmissionPolicy`. No kubelet runs, so nothing is mounted, and PVs are created by the test to stand in for the provisioner.

### Install and Class Choice (design §6, §6.6)

| #    | Scenario                                                                                                                                                        | Type     | Test                                        |
|------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------|
| I-01 | Fresh install, not EKS: the namespace, RBAC, CSIDriver, DaemonSet, policy, binding, and class exist before the `FoundationDBCluster`, and the class is recorded | Positive | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-02 | Existing install with a `FoundationDBCluster` and no class: none of the driver's objects is created, and the status is unchanged                                | Negative | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-03 | A second pass over an installed control plane writes nothing: every object keeps its `resourceVersion`                                                          | Negative | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-04 | Operator restart after the class was recorded and before the database was applied: the same class is used, and no object is created twice                       | Positive | `TestLocalStorageInstallAgainstAnAPIServer` |
### Reservation (design §6.5)

| #        | Scenario                                                                                                | Type     | Test                                        |
|----------|---------------------------------------------------------------------------------------------------------|----------|---------------------------------------------|
| I-05     | A PVC naming the class in another namespace is rejected at creation with the policy's message           | Negative | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-06     | A PVC naming the class in the ControlPlane's namespace is admitted                                      | Positive | `TestLocalStorageInstallAgainstAnAPIServer` |
| ~~I-07~~ | A PVC naming the class in the plugin's own namespace. Withdrawn: the plugin has no namespace of its own | —        | —                                           |
### Placement, Status, and Orphans (design §4.2, §6.2, §6.8)

| #    | Scenario                                                                                                                                                 | Type     | Test                                        |
|------|----------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------|
| I-08 | The FoundationDB node selector changes: the DaemonSet's affinity follows, and a node still holding a PV of the driver is labeled as a holder             | Positive | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-09 | A directory PV is created: `status.localStorage.unboundedNodes` names its node, and `ControlPlaneVolumeUnbounded` is recorded once                       | Positive | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-10 | A `Released` PV for a deleted Node is removed. A `Released` PV for an existing Node is kept                                                              | Positive | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-11 | The plugin's DaemonSet, RBAC, CSIDriver, and class are deleted by hand: the next pass recreates them                                                     | Negative | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-12 | OpenShift API groups served and the SCC binding forbidden: the step fails with the API server's message, `ControlPlaneStorageUnavailable`, and a requeue | Negative | `TestLocalStorageInstallAgainstAnAPIServer` |
### Install Steps (design §4.4, §6.9)

| #    | Scenario                                                                                                                                                                                           | Type                | Test                                        |
|------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------|---------------------------------------------|
| I-13 | `status.step` accepts `ApplyingStorage` and `AwaitingStorage` and still rejects an unknown step                                                                                                    | Positive + Negative | `TestControlPlaneCELAdmitsTheStorageSteps`  |
| I-14 | A cluster whose nodes report GKE and whose default class is `pd.csi.storage.gke.io`: both storage steps pass, no object of this driver exists, and the FoundationDB claim template names the class | Positive            | `TestLocalStorageInstallAgainstAnAPIServer` |
| I-15 | `AwaitingStorage` holds with `AwaitingDependency` events until the test marks the DaemonSet ready and creates the capacity objects, then the `FoundationDBCluster` is applied                      | Positive            | `TestLocalStorageInstallAgainstAnAPIServer` |
### Reserve Validation (design §4.5)

| #    | Scenario                                                                           | Type     | Test                                  |
|------|------------------------------------------------------------------------------------|----------|---------------------------------------|
| I-16 | `reservePercent` of 0 and 90 is admitted, 91 and -1 are rejected by the API server | Boundary | `TestControlPlaneCELBoundsTheReserve` |

### Encryption Validation (design §4.6)

| #    | Scenario                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | Type     | Test                                          |
|------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|-----------------------------------------------|
| I-17 | `encryption.keyStore: Secret` is admitted, and an `encryption` block without `keyStore` or with any other value is rejected by the API server                                                                                                                                                                                                                                                                                                                                                                | Negative | `TestControlPlaneCELValidatesTheKeyStore`     |
| I-18 | `encryption.recoveryKey` admits exactly 1624 base64 characters, and rejects shorter base64, a longer value, and one that is not base64                                                                                                                                                                                                                                                                                                                                                                       | Negative | `TestControlPlaneCELValidatesTheRecoveryKey`  |
| I-19 | `keyStore: KMIP` is rejected without `kmip`, `kmip` is admitted beside `keyStore: Secret`, a host name, an IPv4 address, and a bracketed IPv6 address with a port from 1 to 65535 are admitted, `keyName` defaults to `simplyblock-controlplane-storage` and `keyExchange` to `PostQuantumPreferred`, and an endpoint without a port, with a port of 0, above 65535, or zero-padded, or with an unbracketed IPv6 address, an empty `credentialsSecretRef` name, and another `keyExchange` value are rejected | Negative | `TestControlPlaneCELValidatesTheKMIPKeyStore` |

### Plugin Placement (design §6.2)

File: `operator/internal/controllers/controlplane/controlplane_storage_admission_test.go`

| #    | Scenario                                                                                                                                                                      | Type                | Test                                                      |
|------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------|-----------------------------------------------------------|
| I-20 | The DaemonSet rendered with the holders' term is admitted by the API server, which rejects one whose `metadata.name` requirement carries two values                           | Positive + Negative | `TestTheAPIServerAdmitsThePluginWithTheHoldersTerm`       |

---

## 4. E2E Tests

Run against a live cluster with the operator installed from this branch. Data-path rows check content, not only that the database answered: a FoundationDB key range is written with known values before the action and read back after it.

### Provisioning and Data Path (design §5)

| #    | Scenario                                                                                                                                                  | Type     | Test |
|------|-----------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| E-01 | Fresh install on three nodes: every FoundationDB and Prometheus claim binds on the class with `LoopFile` backing, and the control plane reaches Available | Positive | —    |
| E-02 | Writing past a volume's size inside the pod fails with `ENOSPC`, and the node's root filesystem keeps its free space                                      | Boundary | —    |
| E-03 | A node holding a FoundationDB process reboots: the process returns on the same node with its key range intact, and the loop device is attached again      | Positive | —    |
| E-04 | A node is drained and deleted: fdb-kubernetes-operator places a new process elsewhere, the key range stays readable, and the released PV is removed       | Positive | —    |
| E-05 | A PVC naming the class in another namespace is rejected                                                                                                   | Negative | —    |
### Capacity and Placement (design §5.4, §6.2)

| #    | Scenario                                                                                                                                                              | Type     | Test |
|------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| E-06 | One node's root filesystem is filled until its capacity is below one volume: a replacement process is placed on another node                                          | Boundary | —    |
| E-07 | Single-node cluster: all three FoundationDB processes' volumes come from one filesystem, and the reserve still holds                                                  | Boundary | —    |
| E-08 | Five or more nodes with a FoundationDB node selector naming a subset: plugin pods run on the union of that subset and the control plane's placement, and nowhere else | Positive | —    |
| E-09 | Operator upgrade while FoundationDB runs: the plugin rolls one node at a time, no FoundationDB process restarts, and every mount survives                             | Positive | —    |
### Namespace Lifecycle (design §6.1)

| #        | Scenario                                                                                                                                                       | Type       | Test |
|----------|----------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|------|
| ~~E-10~~ | Deleting the control plane's namespace completes without manual help. Withdrawn: the plugin shares that namespace (design §6.1), and E-14 covers the uninstall | —          | —    |
| E-14     | Uninstalling with the chart's cleanup script completes without manual help: every volume is unmounted and deleted before the namespace goes                    | Regression | —    |
### Platform Storage (design §6.6)

| #    | Scenario                                                                                                         | Type     | Test |
|------|------------------------------------------------------------------------------------------------------------------|----------|------|
| E-11 | Fresh install on GKE: no object of this driver is created, and every control-plane claim binds on `standard-rwo` | Positive | —    |
| E-12 | Fresh install on OpenShift on AWS: the default `gp3-csi` class is used, and no object of this driver is created  | Positive | —    |
### Loop Detection (design §5.3.3)

| #    | Scenario                                                                                        | Type     | Test |
|------|-------------------------------------------------------------------------------------------------|----------|------|
| E-13 | A node with `loop` unloaded: the plugin loads it, and the node's volumes get `LoopFile` backing | Positive | —    |

### Volumes No PV Describes (design §5.8)

| #    | Scenario                                                                                                                                                                                                                                                                      | Type     | Test |
|------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| E-15 | A node holding a FoundationDB volume is deleted and joins again under its name with its root filesystem: within one sweep after its plugin starts, the volume's files are gone, `ControlPlaneVolumeLeftoverDeleted` is on the `Node`, and its `CSIStorageCapacity` grows back | Positive | —    |

### Encrypted Volumes (design §5.9, §6.10)

| #    | Scenario                                                                                                                                                                                                                                                                                                  | Type     | Test |
|------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| E-16 | Fresh install with `keyStore: Secret`: every claim binds, each image passes `cryptsetup isLuks`, a FoundationDB value written through the pod is absent from the image's bytes, and after a node reboot the value reads back                                                                              | Positive | —    |
| E-17 | The plugin restarts while its Role grants no `get` on the KEK Secret: a FoundationDB pod on that node stays `ContainerCreating` with `Unavailable`, and starts once the grant is back                                                                                                                     | Negative | —    |
| E-18 | With a recovery key configured, the KEK Secret is deleted and a FoundationDB pod is deleted: once the recovery Secret is created, every volume gets `ControlPlaneVolumeKeyRecovered` within one pass, the pod starts, and its data reads back                                                             | Positive | —    |
| E-19 | A KEK of version 2 is added to the Secret: within one pass every volume's metadata names it, `ControlPlaneVolumeKeyRewrapped` is emitted per volume, and the volumes stay mounted and readable throughout                                                                                                 | Positive | —    |
| E-20 | With the `KMIP` key store against a KMIP server outside the cluster: a FoundationDB volume is created, wrapped on the server, and stages after a plugin restart. A `ReKey` moves every volume to the new key within one pass, and `PostQuantumRequired` connects to a server that offers `X25519MLKEM768` | Positive | —    |
---

## 5. Manual Scenarios and Test Concepts

### M-01: A directory volume on an SELinux-enforcing RHCOS node

**Design reference:** design §5.3.2, §6.3

**What to verify:** FoundationDB can create and write files in a directory-backed volume on RHCOS, with the directory labeled `container_file_t` by the driver and the pod's categories added by the kubelet.

**Test concept:**
1. On an OpenShift cluster, make one control-plane node unable to use loop devices (unload `loop` and block its loading with a MachineConfig).
2. Delete the FoundationDB process group on that node so it is replaced there.
3. Confirm the new PV carries `storage.simplyblock.io/backing: Directory` and the node is in `status.localStorage.unboundedNodes`.
4. Confirm the process joins the cluster and `ls -Z` on the host shows the pod's label on the volume's files.

### M-02: Directory fallback end to end

**Design reference:** design §5.3.3, §9

**What to verify:** A node without loop devices provisions directory volumes, the operator reports them, and a later return of loop devices does not convert them.

**Test concept:**
1. On a vanilla node, add `install loop /bin/false` to the host's `/etc/modprobe.d`, then unload `loop`.
2. Let a FoundationDB process be placed there and confirm `Directory` backing, the `ControlPlaneVolumeUnbounded` event, and `simplyblock_controlplane_storage_volumes_count{backing="Directory"}` at one.
3. Load `loop` again and restart the pod: the volume stays a directory and mounts.

### M-03: Full power loss

**Design reference:** design §2 (first goal)

**What to verify:** With every node powered off and on together, the control plane returns to Available without intervention, its FoundationDB data intact.

**Test concept:**
1. Write a known key range.
2. Power every node off, then on.
3. Wait for the plugin pods, then the FoundationDB processes, then the management API, and read the key range back.

### M-04: Operator upgrade of a local-path install

**Design reference:** design §6.6, §11

**What to verify:** An install created on local-path keeps its claims, its class, and an upgraded local-path-provisioner after the operator is upgraded to this design.

**Test concept:**
1. Install a release that installs local-path-provisioner and let the control plane reach Available.
2. Upgrade the operator.
3. Confirm no driver object of this design was created, no FoundationDB process group was replaced, and the local-path-provisioner Deployment runs the operator's pinned version.

---

## 6. Axis Coverage

| Axis                            | Values covered                                                                                                                                                  | IDs                                                                                                       | Not covered                                                                             |
|---------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------|
| Eligible node count             | 1, 3, at least 5, asymmetric free space                                                                                                                         | E-07, E-01, E-08, E-06                                                                                    | —                                                                                       |
| Namespace scope                 | control plane's, another, uninstall                                                                                                                             | U-20, U-131, I-05, I-06, I-11, E-14                                                                       | —                                                                                       |
| Object scale (volumes per node) | 0, 1, several                                                                                                                                                   | U-03, U-61, U-62, U-63, U-02, E-07                                                                        | 100 or more volumes, which the design never creates                                     |
| Lifecycle                       | reboot, plugin restart, operator restart, node deletion, node rejoining, upgrade, power loss                                                                    | E-03, U-31, I-04, E-04, E-15, E-09, M-03                                                                  | plugin restart during `CreateVolume`                                                    |
| Actor                           | scheduler, kubelet, user claim, administrator edit                                                                                                              | E-06, U-30, I-05, U-58                                                                                    | —                                                                                       |
| Backing                         | `LoopFile`, `Directory`, change between calls, module loaded by the plugin, module refused                                                                      | U-15, U-16, U-14, U-99, U-100, E-13, M-02                                                                 | `Directory` on OpenShift, automated (M-01)                                              |
| Platform                        | vanilla or Talos, OpenShift on bare metal, AWS, and Google Cloud, EKS, GKE, AKS, OKE                                                                            | E-01, U-55, U-60, I-12, M-01, U-44, U-76, U-77, U-78, U-104, U-105, U-106, U-107, E-11, E-12              | AKS and OKE end to end, OpenShift on Azure                                              |
| Encryption                      | none, `Secret` key store, `KMIP` key store, rotated KEK, newest KEK removed, lost KEK, KEK unreadable, recovery key, lost KEK recovered, classical key exchange | U-150, U-149, U-165, U-166, U-205, U-156, U-182, U-194, U-209, U-211, U-216, E-16, E-17, E-18, E-19, E-20 | Vault Transit, OpenBao, and cloud key services, which the design leaves out (design §2) |

---

## 7. Coverage Summary

| Class       | Scenarios | Covered | Not covered              |
|-------------|-----------|---------|--------------------------|
| Unit (`U-`) | 227       | 227     | none                     |
| Unit (`L-`) | 18        | 18      | none                     |
| Integration | 19        | 19      | none                     |
| E2E         | 19        | 0       | E-01 … E-09, E-11 … E-20 |
| Manual      | 4         | 0       | M-01 … M-04              |

U-79 is superseded and counted in neither column's work, and U-55, U-114, U-118, I-07, and E-10 are withdrawn. U-44 and U-45 are covered for the behavior that exists today: the gp3 choice on EKS and the absent class field. Their new halves (the driver not being applied, and nothing recorded on an existing install) need assertions added to those tests.

---

## 8. What Is Not Yet Covered

| #                        | Gap                                                                   | Reason                                                                                  |
|--------------------------|-----------------------------------------------------------------------|-----------------------------------------------------------------------------------------|
| U-44, U-45               | The new halves of the two rows (driver not applied, nothing recorded) | Not implemented. The existing tests cover the behavior that exists today                |
| E-01 … E-09, E-11 … E-20 | Live cluster                                                          | Not implemented yet                                                                     |
| M-01                     | SELinux relabeling of a directory volume                              | Needs an OpenShift node with loop devices removed                                       |
| M-02                     | Directory fallback end to end                                         | Needs a node whose `loop` module can be blocked, which the e2e clusters cannot do today |
| M-03                     | Full power loss                                                       | Needs power control over every node                                                     |
| M-04                     | Upgrade of a local-path install                                       | Needs an install of the previous release, which the upgrade suite does not script yet   |
| —                        | 100 or more volumes per node                                          | The control plane creates at most a handful of volumes per node                         |
| —                        | Plugin restart during `CreateVolume`                                  | Covered by idempotency in unit tests (U-17, U-19), not reproduced live                  |
| —                        | EKS end to end                                                        | The driver is not used on EKS (design §6.6), and U-44 covers the choice                 |
| —                        | AKS and OKE end to end                                                | The class choice is covered by U-77 and U-78, and GKE (E-11) runs the same path live    |
