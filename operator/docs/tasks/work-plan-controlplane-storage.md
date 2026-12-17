<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Work Plan: Node-Local Storage for the Control Plane

Related design: [`designs/design-controlplane-storage.md`](../designs/design-controlplane-storage.md)
Test plan: [`tests/test-plan-controlplane-storage.md`](../tests/test-plan-controlplane-storage.md)

**Author:** Christoph Engelbert (noctarius)
**Date:** 2026-12-15
**Design status at split:** Accepted
**Issues:** not yet filed

Work item IDs (`W-01`) are permanent and are cited from issue bodies and commit
messages, so they are never renumbered. Each item below is one GitHub issue: the
description and acceptance criteria are the issue body verbatim.

`Depends on` is ordering the work requires to be correct. `Conflicts with` is
ordering the mechanics require: two items that rewrite the same file, or that
both regenerate the same manifests, are serialized even when neither needs the
other's result. §1 is derived from both.

---

## 1. Execution Order

<!-- Generated. Run `.claude/skills/work-plan/scripts/check-work-plan.py
     <this file> --write` to refresh this section, and never edit the
     three tables by hand. -->

### Waves

| Wave | Items                  | Runs after |
|------|------------------------|------------|
| 1    | W-01, W-02, W-03, W-04 | —          |
| 2    | W-05, W-08, W-09       | wave 1     |
| 3    | W-06, W-07, W-10       | wave 2     |
| 4    | W-11, W-12, W-14       | wave 3     |
| 5    | W-13                   | wave 4     |

### Critical path

W-03 → W-08 → W-10 → W-12 → W-13 (5 items, weight 8)

### Serialization notes

| Items      | Reason                                                                                                    |
|------------|-----------------------------------------------------------------------------------------------------------|
| W-10, W-11 | both change the reconcile pass in `controlplane_controller.go` and the component table in `components.go` |

---

## 2. External Prerequisites

The design's Phase 0 lists five prerequisites. P0-1, P0-3, and P0-4 are available in the versions the operator already deploys or requires, P0-2 is detected at runtime with a fallback, and P0-5 is a grant the operator already holds on OpenShift. None of them blocks an item, so no item carries the `blocked` label.

---

## 3. Work Items

### W-01 — Add atlas-lib/loopdev for loop-device attach, find, and probe

**Depends on:** —
**Labels:** atlas-lib, enhancement, high
**Design:** §5.1, §5.3.1, §5.3.3
**Scenarios:** L-01, L-02, L-03, L-04, L-05, L-06
**Size:** M

Add the public package `atlas-lib/loopdev` with the node-level loop-device primitives the control-plane storage driver needs: attach a file with direct I/O and `LO_FLAGS_AUTOCLEAR`, find the device already attached to a file by reading `/sys/block/loop*/loop/backing_file`, detach a device, and probe `/dev/loop-control` with `LOOP_CTL_GET_FREE`. The package carries no Kubernetes types. The ioctl layer sits behind an interface so the tests run against a fake `/sys/block` tree and a recorded ioctl layer, and touch no loop device. Reuse `atlas-lib/internal/sysfs` for the sysfs reads.

**Acceptance criteria**

- [ ] `go doc github.com/simplyblock/atlas/loopdev` lists attach, find, detach, and probe
- [ ] L-01 to L-06 pass in `atlas-lib/loopdev`
- [ ] `atlas-lib/README.md` indexes the package
- [ ] `golangci-lint run` in `atlas-lib` reports nothing new

### W-02 — Add the cloud provider to inventory.Environment

**Depends on:** —
**Labels:** atlas-lib, enhancement, high
**Design:** §6.6
**Scenarios:** L-07, L-08, L-09
**Size:** S

Add a `Provider` field to `inventory.Environment` in `atlas-lib/inventory/environment.go`, read from the `spec.providerID` prefix of the cluster's nodes: `aws://` gives `aws`, `gce://` gives `gce`, `azure://` gives `azure`, and `oci://` gives `oci`. The provider is set only when every node carrying a `providerID` names the same one. Nodes without a `providerID` are ignored, and a cluster mixing providers, or whose nodes carry none, has no provider.

**Acceptance criteria**

- [ ] `inventory.Environment.Provider` exists, with one constant per provider
- [ ] L-07 to L-09 pass in `atlas-lib/inventory/environment_test.go`
- [ ] Existing `DetectEnvironment` tests pass unchanged

### W-03 — Add the storage steps and fields to the ControlPlane API

**Depends on:** —
**Labels:** operator, enhancement, high
**Design:** §4.1, §4.2, §4.3, §4.4, §4.5, Appendix A
**Scenarios:** I-13, I-16, U-97
**Size:** S

Apply Appendix A of the design to `operator/api/v1alpha2/controlplane_types.go`. Add `ApplyingStorage` and `AwaitingStorage` to `ControlPlaneStep`, with their constants, to the enum marker, and to the CEL rule on `status.step`. Add `spec.source.local.localStorage` with `reservePercent` (0 to 90, default 15), and `status.localStorage` with `unboundedNodes`. Mark `installLocalPathProvisioner` deprecated in its doc comment and widen the `status.storageClassName` comment. In the chart, render `controlplane.localStorage.reservePercent`, default `15`, in `_bootstrap_controlplane.tpl` next to `controlplane.storageclass.name`, and declare it in `values.yaml`. This item changes no reconciler behavior.

**Acceptance criteria**

- [ ] `make -C operator manifests generate` and `make helm-sync` produce no further diff
- [ ] `.claude/skills/api-design/scripts/check-crds.py` reports no finding on the changed type beyond the existing `ControlPlaneTLSVersion` one
- [ ] I-13 and I-16 pass against envtest
- [ ] `helm template` with no override renders `reservePercent: 15`, and with an override renders the override (U-97)

### W-04 — Add the controlplane-storage binary, capacity, and image build

**Depends on:** —
**Labels:** csi, enhancement, high
**Design:** §5.1, §5.2, §5.4, §5.7
**Scenarios:** U-01, U-02, U-03, U-04, U-06, U-07, U-09, U-39, U-40, U-111
**Size:** M

Add `csi-driver/cmd/controlplane-storage/` and `csi-driver/internal/controlplanestorage/`. The binary takes `--endpoint`, `--node-id`, `--root`, `--allowed-namespace`, and `--reserve-percent`, and serves the identity service, `NodeGetInfo` with the single topology segment `topology.controlplane-storage.csi.simplyblock.io/node`, the capabilities of design §5.7, and `GetCapacity` from the formula of §5.4, with `statfs` behind an interface. Build it in `csi-driver/deploy/image/Dockerfile` next to `spdkcsi` and install it as `/app/controlplane-storage`. The binary makes no control-plane call and imports nothing from the control-plane client.

**Acceptance criteria**

- [ ] The `spdkcsi` image contains `/app/controlplane-storage`, built for every platform the image targets
- [ ] U-01 to U-04, U-06, U-07, U-09, U-39, U-40, and U-111 pass
- [ ] `go list -deps ./cmd/controlplane-storage` names no `atlas-lib/controlplane` package
- [ ] `golangci-lint run` in `csi-driver` reports nothing new

### W-05 — Add CreateVolume and DeleteVolume with backing selection

**Depends on:** W-01, W-04
**Labels:** csi, enhancement, high
**Design:** §5.3, §5.3.1, §5.3.2, §5.3.3, §5.5
**Scenarios:** U-05, U-08, U-10, U-11, U-12, U-13, U-14, U-15, U-16, U-17, U-18, U-19, U-20, U-21, U-22, U-23, U-24, U-25, U-26, U-27, U-28, U-29, U-112
**Size:** M

Implement `CreateVolume` and `DeleteVolume` in `csi-driver/internal/controlplanestorage/`. `CreateVolume` checks the namespace from `csi.storage.k8s.io/pvc/namespace` against `--allowed-namespace`, repeats the capacity computation under a node-wide mutex, probes for loop devices with `loopdev`, and creates either a preallocated, ext4-formatted image or a directory. It writes the metadata file through a temporary name and a rename, and returns the backing in the volume context as `storage.simplyblock.io/backing`. Commands run through a runner interface so the tests script `fallocate` and `mkfs.ext4`. Every call is idempotent as design §5.5 states, including the cleanup of an image left without metadata.

**Acceptance criteria**

- [ ] U-05, U-08, U-10 to U-29, and U-112 pass against a temporary root
- [ ] A request exactly equal to the available capacity is accepted, and one byte more is refused with `ResourceExhausted`
- [ ] `DeleteVolume` of a loop-file volume with an attached device fails with `FailedPrecondition`

### W-06 — Add the node service: stage, publish, and volume stats

**Depends on:** W-05
**Labels:** csi, enhancement, high
**Design:** §5.3.1, §5.3.2, §5.5
**Scenarios:** U-30, U-31, U-32, U-33, U-34, U-35, U-36, U-37, U-38, U-113
**Size:** M

Implement `NodeStageVolume`, `NodeUnstageVolume`, `NodePublishVolume`, `NodeUnpublishVolume`, and `NodeGetVolumeStats`. A loop-file volume is staged by finding or attaching its loop device through `loopdev` and mounting ext4 at the staging path. A directory volume's staging is a no-op. Publishing bind-mounts the staging path or the directory onto the target. Every call checks the current mount state first, so a repeated call succeeds without acting. A loop-file volume on a node that can no longer attach fails staging with `FailedPrecondition` naming the cause. Directory usage for stats comes from a walk bounded to once a minute.

**Acceptance criteria**

- [ ] U-30 to U-38 and U-113 pass
- [ ] A second `NodeStageVolume` for a staged volume performs no attach and no mount, as the recorded runner shows

### W-07 — Load the loop module and label directory volumes for SELinux

**Depends on:** W-05
**Labels:** csi, enhancement, medium
**Design:** §5.3.2, §5.3.3
**Scenarios:** U-98, U-99, U-100, U-101, U-102, U-103, U-109
**Size:** S

Extend the backing probe in `csi-driver/internal/controlplanestorage/backing.go`. When `/sys/module/loop` is absent, run `modprobe loop` against the host's `/lib/modules` and `/etc/modprobe.d`, both mounted read-only, and check `/sys/module/loop` again before the `/dev/loop-control` probe. Any failed step chooses `Directory` and is logged with the step's name. On a node whose `/sys/fs/selinux/enforce` reads `1`, label a new directory volume `system_u:object_r:container_file_t:s0`. Never label a loop-file volume.

**Acceptance criteria**

- [ ] U-98 to U-103 and U-109 pass
- [ ] With `/sys/module/loop` present, the runner records no `modprobe` call

### W-08 — Build the driver's objects in the ControlPlane reconciler

**Depends on:** W-03
**Labels:** operator, enhancement, high
**Design:** §6.1, §6.2, §6.3, §6.4, §6.5, §6.7, §7.1, §7.2, §7.3
**Scenarios:** U-48, U-49, U-50, U-51, U-52, U-53, U-54, U-55, U-56, U-57, U-58, U-59, U-60, U-95, U-96, U-114, U-115
**Size:** M

Add pure builders in `operator/internal/controllers/controlplane/controlplane_storage.go` for every object of design §6.1 to §6.5: the namespace `simplyblock-controlplane-storage` with its pod-security labels, the plugin's ServiceAccount, ClusterRole, Role, and bindings, the OpenShift SCC RoleBinding, the CSIDriver, the DaemonSet, the StorageClass, and the `ValidatingAdmissionPolicy` with its binding. The DaemonSet's placement is the union of the FoundationDB and control-plane placements plus a `matchFields` term for every node holding a PV of the driver. The plugin image comes from `ownimage.Sibling` with the entrypoint `/app/controlplane-storage`, and the sidecars from `operator/internal/controllers/driver/sidecars.go`. Add the operator's RBAC markers for `validatingadmissionpolicies`, `validatingadmissionpolicybindings`, and `namespaces`, and `update` on `persistentvolumes`, and build the Role and RoleBinding through which the operator writes the plugin's DaemonSet outside its own namespace (design §7.3). This item builds the objects and applies none of them: W-10 wires them into the install.

**Acceptance criteria**

- [ ] U-48 to U-60, U-95, U-96, U-114, and U-115 pass
- [ ] `make -C operator manifests generate` and `make helm-sync` produce no further diff
- [ ] The chart's and the OLM bundle's operator roles carry the new verbs

### W-09 — Choose the control plane's class from the environment allowlist

**Depends on:** W-02, W-03
**Labels:** operator, enhancement, high
**Design:** §6.6
**Scenarios:** U-41, U-42, U-43, U-44, U-45, U-46, U-47, U-76, U-77, U-78, U-80, U-81, U-82, U-83, U-104, U-105, U-106, U-107, U-108
**Size:** M

Replace `choosesEBSClass` in `operator/internal/controllers/controlplane/prerequisites.go` with a class choice that takes the environment from `inventory.DetectEnvironment`, including the provider, and the cluster's StorageClasses. It follows the allowlist of design §6.6: an allowlisted environment uses the default class when its driver provisions it, else the named fallback class, else `simplyblock-controlplane-storage`. Every other environment uses `simplyblock-controlplane-storage`. The choice is made only while the `FoundationDBCluster` does not exist and no class is named in the spec or recorded in status. The EKS prerequisites path is unchanged. The function returns the class and whether it is this driver's. Recording the class in status stays where `recordStorageClass` does it today.

**Acceptance criteria**

- [ ] U-41 to U-47, U-76 to U-78, U-80 to U-83, and U-104 to U-108 pass
- [ ] `TestEKSWantsTheEBSDriverAndAGP3ClassInsteadOfLocalPath` and `TestTheEBSClassIsChosenOnlyOnEKSBeforeTheDatabaseExists` pass with their bodies unchanged. Their EKS nodes carry an `aws://` providerID, as every EKS node does, because EKS without a provider is not allowlisted (U-108)

### W-10 — Add the ApplyingStorage and AwaitingStorage install steps

**Depends on:** W-08, W-09
**Labels:** operator, enhancement, high
**Design:** §6, §6.5, §6.9, §8
**Scenarios:** U-84, U-85, U-86, U-87, U-88, U-89, U-90, U-91, U-92, U-93, U-94, U-116, U-117, U-118, I-01, I-02, I-03, I-04, I-05, I-06, I-07, I-12, I-14, I-15
**Size:** M

Put the two steps at the head of the installation graph in `operator/internal/controllers/controlplane/graphs.go`, with `ApplyingStorage` as the initial step and budgets of 10 and 15 minutes in `installStepBudgets`. `ApplyingStorage` records the class from W-09 and, when it is `simplyblock-controlplane-storage`, applies the objects from W-08 in the order of design §6.5, policy before class. `AwaitingStorage` finishes at once for any other class, and otherwise holds until `numberReady ≥ min(desiredNumberScheduled, coordinators + 1)` and that many nodes publish a `CSIStorageCapacity` of at least 10G for the class, reporting what it waits on through `AwaitingDependency` and `status.message`. A control plane recorded at `ApplyingFoundationDB` with no `FoundationDBCluster` and no class moves back to `ApplyingStorage`. Add the driver's objects to the steady-state re-apply in `applyEverything` while the class is this driver's.

**Acceptance criteria**

- [ ] U-84 to U-94 and U-116 to U-118 pass
- [ ] I-01 to I-07, I-12, I-14, and I-15 pass against envtest
- [ ] An installed control plane, recorded past `ApplyingFoundationDB`, writes nothing on an upgraded operator's first pass (I-03)

### W-11 — Report local storage in status and remove PVs of deleted nodes

**Depends on:** W-08
**Conflicts with:** W-10
**Labels:** operator, enhancement, medium
**Design:** §4.2, §6.8, §9
**Scenarios:** U-61, U-62, U-63, U-64, U-65, U-66, U-67, U-68, U-69, U-119, U-120, U-121, I-08, I-09, I-10, I-11
**Size:** M

On every pass while the class is `simplyblock-controlplane-storage`, derive `status.localStorage.unboundedNodes` from the driver's PVs, report the DaemonSet as the non-essential component `controlplane-storage`, and remove each PV of the driver that is `Released` or `Failed` and whose node affinity names a node with no `Node` object, by stripping `external-provisioner.volume.kubernetes.io/finalizer` and deleting it. Emit `ControlPlaneVolumeUnbounded` once per PV per process, `ControlPlaneStorageUnavailable`, and `ControlPlaneVolumeOrphanRemoved`, and export the three `simplyblock_controlplane_storage_*` metrics of design §9.

**Acceptance criteria**

- [ ] U-61 to U-69 and U-119 to U-121 pass
- [ ] I-08 to I-11 pass against envtest
- [ ] The three metrics appear on the operator's `/metrics` with the labels of design §9

### W-12 — Retire local-path-provisioner from the prerequisites

**Depends on:** W-10
**Labels:** operator, enhancement, medium
**Design:** §4.3, §11
**Scenarios:** U-70, U-71, U-72, U-73, U-74, U-75
**Size:** S

Stop installing local-path-provisioner on a fresh install in `wantedPrerequisites`. Keep upgrading one the operator installed, recognized by the operator's label on the `local-path` StorageClass, while `installLocalPathProvisioner` is on and a PersistentVolume of `rancher.io/local-path` exists. When the last such PV is gone, stop and emit `LocalPathProvisionerReleased` once. Never delete it. An existing install whose claims name no class and that has no `rancher.io/local-path` class gets `LocalPathProvisionerMissing` and nothing is installed. Rewrite `TestMissingPrerequisitesAreInstalledByDefault`, which asserts the installation this item removes. Update the chart's comment on the value at `values.yaml` line 723 to say the flag is deprecated.

**Acceptance criteria**

- [ ] U-70 to U-75 pass, U-70 red against the unchanged code first
- [ ] `make helm-sync` produces no further diff

### W-13 — Add the control-plane storage scenarios to the vanilla e2e suite

**Depends on:** W-06, W-07, W-10, W-11, W-12
**Labels:** operator, enhancement, medium
**Design:** §5, §6.1, §6.2, §6.8, §10
**Scenarios:** E-01, E-02, E-03, E-04, E-05, E-06, E-07, E-08, E-09, E-10, E-13
**Size:** M

Add the live-cluster scenarios that run on the existing vanilla e2e cluster to `operator/test/e2e`. Each needs the driver, the operator's install steps, and the status and orphan handling running together, so no earlier item can carry them, while every earlier item carries its own unit and integration tests. E-07 needs a single-node cluster and E-08 five or more nodes. Where the e2e job provides neither, the scenario is recorded in the test plan's gap table with that reason.

**Acceptance criteria**

- [ ] E-01 to E-06, E-09, E-10, and E-13 pass in the e2e job
- [ ] E-07 and E-08 pass, or are recorded in the test plan's gap table with the topology the job lacks

### W-14 — Add the platform-class scenarios on GKE and OpenShift on AWS

**Depends on:** W-10
**Labels:** operator, enhancement, low
**Design:** §6.6, §10
**Scenarios:** E-11, E-12
**Size:** M

Add E-11 and E-12, which install the control plane on GKE and on OpenShift on AWS and assert that no object of this driver is created and that every control-plane claim binds on the platform's class. Neither uses this driver, so they depend on the install steps alone. Run them where the repository already runs cloud clusters. Whether they run per pull request or on a schedule follows that job.

**Acceptance criteria**

- [ ] E-11 passes on GKE and E-12 on OpenShift on AWS, or each is recorded in the test plan's gap table with the reason it does not run yet

---

## 4. Not in This Plan

| Deferred                                                               | Why                                                                                                                                                         | Where it goes                                          |
|------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------|
| Moving an existing install to the new class                            | Design Open Question 1, outside the design                                                                                                                  | A design of its own, then a work plan                  |
| Deployment documentation: root-filesystem sizing, local-path's removal | The user documentation lives outside this repository                                                                                                        | The documentation repository, once W-12 is released    |
| Manual scenarios M-01 to M-04                                          | Each needs hardware or a cluster state the e2e clusters cannot script: SELinux on RHCOS, a blocked module, power loss, an upgrade from the previous release | Run by hand from the test plan's §5 before the release |
