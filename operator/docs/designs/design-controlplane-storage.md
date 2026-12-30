<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Design Document: Node-Local Storage for the Control Plane

**Status:** Accepted  
**Author:** Christoph Engelbert (noctarius)  
**Date:** 2026-12-15 (last updated 2026-12-21)  
**Test Plan:** [`tests/test-plan-controlplane-storage.md`](../tests/test-plan-controlplane-storage.md)  
**Work Plan:** [`tasks/work-plan-controlplane-storage.md`](../tasks/work-plan-controlplane-storage.md)

---

## Phase 0: External Prerequisites

| #    | Prerequisite                                                                                                             | Kind       | Blocks                                                            | Status                                                                                             |
|------|--------------------------------------------------------------------------------------------------------------------------|------------|-------------------------------------------------------------------|----------------------------------------------------------------------------------------------------|
| P0-1 | Kubernetes 1.30 or later: `ValidatingAdmissionPolicy` (GA in 1.30) and `CSIStorageCapacity` (GA in 1.24)                 | Kubernetes | The class reservation (§6.5) and capacity-aware scheduling (§5.4) | Available: the operator's `minKubeVersion` is 1.30.0                                               |
| P0-2 | The node kernel provides loop devices (`loop` built in or loadable) and `/dev/loop-control`                              | Node OS    | Loop-file backing (§5.3.1)                                        | Detected on each node at runtime, loading the module where it is available but not loaded (§5.3.3) |
| P0-3 | external-provisioner supports distributed provisioning (`--node-deployment`) and capacity tracking (`--enable-capacity`) | Ecosystem  | Provisioning (§5.5)                                               | Available in v5.1.0, the release the operator already pins                                         |
| P0-4 | fdb-kubernetes-operator replaces a process group whose PVC spec differs from the cluster's claim template                | Ecosystem  | Resizing without volume expansion (§5.7)                          | Available: v2.13.0, `processGroupNeedsRemovalForPVC` in `internal/replacements/replacements.go`    |
| P0-5 | On OpenShift, the operator's ServiceAccount may use the `privileged` SCC                                                 | Kubernetes | Binding the plugin to the SCC (§7.2)                              | Required of the deployer, and already stated in the ClusterServiceVersion's install notes          |
| P0-6 | The node kernel provides `dm_crypt` (built in or loadable)                                                               | Node OS    | Encrypted volumes (§5.9)                                          | Detected on each node in `CreateVolume`, loading the module the way `loop` is loaded (§5.9.2)      |
| P0-7 | The API server encrypts Secrets at rest in etcd                                                                          | Kubernetes | Protection of the key-encryption key (§6.10)                      | Required of the deployer where volumes are encrypted. Not detected                                 |

Without P0-1 the class cannot be reserved and the scheduler places control-plane pods without knowing whether a node has room, so the design does not ship below 1.30. Without P0-2 a node falls back to directory backing (§5.3.2): volumes provision and work, and their size is not enforced. P0-3 and P0-4 are present in the versions the operator already deploys. Without P0-5 the plugin's pods are refused admission on OpenShift and the install holds with an event naming the missing grant. Without P0-6 a node refuses encrypted volumes, and the claim is placed on another node or stays `Pending`. Without P0-7 the key-encryption key is stored in etcd in plain form, and encryption then protects against a stolen node disk only, not against a reader of etcd or of its backups.

---

## Table of Contents

1. [Background](#1-background)
2. [Goals and Non-Goals](#2-goals-and-non-goals)
3. [Architecture Overview](#3-architecture-overview)
4. [API Changes](#4-api-changes)
5. [The Driver](#5-the-driver)
6. [Deployment by the Operator](#6-deployment-by-the-operator)
7. [Security and RBAC](#7-security-and-rbac)
8. [Failure Modes](#8-failure-modes)
9. [Observability](#9-observability)
10. [Testing Strategy](#10-testing-strategy)
11. [Migration Strategy](#11-migration-strategy)
12. [Open Questions](#12-open-questions)

Appendices:

- [Appendix A: `controlplane_types.go`](#appendix-a-controlplane_typesgo)

---

## Overview

The control plane's databases (FoundationDB and the control plane's Prometheus) need persistent volumes before any simplyblock volume can exist, so their storage cannot come from simplyblock. This design adds a second CSI driver, `controlplane-storage.csi.simplyblock.io`, that serves those volumes from the root filesystem of the node the pod runs on. It is built from the CSI driver's codebase as its own binary, ships in the `spdkcsi` image under its own entrypoint, and makes no call to the control plane at any point, so it starts and serves on a cluster whose control plane is down.

The driver is installed only where the platform provides no block-storage CSI driver of its own. On an allowlisted environment (Amazon EKS, Google GKE, Azure AKS, Oracle OKE, and OpenShift on AWS, Google Cloud, or Azure), the control plane's volumes use the class of the platform's driver and nothing of this design is installed. Where the driver is needed, the ControlPlane's installation machine installs it in two steps of its own, `ApplyingStorage` and `AwaitingStorage`, and applies FoundationDB only once the driver serves.

A volume is a preallocated file under `/var/lib/simplyblock/controlplane-storage/`, attached as a loop device with direct I/O and formatted ext4. Its size is enforced by the file's size, and the space is taken from the root filesystem when the volume is created. A node that cannot use loop devices serves a plain directory instead. That fallback is decided per node, fixed for the volume's life, and reported. Provisioning keeps a configurable share of the filesystem free, 15% by default (the kubelet's default hard eviction threshold plus a margin), and refuses any volume that does not fit above it, and every node publishes its remaining capacity so the scheduler places pods only where their volumes fit.

Each node runs its own provisioner (external-provisioner in distributed mode), so the driver has no central controller. The node plugin runs in the control plane's namespace as a DaemonSet the operator places on exactly the nodes where control-plane pods can run. The StorageClass `simplyblock-controlplane-storage` is reserved for the control plane: the driver refuses any other namespace, and a `ValidatingAdmissionPolicy` rejects such claims at admission.

The class is chosen for a control plane once, before its database first exists, by the rule the gp3 class on Amazon EKS already follows. Existing installs keep the class their volumes were claimed from. local-path-provisioner stops being a prerequisite for new installs, and an existing one the operator installed is maintained for as long as a volume uses it. Data loss on a node is acceptable by construction: FoundationDB runs at least three processes with replicated data and reseeds a lost process elsewhere, and the control plane's Prometheus runs two replicas.

---

## 1. Background

The ControlPlane reconciler claims volumes for two workloads. Each FoundationDB process claims `fdbCoordinatorDisk` (10G) through the `FoundationDBCluster` claim template (`operator/internal/controllers/controlplane/foundationdb.go`), and the control plane's Prometheus claims 20Gi per replica through the `Prometheus` resource (`prometheus.go`). Both name the class `storageClassOf` returns (`spec.go`): `spec.source.local.foundationDB.storageClassName` when set, `status.storageClassName` otherwise, and nothing at all when neither is set, in which case the claims land on the cluster's default class.

On Amazon EKS, the operator chooses a gp3 class of the EBS CSI driver and records it in `status.storageClassName`, but only while the `FoundationDBCluster` does not exist yet (`choosesEBSClass` in `prerequisites.go`). Everywhere else it installs local-path-provisioner as a prerequisite (`operator/internal/prerequisites/manifests/local-path-provisioner.yaml`) and makes its class the cluster's default when the cluster has none. The deployment documentation offers topolvm and the kubernetes-csi hostpath driver as alternatives. The chart bundled the hostpath driver until #465 removed it.

local-path-provisioner hands out directories without a size limit, so one control-plane volume can fill a node's root filesystem and push the node into DiskPressure, where the kubelet evicts pods. It is not a CSI driver, so it cannot publish `CSIStorageCapacity`, and the scheduler places pods on nodes that have no room. Its class becomes the cluster default whenever the cluster has none, which sends every customer claim without a class to the root filesystem of some node. The hostpath driver ran in the control plane's own namespace, so deleting that namespace removed the plugin before the volumes it served were unmounted, and volume teardown hung until the plugin was restored by hand.

---

## 2. Goals and Non-Goals

### Goals

- The driver is installed only on a cluster whose platform provides no block-storage CSI driver, and FoundationDB is applied only once it serves.
- The control plane's volumes provision, attach, and mount with no call to the control plane, so a cluster recovers from a full power loss without help.
- A volume never grows past its requested size on a node that provides loop devices.
- Provisioning never leaves the root filesystem below the free-space reserve (15% unless configured), counting every volume already promised on the node.
- The scheduler places a control-plane pod only on a node with room for its volume.
- The driver runs wherever a control-plane pod can run, including tainted master and infrastructure nodes, and nowhere else.
- The class serves the control plane's namespace only.
- Deleting the ControlPlane never removes the driver while its volumes are mounted, and an uninstall with the chart's cleanup script completes without manual help.
- A node without loop devices still provisions, and the unbounded volumes it holds are visible on the ControlPlane.
- A PV whose node no longer exists is removed rather than retried forever.
- When encryption is configured, a volume's data on the node's disk is unreadable without the key-encryption key, and a deleted volume's data stays unreadable even with it.
- When the KMIP key store is configured, the key-encryption key never leaves the key management server, and a connection to it can be required to use a post-quantum key exchange.
- When a recovery key is configured, an encrypted volume whose key-encryption key is lost is recovered with a private key that never has to be in the cluster before then.
- Every encrypted volume's key ends up wrapped under the newest key-encryption key and the configured recovery key, without a restart and while the volume is mounted.

### Non-Goals

- **Customer workloads.** The class is reserved (§6.5). Node-local storage for applications is simplyblock's own data path.
- **Data surviving the loss of its node.** FoundationDB and Prometheus replicate their data, and a lost node's volumes are reseeded or rebuilt elsewhere.
- **Volume expansion.** A larger claim template makes fdb-kubernetes-operator replace each process group with a new, larger volume (P0-4). `allowVolumeExpansion` stays off, and turning it on later changes nothing that exists, because the field is one of the few a StorageClass allows to be updated.
- **Snapshots, clones, and raw block volumes.** Nothing in the control plane uses them.
- **Moving existing installs off local-path, topolvm, or another class.** §11.
- **Replacing a platform's block storage.** Where the platform provides a block-storage CSI driver (§6.6), its class is used, because its volumes survive the loss of their node and spare the database a reseed.
- **Key management services other than KMIP.** The key store of §5.9.6 speaks KMIP, which HashiCorp Vault Enterprise serves with its Advanced Data Protection module, as do hardware and cloud key managers. Vault Transit, OpenBao, and the cloud providers' own APIs are not served. OpenBao ships no KMIP server yet. The KMIP store has settings of its own rather than using `StorageCluster.spec.kms`, because sbcli alone talks to that KMS, sbcli needs FoundationDB, and FoundationDB needs these volumes opened first. Both may name the same server.
- **Moving volumes between key stores.** A changed `keyStore` applies to new volumes, and the rewrap pass (§5.9.5) rewraps a volume within the store that wrapped it.
- **Integrity protection.** dm-crypt in XTS mode detects no tampering with the ciphertext. LUKS2's authenticated modes cost write throughput and space, and the threat this design meets is a disk read outside the cluster, not one rewritten in place.
- **Encrypting directory volumes.** A directory has no block device to encrypt, and fscrypt is not available on XFS, the root filesystem of RHCOS.
- **A dedicated disk.** The control plane may run on workers that never become storage nodes, and its database exists before any storage device is chosen, so the root filesystem is the only space every node is known to have.

---

## 3. Architecture Overview

```
┌──────────────────────────────────────────────────────────────────────────┐
│                       Kubernetes Control Plane                           │
│  ┌────────────────────────────────────────────────────────────────────┐  │
│  │                ControlPlaneReconciler (operator)                   │  │
│  │  1. ApplyingStorage: chooses the class (§6.6) and, for this        │  │
│  │     driver, applies namespace, RBAC, SCC binding, CSIDriver,       │  │
│  │     DaemonSet, StorageClass, policy and binding (§6.1 to §6.5)     │  │
│  │  2. AwaitingStorage: holds until the plugin serves (§6.9)          │  │
│  │  3. places the DaemonSet from the control plane's placement (§6.2) │  │
│  │  4. reads the driver's PVs into status.localStorage (§4.2)         │  │
│  │  5. removes PVs whose node is gone (§6.8)                          │  │
│  │  6. then ApplyingFoundationDB and the rest of the install          │  │
│  └────────────────────────────────────────────────────────────────────┘  │
│  ControlPlane CR  spec.source.local.{nodeSelector,tolerations,           │
│                   foundationDB.{nodeSelector,tolerations}}               │
│                   status.{storageClassName,localStorage,components}      │
└──────────────────────────────────────────────────────────────────────────┘
        │ applies, in the control plane's namespace
┌───────▼──────────────────────────────────────────────────────────────────┐
│  DaemonSet simplyblock-controlplane-storage (one pod per eligible node)  │
│  ┌──────────────────────┐ ┌───────────────────────┐ ┌─────────────────┐  │
│  │ controlplane-storage │ │ csi-provisioner       │ │ node-driver-    │  │
│  │ (privileged)         │ │ --node-deployment     │ │ registrar       │  │
│  │ Identity, Controller,│ │ --enable-capacity     │ │                 │  │
│  │ Node services        │ │ --extra-create-       │ │                 │  │
│  │                      │ │   metadata            │ │                 │  │
│  └──────────┬───────────┘ └───────────────────────┘ └─────────────────┘  │
└─────────────┼────────────────────────────────────────────────────────────┘
              │ files, loop devices, mounts on the node
┌─────────────▼────────────────────────────────────────────────────────────┐
│  /var/lib/simplyblock/controlplane-storage/                              │
│    <volume>.img    preallocated ext4 image, attached as /dev/loopN       │
│    <volume>/       directory backing, where the node has no loop devices │
│    <volume>.json   requested size and backing, written atomically        │
└──────────────────────────────────────────────────────────────────────────┘
```

**No backend API.** The driver and the operator's part of this design make no call to the control plane. Every decision is taken from the node's filesystem and from Kubernetes objects.

**One process, three CSI services.** The node plugin serves the CSI Identity, Controller, and Node services on one socket. The provisioner sidecar beside it calls `CreateVolume`, `DeleteVolume`, and `GetCapacity` for claims scheduled to its own node only, and the kubelet calls the Node service. There is no Deployment and no central controller.

**The operator owns the deployment.** Claims are created by fdb-kubernetes-operator and the prometheus-operator, exactly as today, and only their `storageClassName` changes.

---

## 4. API Changes

The design adds no kind. It changes one status field's meaning, adds one status block, adds two installation steps, adds one spec block for the reserve, and deprecates one prerequisite flag, all on `ControlPlane`. The changed and added declarations are in Appendix A.

### 4.1 `status.storageClassName`

The field already records a class the operator chose. Its doc comment widens from the gp3 class on Amazon EKS to either choice the operator makes (§6.6). The rule that it is written once, before the database first exists, and never changed is unchanged.

### 4.2 `status.localStorage`

A new block, set while the control plane's class is `simplyblock-controlplane-storage`:

```go
// UnboundedNodes lists, sorted, every node holding at least one of the
// control plane's volumes with Directory backing.
// +listType=set
// +optional
UnboundedNodes []string `json:"unboundedNodes,omitempty"`
```

The reconciler derives it from the driver's PVs (§5.6) on every pass, so it describes the volumes that exist now. It is empty on a cluster whose every node provides loop devices, which is the expected case. The plugin's DaemonSet is also reported in `status.components` as `controlplane-storage`, not essential: a running database keeps its mounts when every plugin pod is down, and only a pod that has to start or move is blocked, so zero ready makes the control plane Degraded, not Unavailable.

### 4.3 `spec.source.local.prerequisites.installLocalPathProvisioner`

Deprecated. The operator never installs local-path-provisioner again. While the flag is on, which is its default, the operator keeps upgrading a local-path-provisioner it installed earlier for as long as a PersistentVolume of `rancher.io/local-path` exists (§11). Off, it leaves an existing one alone. The field stays in the schema, because removing a field from a served version breaks every object that sets it.

### 4.4 `status.step`

`ControlPlaneStep` gains `ApplyingStorage` and `AwaitingStorage`, which come before `ApplyingFoundationDB`, and `ApplyingStorage` becomes the machine's initial step (§6.9). The enum marker and the CEL rule on `status.step`, which repeats the enum, both list the two values. A control plane recorded at any existing step keeps it.

### 4.5 `spec.source.local.localStorage.reservePercent`

The free-space reserve of §5.4, as a percentage of the filesystem:

```go
// ReservePercent is the share of each node's root filesystem that volumes of
// simplyblock-controlplane-storage never take. Unset is 15.
// +kubebuilder:validation:Minimum=0
// +kubebuilder:validation:Maximum=90
// +kubebuilder:default=15
// +optional
ReservePercent *int32 `json:"reservePercent,omitempty"`
```

The field is mutable. A change rolls the plugin's DaemonSet with the new `--reserve-percent`, and applies to the capacity published and the volumes created from then on. A volume that already exists keeps its size, so a raised reserve can leave a node below it until a volume is deleted, and that node then offers no capacity. The chart renders the field from `controlplane.localStorage.reservePercent`, default `15`, in `_bootstrap_controlplane.tpl`, next to `controlplane.storageclass.name`.

### 4.6 `spec.source.local.localStorage.encryption`

The volume encryption of §5.9, and where its key-encryption key is kept:

```go
// Encryption encrypts the volumes of simplyblock-controlplane-storage created
// from then on. Unset leaves new volumes unencrypted.
// +optional
Encryption *ControlPlaneLocalStorageEncryption `json:"encryption,omitempty"`
```

`keyStore` is required, with the values `Secret` (§6.10) and `KMIP` (§5.9.6). `kmip` holds the KMIP store's settings: `endpoint`, the server's `host:port`, an IPv6 address in brackets and the port from 1 to 65535; `keyName`, the KMIP Name of the key-encryption key, `simplyblock-controlplane-storage` when unset; `credentialsSecretRef`, a Secret in the control plane's namespace holding the client certificate as `tls.crt` and `tls.key` and, optionally, the server's CA as `ca.crt`; and `keyExchange`, `PostQuantumPreferred` when unset or `PostQuantumRequired`. A CEL rule requires `kmip` while `keyStore` is `KMIP`. `kmip` may stay set while `keyStore` is `Secret`, so volumes encrypted under the KMIP store keep staging after new volumes go back to the Secret store. The presence of the block, and not a boolean, turns encryption on. `recoveryKey` is optional and holds the public half of the recovery key of §5.9.4, in base64, as `simplyblock-recovery keygen` prints it. Its schema admits exactly the 1624 base64 characters of a public key, as does the chart. The plugin refuses to start with a value that is not a public key of the suite §5.9.4 names, or one it cannot seal under, such as a key whose X25519 half is a low-order point. The full types are in Appendix A.

The field is mutable and applies to the volumes created from then on, like `reservePercent`. Each volume records whether it is encrypted and under which key in its metadata file (§5.9.1), so a change never converts a volume, and an encrypted volume stays readable after the block is removed: the plugin reads the key-encryption key whenever a volume names it, whatever the field says. The chart renders the block from `controlplane.localStorage.encryption.keyStore`, `.recoveryKey`, and `.kmip`, all unset by default, in `_bootstrap_controlplane.tpl`, and fails to render a recovery key or a `kmip` block without a key store, a `KMIP` key store without a `kmip` block, and a `kmip` block lacking `kmip.endpoint` or `kmip.credentialsSecretRef`, whichever the key store. Removing `kmip` while volumes are wrapped by the KMIP store leaves them unable to stage until it is restored, because its settings exist nowhere else. Removing `recoveryKey` stops recovery copies being added and keeps the existing ones, and replacing it replaces them (§5.9.5).

No other CRD changes.

---

## 5. The Driver

### 5.1 Binary and Image

The driver is `csi-driver/cmd/controlplane-storage/`, a binary of its own in the CSI driver's module, and its services live in `csi-driver/internal/controlplanestorage/`. The `spdkcsi` image builds it next to `spdkcsi` and installs it as `/app/controlplane-storage`. The image already carries `e2fsprogs` and `util-linux`, and carries `cryptsetup` for encrypted volumes (§5.9). The operator runs it with that entrypoint, from the image `ownimage.Sibling` derives for the CSI driver (`operator/internal/controllers/driver/image.go`), so the plugin follows the operator's release.

The loop-device primitives (attach a file with direct I/O and autoclear, find the device attached to a file, detach, and probe `/dev/loop-control`) are a new public package, `atlas-lib/loopdev`. They are node-level primitives with no Kubernetes shape, which `atlas-lib` exists for. The LUKS2 primitives of §5.9 (format a device, open it as a mapping, close the mapping, and report whether one is open) are a second package, `atlas-lib/luks`, for the same reason. A mapping is open when device-mapper reports its name under `/sys/block/dm-*/dm/name`, not when a node exists under `/dev/mapper`, which a crash can leave behind.

The binary takes the flags below, all set by the operator:

| Flag                  | Value set by the operator                                           | Meaning                                                             |
|-----------------------|---------------------------------------------------------------------|---------------------------------------------------------------------|
| `--endpoint`          | `unix:///csi/csi.sock`                                              | The CSI socket                                                      |
| `--node-id`           | the node name, from the downward API                                | Topology value and the node's identity                              |
| `--root`              | `/var/lib/simplyblock/controlplane-storage`                         | Where volumes live, inside the container and on the host            |
| `--allowed-namespace` | the ControlPlane's namespace                                        | The only namespace `CreateVolume` accepts (§6.5)                    |
| `--reserve-percent`   | `spec.source.local.localStorage.reservePercent`, 15 when unset      | Free space kept on the filesystem holding `--root` (§5.4)           |
| `--key-store`         | `spec.source.local.localStorage.encryption.keyStore`, or empty      | The key store new volumes are encrypted with (§5.9)                 |
| `--kek-secret`        | `simplyblock-controlplane-storage-kek`                              | The Secret holding the key-encryption key (§6.10)                   |
| `--recovery-key`      | `spec.source.local.localStorage.encryption.recoveryKey`, or empty   | The public recovery key volume keys are also wrapped under (§5.9.4) |
| `--recovery-secret`   | `simplyblock-controlplane-storage-recovery`                         | The Secret a recovery's private key is put in (§5.9.4)              |
| `--kmip-endpoint`     | `spec.source.local.localStorage.encryption.kmip.endpoint`, or empty | The KMIP server, which runs the KMIP store when set (§5.9.6)        |
| `--kmip-key-name`     | `kmip.keyName`                                                      | The KMIP Name of the key-encryption key (§5.9.6)                    |
| `--kmip-credentials`  | `/etc/simplyblock/kmip`, the mounted `kmip.credentialsSecretRef`    | The directory holding `tls.crt`, `tls.key`, and `ca.crt`            |
| `--kmip-key-exchange` | `kmip.keyExchange`                                                  | Whether a classical TLS key exchange with the server is refused     |

The recovery key of §5.9.4 has a tool of its own, `simplyblock-recovery`, built from `csi-driver/cmd/simplyblock-recovery` for Linux, macOS, Windows, and FreeBSD on `amd64` and `arm64` and attached to every release with SHA-256 checksums, as `simplyblock-upgrade` is. An administrator generates the key on a workstation and opens a volume on a node whose cluster is gone, where neither the image nor a container runtime can be assumed. `simplyblock-recovery keygen --out <file>` writes a new private recovery key to the file with mode 0600, refusing an existing file, and prints its public key and ID. `simplyblock-recovery key --private-key <file> <metadata file>` prints the volume key of one volume to standard output, for `cryptsetup open --key-file -`. The HPKE code is `csi-driver/internal/recoverykey`, which the plugin imports too, and which imports the standard library only. `make -C csi-driver build-recovery` refuses a build of the tool that imports anything else, so it stays a small static binary.

### 5.2 Identity and Topology

The driver name is `controlplane-storage.csi.simplyblock.io`. `NodeGetInfo` returns the node name as the node ID and one topology segment, `topology.controlplane-storage.csi.simplyblock.io/node=<node name>`, which is what distributed provisioning requires: each node is its own segment, and the provisioner on a node handles only claims whose selected node is that node. `CreateVolume` returns the same segment as the volume's accessible topology, so the PV carries a node affinity to the node that holds its data.

### 5.3 Backing

A volume's backing is decided in `CreateVolume` and stored in two places: the volume context (`storage.simplyblock.io/backing`, value `LoopFile` or `Directory`), which the PV carries in `spec.csi.volumeAttributes` and the kubelet hands to every Node call, and the volume's metadata file.

#### 5.3.1 Loop-file backing

`CreateVolume` creates `<root>/<volume>.img` with mode 0600, allocates the requested size with `fallocate` (mode 0, so the blocks are reserved on the filesystem, not left sparse), and formats the file with `mkfs.ext4 -m 0 -E nodiscard`. Without `nodiscard`, mke2fs discards a regular file by punching it out, which leaves the image sparse again. FoundationDB's documentation recommends ext4 for its storage engines. Formatting a file needs no loop device, so a volume is complete before any pod uses it. The plugin sets `<root>` to mode 0700 at start, because the kubelet creates a hostPath directory with mode 0755. Either mode alone keeps other users on the node away from an unencrypted volume's content.

`NodeStageVolume` looks for a loop device already attached to the file through `atlas-lib/loopdev`, attaches one with direct I/O and `LO_FLAGS_AUTOCLEAR` when there is none, and mounts it at the staging path. A device matches the file by the filesystem's device and the inode, which `LOOP_GET_STATUS64` returns, and not by the path in `loop/backing_file`: the kernel renders that path through the mount the file was opened by, and after the plugin restarts that mount is gone and the path reads `/pvc-<uid>.img`. Direct I/O keeps the page cache from holding each block twice, once for the backing file and once for the loop device, and passes FoundationDB's `O_DIRECT` writes and flushes through to the backing file. Autoclear detaches the device when its last mount goes away. `NodeUnstageVolume` unmounts the staging path, which releases the device.

After a reboot no loop device exists. The kubelet calls `NodeStageVolume` again for every volume of a pod it starts, which attaches the file again, so nothing outside the CSI calls has to run at boot.

#### 5.3.2 Directory backing

`CreateVolume` creates `<root>/<volume>/`. `NodeStageVolume` is a successful no-op, because staging is a capability of the driver and not of one volume. The directory survives a reboot as it is.

On a node whose SELinux is enforcing (`/sys/fs/selinux/enforce` reads `1`), `CreateVolume` labels the directory `system_u:object_r:container_file_t:s0`, so a pod may write it however the kubelet's relabel treats a bind-mounted directory under `/var`. The kubelet then adds the pod's categories as it does for any volume. A node without SELinux, or with it permissive, is not labeled.

The size is not enforced: the volume grows until the filesystem is full. Provisioning still counts the requested size as taken (§5.4), so the node is never promised more than it has, and the operator reports the volume (§4.2, §9).

#### 5.3.3 Choosing the backing

Loop devices are detected on each node, when the plugin starts and again in every `CreateVolume`:

1. `/sys/module/loop` exists: the module is loaded, or built into the kernel.
2. Otherwise, the plugin runs `modprobe loop` against the host's `/lib/modules`, mounted read-only, and checks `/sys/module/loop` again. Where the host has an `/etc/modprobe.d`, modprobe reads it with `-C` from the host's `/etc`, which the plugin mounts read-only at `/host/etc`. The plugin mounts `/etc` rather than `/etc/modprobe.d` because the directory may be missing. The kubelet creates a missing host path, and on Talos, whose `/etc` is read-only, that creation fails and the container does not start. Reading the host's configuration means a module the host refuses (an `install loop /bin/false` line) stays unloaded. A kernel without the module, or one that refuses to load it (Talos loads only the modules its machine configuration names), leaves it absent.
3. Then the plugin opens `/dev/loop-control` and asks for a free device index (`LOOP_CTL_GET_FREE`).

Success of the last step chooses `LoopFile`, and any failure chooses `Directory`, logged with the step that failed. The probe allocates nothing that outlives it, so it runs per call and follows a module loaded after the plugin started.

The backing is never converted. A `LoopFile` volume on a node that has since lost loop devices fails `NodeStageVolume` with `FailedPrecondition` naming the cause, and FoundationDB treats the process as lost and reseeds it elsewhere. A `Directory` volume on a node that has since gained loop devices stays a directory.

### 5.4 Capacity and the Free-Space Reserve

The capacity a node offers is computed from the filesystem holding `--root`, which on every targeted distribution is the filesystem under `/var` that the kubelet also measures as `nodefs`:

```
reserve   = size × reserve-percent / 100
promised  = Σ requested size of every Directory volume on the node
          + Σ unallocated bytes of every LoopFile image on the node
available = max(0, free − reserve − promised)
```

An encrypted volume's image is its requested size plus the 16 MiB LUKS2 header (§5.9), and that larger size is what the formula and the capacity check count for it. While `--key-store` is set, `GetCapacity` reports `available` less the header as `maximum_volume_size`, so the scheduler never places a claim that `CreateVolume` then refuses. `free` is what `statfs` reports to an unprivileged user (`f_bavail`). A loop file's space is allocated when it is created, so it is already missing from `free` and is not counted again. A trim through the volume's mount punches holes in the image, and `fstrim.timer` trims every mounted filesystem, so the bytes an image does not occupy (its size less `st_blocks` × 512) stay promised: the volume can fill them again at any time. A directory volume's requested size is counted in full even though its data also reduces `free`, so the count is conservative and never optimistic.

`GetCapacity` returns `available` as both `available_capacity` and `maximum_volume_size`, and the provisioner publishes it as one `CSIStorageCapacity` object per node and StorageClass, which the scheduler consults for a `WaitForFirstConsumer` claim. `CreateVolume` repeats the computation under a node-wide mutex and refuses a request larger than `available` with `ResourceExhausted`, so two creates racing on one node cannot both pass a check that only one of them fits. A request exactly equal to `available` is accepted.

The reserve defaults to 15%: the kubelet's default hard eviction threshold, `nodefs.available<10%`, plus five points for logs, images, and the system. A kubelet configured with a stricter threshold is not detected, because reading the kubelet's configuration needs `nodes/proxy`, which is effectively cluster-admin, so such a cluster sets `reservePercent` (§4.5).

A node that runs a FoundationDB log process, a FoundationDB storage process, and a Prometheus replica holds two 10G volumes and one 20Gi volume, about 40G above its reserve. That is the sizing the deployment documentation states for the root filesystem of an eligible node.

### 5.5 Volume Lifecycle

| Call                  | Loop-file backing                                                                               | Directory backing                                                                           |
|-----------------------|-------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------|
| `CreateVolume`        | namespace check, capacity check, `fallocate`, `mkfs.ext4`, metadata file                        | namespace check, capacity check, `mkdir`, metadata file                                     |
| `DeleteVolume`        | refuse with `FailedPrecondition` while a loop device is attached, else remove file and metadata | remove directory and metadata                                                               |
| `NodeStageVolume`     | attach (or find) the loop device, mount ext4 at the staging path                                | no-op                                                                                       |
| `NodePublishVolume`   | bind-mount the staging path onto the target path                                                | bind-mount the directory onto the target path                                               |
| `NodeUnpublishVolume` | unmount the target path                                                                         | unmount the target path                                                                     |
| `NodeUnstageVolume`   | unmount the staging path, which detaches the loop device                                        | no-op                                                                                       |
| `NodeGetVolumeStats`  | `statfs` of the mounted filesystem                                                              | `statfs` of the filesystem, with the directory's usage from a walk bounded to once a minute |

**Idempotency.** The volume ID is the name the provisioner passes, the PV name (`pvc-<uid>`). A repeated `CreateVolume` for a name whose metadata file exists with the same size returns the existing volume, and one with a different size fails with `AlreadyExists`. A `CreateVolume` interrupted between `fallocate` and the metadata file leaves an image without metadata, which the next attempt for that name removes and starts again. The metadata file is written to a temporary name and renamed, so it is either absent or complete. A `CreateVolume` whose write fails removes the metadata file along with the data, because the rename may have succeeded before the directory sync failed, and the retry would otherwise return a volume without data. A `DeleteVolume` for a volume that does not exist succeeds. Every Node call checks the current mount state before acting.

An encrypted volume adds the LUKS2 steps of §5.9.1 to `CreateVolume`, `NodeStageVolume`, `NodeUnstageVolume`, and `DeleteVolume`.

**Size.** The volume's size is the request's `required_bytes`, rounded up to a 4 KiB multiple. A request without `required_bytes` fails with `InvalidArgument`, because the reserve is checked against the size the claim asked for.

**Namespace check.** `CreateVolume` reads `csi.storage.k8s.io/pvc/namespace` from its parameters, which the provisioner adds with `--extra-create-metadata`, and refuses any namespace other than `--allowed-namespace` with `PermissionDenied`.

### 5.6 Volume Context

The PV the provisioner creates carries the driver's volume context in `spec.csi.volumeAttributes`:

```yaml
spec:
  csi:
    driver: controlplane-storage.csi.simplyblock.io
    volumeHandle: pvc-6f1c2d4e-8b3a-4f57-9e1d-0c2b7a5d9e31
    fsType: ext4
    volumeAttributes:
      storage.simplyblock.io/backing: LoopFile
      storage.kubernetes.io/csiProvisionerIdentity: 1765790000000-5301-controlplane-storage.csi.simplyblock.io
  nodeAffinity:
    required:
      nodeSelectorTerms:
        - matchExpressions:
            - key: topology.controlplane-storage.csi.simplyblock.io/node
              operator: In
              values: [worker-3]
```

The backing in the PV is what the operator reads for `status.localStorage` (§4.2). The node affinity is what it reads to find a PV whose node is gone (§6.8).

### 5.7 Capabilities

| Service    | Capability                          | Advertised |
|------------|-------------------------------------|------------|
| Controller | `CREATE_DELETE_VOLUME`              | yes        |
| Controller | `GET_CAPACITY`                      | yes        |
| Controller | `EXPAND_VOLUME`, snapshots, cloning | no         |
| Node       | `STAGE_UNSTAGE_VOLUME`              | yes        |
| Node       | `GET_VOLUME_STATS`                  | yes        |
| Node       | `EXPAND_VOLUME`                     | no         |

Access modes are `SINGLE_NODE_WRITER` and `SINGLE_NODE_SINGLE_WRITER`, filesystem only. A claim asking for block mode or a shared access mode fails `CreateVolume` with `InvalidArgument`.

### 5.8 Volumes No PV Describes

The driver's PVs are the record of which volumes a node holds, and the plugin deletes a volume under its root that no PV describes. Such a volume is left when the operator removed the PVs of a node that was gone (§6.8) and the same machine joins again under its old name with its root filesystem intact. Nothing calls `DeleteVolume` for its image or directory, and the capacity computation (§5.4) counts it, so the node offers less capacity for as long as the volume stays.

The plugin sweeps its root when it starts and every ten minutes after. A sweep lists the PVs and the PersistentVolumeClaims once, then reads every metadata file under the root. A volume is kept when a PV of this driver whose `spec.csi.volumeHandle` is the volume's name names this node in its node affinity, and also while a claim exists whose UID the name carries (`pvc-<uid>`). `CreateVolume` returns before the provisioner writes the PV, and the provisioner retries that write, so a claim that still exists may still be waiting for the volume. Any other volume is deleted the way `DeleteVolume` deletes it, under the same lock, once three conditions hold. Its metadata file is older than ten minutes. Its loop file is attached to no loop device, or its directory is the source of no mount. And both lists were read in this sweep: a sweep whose list fails, or does not answer within a minute, deletes nothing. A repeated `CreateVolume` that returns an existing volume sets its metadata file's modification time to now, so the ten minutes start over whenever the provisioner asks for the volume again.

A volume whose PV names another node is deleted as well. Volume names are PV names, and a replacement process always gets a new claim and so a new name, so the copy on this node is not the data that PV refers to.

Each deletion is logged with the volume's name and emits a `ControlPlaneVolumeLeftoverDeleted` event on the node's `Node` object (§9). A volume image without a metadata file is not swept: that is an interrupted `CreateVolume`, which its retry cleans up (§5.5).

### 5.9 Encryption

With `--key-store` set, every volume `CreateVolume` creates is a LUKS2 container inside its loop file, and the filesystem lives on the dm-crypt mapping. Four keys are involved:

| Key                       | What it is                                                          | Where it is kept                                                                                   |
|---------------------------|---------------------------------------------------------------------|----------------------------------------------------------------------------------------------------|
| Data-encryption key (DEK) | The key dm-crypt encrypts the volume's blocks with, chosen by LUKS2 | The LUKS2 keyslot at the front of the image, wrapped by the volume key                             |
| Volume key                | 64 random bytes per volume, the LUKS2 passphrase                    | The volume's metadata file, wrapped by the key-encryption key                                      |
| Key-encryption key (KEK)  | One key for every volume of the control plane                       | The key store: the Secret `simplyblock-controlplane-storage-kek` (§6.10) or a KMIP server (§5.9.6) |
| Recovery key              | An ML-KEM-768 and X25519 key pair, optional                         | The public half in the ControlPlane, the private half outside the cluster                          |

The cipher is `aes-xts-plain64` with a 512-bit key, which is two AES-256 keys, and the volume key is wrapped with AES-256-GCM. Both are symmetric, so a quantum computer's search advantage halves their strength and leaves 128 bits. The recovery copy is wrapped with a hybrid of ML-KEM-768, which is built to resist a quantum computer, and X25519, so it stays secure as long as either holds. Outside the recovery copy, the asymmetric cryptography that quantum computers break appears only in the TLS connections the plugin reads the Secret or reaches the KMIP server over, and §5.9.6 covers the key exchange of the second.

The volume key is a random 64-byte string and not a password, so the keyslot is derived with PBKDF2 at its minimum of 1000 iterations. A memory-hard function such as Argon2id would add nothing against a key with no structure, and would allocate up to a gigabyte in the plugin's container on every open.

#### 5.9.1 Lifecycle

`CreateVolume` allocates the image at the requested size plus 16 MiB and asks the key store for a new volume key (§5.9.3). It formats the image with `cryptsetup luksFormat --type luks2 --cipher aes-xts-plain64 --key-size 512 --pbkdf pbkdf2 --pbkdf-force-iterations 1000 --offset 32768`, which fixes the header at 16 MiB. It then attaches the image, opens the mapping, runs `mkfs.ext4` on the mapping, closes it, and writes the metadata file with the wrapped volume key:

```json
{
  "name": "pvc-6f1c2d4e-8b3a-4f57-9e1d-0c2b7a5d9e31",
  "size": 10737418240,
  "backing": "LoopFile",
  "encryption": {
    "keyStore": "Secret",
    "keyID": "1-9f3c2a7d",
    "wrappedKey": "<base64 of the AES-256-GCM nonce and ciphertext>"
  },
  "previousEncryption": [
    {
      "keyStore": "Secret",
      "keyID": "0-4c81e0b2",
      "wrappedKey": "<base64 of the AES-256-GCM nonce and ciphertext>"
    }
  ],
  "recovery": {
    "keyID": "5d0e7b3a91c4f268",
    "wrappedKey": "<base64 of the HPKE encapsulated key and ciphertext>"
  }
}
```

`previousEncryption` holds the same volume key wrapped under older KEKs that the store still holds, newest first, and is absent until a rotation (§5.9.5). `recovery` is present when `--recovery-key` is set (§5.9.4).

The metadata file is written last, as it is for every volume, so a create interrupted before it leaves an image that the retry removes and formats again under a new volume key (§5.5). The interrupted create may also have left its mapping open, so the retry closes `controlplane-storage-<volume>` before it removes the image. The mapping is closed with a context that cannot be canceled, so a `CreateVolume` the provisioner gives up on during `mkfs` still closes it.

`NodeStageVolume` attaches the image as §5.3.1 describes, unwraps the volume key through the key store the metadata file names, and opens the mapping `controlplane-storage-<volume>` with `cryptsetup open --type luks2`. It mounts `/dev/mapper/controlplane-storage-<volume>` at the staging path. A mapping already open is used as it is, so a repeated call opens nothing. The mapping holds the loop device open, so autoclear detaches the device only once the mapping is closed. A mount that fails after the call opened the mapping closes the mapping again, because the kubelet calls no `NodeUnstageVolume` after a failed stage and the volume could otherwise never be deleted.

`NodeUnstageVolume` unmounts the staging path and closes the mapping when it is open, which detaches the loop device.

`DeleteVolume` and the sweep (§5.8) refuse an image attached to a loop device, as for any volume, which covers an open mapping. Before the image is removed, its first 16 MiB are overwritten with zeros and synced, which destroys both copies of the LUKS2 header and its keyslots. The DEK then exists nowhere, so blocks of the image that the filesystem holding `--root` has not reused yet stay unreadable to whoever holds the KEK and the disk. The metadata file, with the wrapped volume key, is removed after the image.

#### 5.9.2 Requirements on the Node

An encrypted volume needs a loop device and dm-crypt. `CreateVolume` loads `dm_crypt` the way §5.3.3 loads `loop`, checking `/sys/module/dm_crypt` before and after `modprobe`, and `NodeStageVolume` does the same before it opens a mapping, because after a reboot nothing else may have loaded the module. When either is missing, `CreateVolume` fails with `FailedPrecondition` naming the cause, and never falls back to a directory: a directory volume would hold the data in plain form on a cluster that asked for it encrypted.

The plugin runs `cryptsetup` in its container against the host's `/dev`, with `DM_DISABLE_UDEV=1` so libdevmapper creates the mapping's node itself rather than waiting for a udev that does not run in the container. `cryptsetup open` passes `--disable-keyring`, so the DEK is handed to dm-crypt directly rather than through the kernel keyring, which a container's keyring namespace may not reach. The volume key is passed to `cryptsetup` on standard input (`--key-file -`), never in an argument or a file.

#### 5.9.3 Key Store

The driver reaches the KEK through one interface, so a key management service is a second implementation and not a change to the volume lifecycle:

```go
// WrappedKey is a volume key as its key store wrapped it.
type WrappedKey struct {
	// KeyStore names the store that wrapped the key, which is the store that
	// unwraps it.
	KeyStore string `json:"keyStore"`
	// KeyID names the key-encryption key inside that store.
	KeyID string `json:"keyID"`
	// Wrapped is the store's ciphertext.
	Wrapped []byte `json:"wrappedKey"`
}

// KeyStore creates and returns the keys of encrypted volumes.
type KeyStore interface {
	// Name is the value of --key-store that selects the store.
	Name() string
	// NewKey returns a new volume key for the named volume, and the same key
	// wrapped for the metadata file.
	NewKey(ctx context.Context, volume string) (key []byte, wrapped WrappedKey, err error)
	// Key unwraps the volume key of the named volume. A key wrapped for
	// another volume is refused.
	Key(ctx context.Context, volume string, wrapped WrappedKey) ([]byte, error)
	// Wrap wraps a volume key the store did not create, recovered from its
	// recovery copy, under the store's newest key-encryption key.
	Wrap(ctx context.Context, volume string, key []byte) (WrappedKey, error)
	// Rewrap returns the volume key wrapped under the store's newest
	// key-encryption key, and false when it already is.
	Rewrap(ctx context.Context, volume string, wrapped WrappedKey) (WrappedKey, bool, error)
	// Holds reports whether the store still holds the key-encryption key a
	// volume key is wrapped under.
	Holds(ctx context.Context, wrapped WrappedKey) (bool, error)
}
```

`NewKey` generating the key is what a key management service provides as one call (Vault Transit's `datakey`, AWS KMS's `GenerateDataKey`), and `Wrap` and `Rewrap` are its `encrypt` and `rewrap` (AWS KMS's `Encrypt` and `ReEncrypt`). Binding the wrapped key to the volume's name is the associated data of an AEAD wrap, which both offer. A volume's metadata file names its store, so volumes of different stores are served side by side, and changing `--key-store` affects new volumes only.

The `Secret` store reads the Secret `--kek-secret` in `--allowed-namespace`. Each entry of its `data` is one KEK of 32 bytes, keyed by its ID: a decimal version, a hyphen, and eight random hexadecimal digits (`1-9f3c2a7d`). The random part tells a KEK apart from one created again under the same version after the Secret was lost, so a volume wrapped under the lost key reports its key as missing rather than failing to decrypt. `NewKey` draws 64 bytes from `crypto/rand` and seals them with AES-256-GCM under the KEK with the highest version, with a random 96-bit nonce and the volume's name as associated data, and records that KEK's ID. `Key` opens the ciphertext with the version the key ID names. An entry whose ID or length does not fit is skipped with a warning, so one bad entry cannot stop every volume from staging, and a Secret without one valid KEK fails. `NewKey`, `Wrap`, and `Rewrap` read the Secret on every call, so a KEK added for rotation is used from the next volume on, and `CreateVolume` needs the API server as the provisioner calling it does. `Rewrap` opens the key under the KEK its ID names and seals it again under the newest, with a new nonce. `Holds` reads the Secret and reports whether it has an entry under the wrap's key ID, valid or not, because an entry that fails to load may be repaired. A wrap of another store counts as held, because the `Secret` store cannot judge it. `Key` reads the Secret only for a key ID the store does not hold in memory, so volumes stage while the API server is unreachable as long as the plugin has read the Secret once since it started.

When the wrap in `encryption` fails with `FailedPrecondition`, `NodeStageVolume` tries the wraps of `previousEncryption` in order and uses the first that opens, so a volume stages while its newest KEK is missing from the Secret. A volume key that cannot be unwrapped from any of them fails `NodeStageVolume`: `Unavailable` when the Secret cannot be read for any reason, including its absence, which the kubelet retries, and `FailedPrecondition` when the metadata names a store the plugin does not run or a key ID the Secret does not hold, or when the ciphertext does not open.

#### 5.9.4 Recovery Key

The recovery key is a second, independent wrap of every volume key, under a public key whose private half the cluster does not hold. Losing the KEK then loses no volume, and a compromise of the cluster exposes no recovery copy, because the plugin can seal under the public key and never open what it sealed.

The wrap is HPKE (RFC 9180) in base mode with the KEM `MLKEM768-X25519` (KEM ID `0x647a`), the KDF `HKDF-SHA256`, and the AEAD `AES-256-GCM`, from Go's `crypto/hpke`. The HPKE `info` is `simplyblock controlplane-storage recovery v1`, a zero byte, and the volume's name, so a recovery copy opens for its own volume only. A recovery copy is the HPKE encapsulated key followed by the ciphertext, 1200 bytes for a 64-byte volume key. The public key is 1216 bytes, 1624 characters in base64, and the private key is the 32-byte seed the KEM derives both halves from. The recovery key's ID is the first eight bytes of the SHA-256 of the public key, in hexadecimal, so two keys never share an ID whoever generated them, and a volume records which key its copy is under.

`CreateVolume` seals the new volume key under `--recovery-key` and records the copy in the metadata file beside the KEK's wrap. A volume created before the key was configured, or under an earlier recovery key, is given a copy by the next rewrap pass (§5.9.5).

A KEK that is lost is recovered in the cluster:

1. The reconciler has created a new KEK Secret (§6.10), so new volumes provision again, and each existing volume reports its key ID as missing.
2. The administrator creates the Secret `simplyblock-controlplane-storage-recovery` in the control plane's namespace, with the private key file as its `privateKey` entry.
3. Each node's next rewrap pass opens the recovery copy of every volume whose KEK is missing, wraps the key under the newest KEK, and writes the metadata file. `ControlPlaneVolumeKeyRecovered` lands on the node's `Node` object for each volume, and the kubelet's next retry stages it.
4. Once every node has reported its volumes, the administrator deletes the recovery Secret, generates a new recovery key, and sets it as `recoveryKey`. The next pass seals every volume under the new key and replaces the old copies.

The private key was readable in the cluster during the recovery, by anyone who may read Secrets in the namespace and in etcd and its backups, and it opens every copy sealed under it, on every disk that holds one. Replacing it is what keeps a disk that leaves the cluster later unreadable to that key.

The plugin reads the recovery Secret at most once per pass, and only in a pass that finds a volume to recover. It holds the private key for that pass only, and a Secret it cannot read fails that volume with `Unavailable`. On a node whose cluster is gone, `simplyblock-recovery key` opens the recovery copy from the metadata file and prints the volume key, which `cryptsetup open --key-file -` reads, so the volume is readable with the node's disk and the private key alone.

#### 5.9.5 Rewrapping

Each plugin runs a rewrap pass over the encrypted volumes under its root after every sweep (§5.8), every ten minutes and once at start. For each volume it holds the lock that every create and delete holds and reads the metadata file again. Then:

- It asks the store the volume names to `Rewrap` the key under its newest KEK, which a rotation (§6.10) makes a different one.
- When that store cannot produce the key from what it holds (`FailedPrecondition`: a key ID the Secret lacks, or a wrap that does not open), it opens the first of the volume's previous wraps that opens and wraps the key under the newest KEK. When none opens and the volume has a recovery copy, it recovers the key as §5.9.4 describes.
- It keeps every wrap the new one replaces in `previousEncryption`, newest first, as long as the store `Holds` its KEK, and drops a wrap once the store answers that its KEK is gone. An error from the store drops nothing.
- When `--recovery-key` is set and the volume's copy is absent or under another recovery key, it seals the key under the configured one.

A volume whose wraps changed gets its metadata file written atomically, as §5.5 writes it, and a volume whose `encryption` or `recovery` changed gets `ControlPlaneVolumeKeyRewrapped` on the `Node`. Dropping a previous wrap is logged without an event. The LUKS2 header and the data are untouched, because the volume key, the LUKS2 passphrase, does not change, so a volume is rewrapped while it is mounted. The metadata file is written to a temporary file, synced, renamed over the old one, and the directory is synced before the event is emitted. A crash leaves either the old file or the new one, and the new one still carries the old wrap. An event therefore reports a wrap that a power loss cannot undo.

A pass leaves the recovery copy of a volume in place when `--recovery-key` is unset, so removing the recovery key from the ControlPlane never removes a way back. A failure to rewrap one volume is logged and does not stop the pass, and the next pass tries again.


#### 5.9.6 KMIP Key Store

The `KMIP` store keeps the KEK in a key management server that speaks KMIP 1.4, through `github.com/ovh/kmip-go`, pinned to one version because its releases before 1.0 change its API. The KEK is an AES-256 symmetric key the administrator creates on the server with the Name `--kmip-key-name` and activates, and the server never hands it out: every wrap and unwrap is a KMIP `Encrypt` or `Decrypt` the server performs. The operator never creates, rotates, or destroys it, because it holds no credentials for the server.

The store's newest KEK is found with `Locate` by Name, object type `SymmetricKey`, and state `Active`. When more than one key carries the Name, as during a rotation that left the previous key active, the one with the latest `Activation Date` is the newest. The later unique identifier breaks a tie, the longer one first and then the lexically larger, so the counters a server such as PyKMIP assigns order numerically. UUIDs of one length keep their lexical order, which says nothing about their age but makes every node choose the same key. A server that reports no `Activation Date`, as PyKMIP does, is ordered by identifier alone. A rotation is a KMIP `ReKey` on the server, or a new key with the same Name activated, and the rewrap pass of §5.9.5 moves every volume to it as it does for the Secret store.

A `ReKey` deactivates the previous key, and moving a volume off it needs one `Decrypt` under it. KMIP permits decryption under a `Deactivated` key and some servers, Cosmian KMS among them, perform it. Others refuse it, PyKMIP with `Permission Denied`, and on such a server a `ReKey` leaves every volume with no wrap that opens, short of the recovery key. There the rotation is a new active key with the same Name, and the previous key is deactivated only once a rewrap pass has moved every volume off it, which the `ControlPlaneVolumeKeyRewrapped` events and the volumes' metadata show. No active key with the Name fails `CreateVolume` with `FailedPrecondition` naming the Name.

`Wrap` sends the server an `Encrypt` under the newest key's unique identifier, with AES in GCM mode, a 16-byte tag, and a random 12-byte nonce the plugin draws. The plaintext is the volume's name, prefixed with its length as two bytes, followed by the 64-byte volume key, and `Key` refuses a decrypted plaintext that names another volume. The name sits in the plaintext rather than in GCM's additional authenticated data because servers differ in whether they accept the latter, while every server that offers GCM authenticates the plaintext. The metadata file records the key store `KMIP`, the unique identifier as the key ID, and the nonce, the tag, and the ciphertext in the wrapped key: a version byte, then the nonce and the tag each prefixed by its length in one byte, then the ciphertext. A server that returns the tag inside the ciphertext instead of separately is served too, because the tag's length is then zero and `Decrypt` gets the ciphertext as the server returned it. `Rewrap` is a `Decrypt` followed by an `Encrypt` under the newest key, because KMIP has no operation that does both.

`Holds` reads the key's `State` with `GetAttributes`, and answers that the store no longer holds it only when the server reports the key as `Destroyed` or `Destroyed Compromised`. A `Deactivated` or `Compromised` key still decrypts in KMIP, so the previous wraps under it are kept. A key the server does not find is held too, because servers also answer not found for a key the client is not permitted to see, after a renewed certificate changed identity or the endpoint moved to another tenant, and dropping wraps on a configuration error would discard the fallback the previous wraps are kept for. On a server that removes a destroyed key outright instead of keeping it as `Destroyed`, as PyKMIP does, no previous wrap is ever dropped, and a volume's metadata grows by one wrap of about 200 bytes per rotation. A result of not found, `Key Value Not Present`, `Cryptographic Failure`, or `Illegal Operation` fails `Key` with `FailedPrecondition`, which sends `NodeStageVolume` and the rewrap pass to the previous wraps and the recovery copy. Servers refuse a key outside the `Active` state with reasons of their own, `Permission Denied` among them, so when the server refuses a `Decrypt` with any other reason, `Key` reads the key's `State` and fails with `FailedPrecondition` when the key is missing or not active. Any other failure, and a server that cannot be reached, is `Unavailable`, so the kubelet retries and the rewrap pass drops nothing.

The plugin connects on first use, not at start, so it starts and serves volumes of the Secret store while the server is unreachable, and the library reconnects a broken connection on the next request. Mutual TLS authenticates both sides. The client certificate and key are read from `--kmip-credentials` on every handshake, so a renewed certificate the kubelet writes into the mounted Secret is used without a restart. `ca.crt`, when present, replaces the system's trusted roots and is read whenever the plugin opens a connection: at the first request, and after a request that failed in transport closed the previous one. A refusal from the server keeps the connection, and the library reconnects with the configuration it was given. A changed CA therefore takes effect at the next new connection, and an open connection keeps the CA it was opened with.

A recording of that connection made today reveals the volume keys to whoever breaks its key exchange later, because `Encrypt` carries the key to the server and `Decrypt` carries it back. The plugin offers the hybrid group `X25519MLKEM768` first in TLS 1.3, as Go does by default, and records the group the server chose. With `--kmip-key-exchange=PostQuantumPreferred` a server that chooses a classical group is still used, and the plugin emits `ControlPlaneKMSKeyExchangeClassical` on its `Node` once per process. With `PostQuantumRequired` the plugin offers `X25519MLKEM768` alone, requires TLS 1.3, and refuses a handshake that ends with another group, which fails the call with `Unavailable` and a message naming the group. The certificates stay classical, because forging one requires breaking it during the handshake and not later.

The KMIP server is a dependency of every encrypted volume's staging. After a full power loss the control plane's database starts only once the server answers, so the server must not run on these volumes or on simplyblock's, and a server outside the cluster is what this store is for. Vault Enterprise implements KMIP 1.4 with `Encrypt` and `Decrypt` since 1.11. Each server the store is used with is tested with it, because the library is developed against one vendor's server and KMIP servers differ in the optional parts of the protocol.
---

## 6. Deployment by the Operator

The ControlPlane's installation machine applies every object below in its `ApplyingStorage` step, and waits for the plugin in `AwaitingStorage`, both before FoundationDB (§6.9). The objects exist only while the control plane's class (§6.6) is `simplyblock-controlplane-storage`, every later install step applies them again, and once the install is complete the steady state re-applies them with everything else the install created.

### 6.1 Namespace

The plugin runs in the control plane's namespace, which is the operator's own (#204), under the DaemonSet writes the operator holds there. Its objects are named `simplyblock-controlplane-storage`. The namespace already admits privileged pods, because the CSI driver's node plugin runs there too, so the plugin adds no Pod Security requirement.

None of the plugin's objects carries an owner reference to the ControlPlane, and each carries the `storage.simplyblock.io/managed-by` label instead. Deleting the ControlPlane would otherwise have the garbage collector remove the plugin together with the FoundationDB and Prometheus pods, and a volume cannot be unmounted once the plugin serving it is gone.

Deleting the namespace itself removes the plugin pods together with every other pod, in no order, so a pod whose plugin left first stays `Terminating` with its volume mounted. An uninstall therefore runs in order, which the chart's cleanup script follows: it deletes every other workload, then the claims of the class, waiting while the plugin deletes each volume's file on its node, then the plugin, and the namespace last.

### 6.2 Placement

The plugin has to run on every node where a pod claiming the class can run: the FoundationDB processes, placed by `foundationDBNodeSelector` and `foundationDBTolerations`, and the control plane's Prometheus, placed by `spec.source.local.nodeSelector` and `tolerations`. The DaemonSet's placement is the union of the two:

- **Node affinity:** a required node affinity with one `NodeSelectorTerm` per placement. Terms are ORed, so a node matching either selector qualifies. Either selector being empty means every node, and then no affinity is set.
- **Volume holders:** one further term, on the label `controlplane-storage.simplyblock.io/holder`, which the operator puts on every node that holds a PV of the driver. The label goes on with a node's first PV and comes off with its last, and the nodes a placement selects carry it as well. The term names no node, so holders come and go without a change to the pod template, and the plugin is never restarted on every node for one of them. The label does not depend on the placement labels: when a placement label is taken off a holder's Node, or a placement changes in the spec, the plugin stays on that node until its volumes are unmounted and deleted. The label stays past the last PV while a pod on the node that has not ended still names a claim of the class, or a claim that is gone in the control plane's namespace, because its volume can still be mounted. The operator labels the holders before it writes the DaemonSet. When it cannot label a holder outside both placements, it leaves the DaemonSet as it is, applies everything else of that pass, and returns the failure at the end so the pass is retried. A holder that a placement selects keeps the plugin without the label, so a failure to label it is logged and retried. An operator that named each holder in a `matchFields` term on `metadata.name` is upgraded in that order, so no holder loses the plugin between the two renderings. A PV of the driver that is created or deleted wakes the operator, and so does a Node whose holder label is put on or taken off, so a label removed by hand is put back within that pass. The DaemonSet controller sees the same change and removes the plugin from a holder outside both placements until the label is back: the watch shortens the absence and does not prevent it. The labels are not removed when the ControlPlane is deleted or moves to another class. They select nothing then and can be removed by hand. A holder whose Node is gone is passed over. The first pass of an upgraded operator changes the pod template once, which restarts the plugin on every node one time.
- **Tolerations:** the union of both toleration lists, deduplicated. The DaemonSet controller adds the tolerations every DaemonSet carries (not-ready, unreachable, disk-pressure, memory-pressure, PID-pressure, and unschedulable), so the plugin stays on a node under DiskPressure.
- **Priority:** `system-node-critical`, so the kubelet evicts it last under resource pressure, after the pods whose volumes it serves.

The update strategy is `RollingUpdate` with `maxUnavailable: 1`. A restarting plugin leaves its mounts in place, because they were propagated to the host (§7.1).

### 6.3 CSIDriver

```yaml
apiVersion: storage.k8s.io/v1
kind: CSIDriver
metadata:
  name: controlplane-storage.csi.simplyblock.io
spec:
  attachRequired: false
  podInfoOnMount: false
  storageCapacity: true
  fsGroupPolicy: File
  seLinuxMount: false
  volumeLifecycleModes: [Persistent]
```

`storageCapacity: true` is what makes the scheduler consult the published capacity. `seLinuxMount` is off because a directory volume is a bind mount, which cannot take a `context=` mount option, so the kubelet relabels the volume's contents instead, which it does for every CSI filesystem volume on an SELinux-enforcing node.

### 6.4 StorageClass

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: simplyblock-controlplane-storage
provisioner: controlplane-storage.csi.simplyblock.io
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
allowVolumeExpansion: false
parameters:
  csi.storage.k8s.io/fstype: ext4
```

The class never carries `storageclass.kubernetes.io/is-default-class`, and the operator removes the annotation if something sets it.

### 6.5 Reservation

Kubernetes has no permission for using a StorageClass, so the class is reserved twice. The driver refuses a claim from any namespace but the ControlPlane's (§5.5), which holds however the cluster is configured. A `ValidatingAdmissionPolicy`, `simplyblock-controlplane-storage`, refuses a new PVC naming the class, and its binding applies it to every namespace but the ControlPlane's through a `namespaceSelector` on `kubernetes.io/metadata.name`, so the claim is rejected with a message when it is created rather than sitting in `Pending`. The policy is applied before the class. A policy is evaluated in the API server, so it costs nothing to serve and never makes a claim wait on the operator. `design-pnfs-mds-vm.md` §5.3 reserves its state class the same way.

### 6.6 Choosing the Class

`ApplyingStorage` decides the class. `storageClassOf` keeps its precedence, and the choice that fills `status.storageClassName` follows the platform:

| Situation                                                                                           | Class used                                                          |
|-----------------------------------------------------------------------------------------------------|---------------------------------------------------------------------|
| `spec.source.local.foundationDB.storageClassName` is set                                            | that class                                                          |
| `status.storageClassName` is set                                                                    | that class                                                          |
| Neither, the `FoundationDBCluster` does not exist, and the platform provides a block-storage driver | the platform's class (below), recorded in status                    |
| Neither, the `FoundationDBCluster` does not exist, and the platform provides none                   | `simplyblock-controlplane-storage`, recorded in status              |
| Neither, and the `FoundationDBCluster` exists                                                       | none: the claims keep using the default class, as they were created |

The platform's class comes from an allowlist of environments and the one driver each provides. An environment is the distribution `inventory.DetectEnvironment` (`atlas-lib/inventory`) reports together with the cloud provider, which `inventory.Environment` gains as a field read from the `spec.providerID` prefix every cloud's node controller sets (`aws://`, `gce://`, `azure://`, `oci://`). The provider is set only when every node carrying a `providerID` names the same one, so a cluster mixing clouds, or one whose nodes carry none, has no provider. A cluster whose environment is not listed has no platform class, whatever its default StorageClass is.

| Distribution | Provider | Driver                            | Class                                                                                          |
|--------------|----------|-----------------------------------|------------------------------------------------------------------------------------------------|
| EKS          | `aws`    | `ebs.csi.aws.com`                 | a gp3 class, with the driver and the class installed as prerequisites when missing (unchanged) |
| GKE          | `gce`    | `pd.csi.storage.gke.io`           | the default class when the driver provisions it, else `standard-rwo`                           |
| AKS          | `azure`  | `disk.csi.azure.com`              | the default class when the driver provisions it, else `managed-csi`                            |
| OKE          | `oci`    | `blockvolume.csi.oraclecloud.com` | the default class when the driver provisions it, else `oci-bv`                                 |
| OpenShift    | `aws`    | `ebs.csi.aws.com`                 | the default class when the driver provisions it, else `gp3-csi`                                |
| OpenShift    | `gce`    | `pd.csi.storage.gke.io`           | the default class when the driver provisions it, else `standard-csi`                           |
| OpenShift    | `azure`  | `disk.csi.azure.com`              | the default class when the driver provisions it, else `managed-csi`                            |

An allowlisted environment without a class of its driver uses `simplyblock-controlplane-storage`. Where several classes are marked default, the one Kubernetes itself picks for a claim without a class, the most recently created, is the default class here. A deployment that wants another driver, on any environment, names its class in `spec.source.local.foundationDB.storageClassName`.

The class is recorded before the database exists and never afterward, because a different class in the claim template replaces every FoundationDB process group one at a time (P0-4) and fails every later apply of the Prometheus StatefulSet, whose claim template the API server refuses to change. The driver's objects are applied only when the class in use is `simplyblock-controlplane-storage`, whether chosen or named in the spec.

### 6.7 Ownership and Upgrades

The namespace, the CSIDriver, the StorageClass, the admission policy, and its binding are cluster-scoped or live outside the ControlPlane's namespace, so none can carry an owner reference to it. They carry `app.kubernetes.io/managed-by: simplyblock-operator` and `app.kubernetes.io/part-of: simplyblock-controlplane-storage`, and like every prerequisite they outlive the ControlPlane, because the volumes they serve outlive it too.

The plugin's image is the operator's sibling `spdkcsi` image, so an operator upgrade rolls the DaemonSet. The provisioner and registrar sidecars are the images the operator pins for the CSI driver (`operator/internal/controllers/driver/sidecars.go`), and on OpenShift the same Red Hat builds the CSI driver uses there.

### 6.8 PVs Whose Node Is Gone

In distributed provisioning only the provisioner on a PV's node deletes the PV. When the node is gone, a released PV stays with its provisioner finalizer forever. The reconciler lists the driver's PVs, and for each one whose node affinity names a node with no `Node` object and whose phase is `Released` or `Failed`, it removes `external-provisioner.volume.kubernetes.io/finalizer` and deletes the PV. A `NotReady` node is not gone, and its PVs are left alone. The operator touches no host. When the node joins again under the same name with its root filesystem, the plugin there deletes the volumes the removed PVs described (§5.8).

### 6.9 Install Steps

The installation machine (`operator/internal/controllers/controlplane/graphs.go`) gains two steps at its head, and stays a line:

```
  (new ControlPlane)
    │
    ▼
  ApplyingStorage       ← decide the class (§6.6) and record it in status;
    │                     for this driver, apply §6.1 to §6.5
    │  applied
    ▼
  AwaitingStorage       ← for this driver, hold until the plugin serves;
    │                     for any other class, done at once
    │  serving
    ▼
  ApplyingFoundationDB  ← unchanged from here on
    │
    ▼
  AwaitingFoundationDB → BuildingIndices → ApplyingAPI → AwaitingAPI
```

Both steps run on every install, so the graph keeps one path. With a class other than `simplyblock-controlplane-storage`, `ApplyingStorage` records the class and applies nothing, and `AwaitingStorage` finishes on the pass that enters it. The EBS driver and the gp3 class on EKS stay prerequisites, installed before the machine runs as today.

`AwaitingStorage` is finished when the plugin can serve the first FoundationDB claims:

```
needed  = min(desiredNumberScheduled, coordinators + 1)
done    = desiredNumberScheduled ≥ 1
          and numberReady ≥ needed
          and at least `needed` nodes publish a CSIStorageCapacity
              for the class of at least one FoundationDB volume (10G)
```

`coordinators + 1` is the number of workers FoundationDB's log class asks for when it spreads one process per worker (`decideFDBSpread` in `fdb_placement.go`), and a cluster with fewer eligible nodes needs only the ones it has. While it holds, the step reports what it waits on through the existing `AwaitingDependency` event and `status.message`: no node in the plugin's placement, the plugin ready on `n` of `needed` nodes, or `n` of `needed` nodes with room for a FoundationDB volume.

Every pass of `AwaitingStorage` applies the driver's objects again before it counts, as the steady state does. A plugin an earlier operator built wrong is then repaired by an upgraded operator while the install waits, instead of holding the install past its deadline. An apply of unchanged objects changes nothing on the server. Every later install step applies them again too, so a setting the FoundationDB claims fail on, such as an unreachable KMIP endpoint, is corrected by editing the ControlPlane while the install holds, and does not wait for the steady state that the failing claims keep the install from reaching.

The step gates FoundationDB only. The control plane's Prometheus is applied later, in `ApplyingAPI`, with the management API's objects, and it is a non-essential component, as it is today. A cluster with room for FoundationDB but not for two 20Gi Prometheus volumes on two nodes finishes the install, and its Prometheus pods stay `Pending` with the scheduler's capacity message while the control plane reports Degraded.

| Step              | Deadline   | Covers                                                                |
|-------------------|------------|-----------------------------------------------------------------------|
| `ApplyingStorage` | 10 minutes | a handful of writes, like the other apply steps                       |
| `AwaitingStorage` | 15 minutes | pulling the `spdkcsi` image on a cold node and the plugin registering |

As for every install step, an expired deadline emits `StepDeadlineExceeded` and the step keeps being performed, so the install continues once whatever held it is fixed.

| Condition                                                 | Step              | Result                                                                                       |
|-----------------------------------------------------------|-------------------|----------------------------------------------------------------------------------------------|
| Operator restarts in either step                          | either            | The step is performed again. Every apply is idempotent and the wait is read from the cluster |
| An apply is refused (RBAC, SCC binding, admission)        | `ApplyingStorage` | Error and requeue, the API server's message in `status.message`                              |
| No node in the plugin's placement                         | `AwaitingStorage` | Holds, naming the placement                                                                  |
| Every eligible node is too full for a FoundationDB volume | `AwaitingStorage` | Holds, naming how many nodes have room                                                       |
| The spec names another class while the step is held       | `AwaitingStorage` | The class was already recorded, so the step keeps waiting on this driver                     |

An install interrupted by an operator upgrade, recorded at `ApplyingFoundationDB` with no `FoundationDBCluster` applied and no class chosen, is moved back to `ApplyingStorage`, the way an unrecognized step is moved to the initial one today. Its database does not exist yet, so the class can still be chosen.

### 6.10 The Key-Encryption Key

While `spec.source.local.localStorage.encryption.keyStore` is `Secret`, the reconciler creates the Secret `simplyblock-controlplane-storage-kek` in the ControlPlane's namespace when it does not exist, with one entry holding 32 bytes from `crypto/rand` under an ID of version 1 (§5.9.3). It never updates or deletes the Secret, and gives it no owner reference, so neither removing the `encryption` block nor deleting the ControlPlane removes the key that existing volumes need. The Secret carries the labels of §6.7 and not `storage.simplyblock.io/managed-by`, which marks an object the operator may delete. It is created before the DaemonSet is applied, so the plugin never starts encrypting without a key to read.

The KEK protects every encrypted volume of the control plane, so losing the Secret loses every FoundationDB replica at once. It belongs in the cluster's backup with the rest of the control plane's namespace. The reconciler creates a new Secret as soon as one is missing, so a restore merges the backed-up entries into the Secret that exists rather than skipping it or replacing it: skipping keeps the old volumes' KEK lost, and replacing loses the KEK of every volume created since. Its own protection at rest is etcd's encryption of Secrets (P0-7).

Rotation adds an entry with the next version and eight random hexadecimal digits, which new volumes are wrapped under from then on. The rewrap pass of §5.9.5 moves every existing volume to it within one sweep interval of each node seeing the entry. Each volume keeps its wrap under the old entry in `previousEncryption`, so removing the new entry again, or reverting the Secret to a version without it, loses no volume: each stages through its previous wrap, and the next pass wraps it under the newest entry left. The old entry can be removed once no volume's `encryption` names it any more (Open Question 2), and the next pass drops the previous wraps under it. Once the old entry is removed, a backup of the Secret taken before the rotation is no longer enough. The reconciler never rotates on its own.

With the `KMIP` store the KEK is the administrator's, on the server, and the reconciler creates no Secret for it. It mounts `kmip.credentialsSecretRef` into the plugin at `/etc/simplyblock/kmip`, read-only and with mode 0400, and never reads it itself. A missing credentials Secret keeps the plugin's pods from starting, which `AwaitingStorage` reports.

The recovery Secret, `simplyblock-controlplane-storage-recovery`, is the administrator's: the reconciler never creates, reads, or deletes it, and it exists only during a recovery (§5.9.4).

---

## 7. Security and RBAC

### 7.1 The Node Plugin

The plugin container is privileged. It mounts the kubelet's `pods` and `plugins` directories with `mountPropagation: Bidirectional`, so its staging and bind mounts appear on the host and in the consuming pod, and the kubelet allows that propagation in a privileged container only. It mounts the host's `/dev`, because loop devices are created on the host after the container started. It mounts the host's `/lib/modules` and `/etc` read-only to load `loop` (§5.3.3), and `--root` from the host. It uses no host network and no host PID namespace. The plugin container is pulled with the control plane's `spec.source.local.imagePullPolicy`, because it runs from the operator's tag, which on a development build is a moving one. The provisioner and registrar sidecars are unprivileged.

This is the privilege every Linux CSI node plugin holds, and the same the hostpath driver, topolvm, and local-path-provisioner's helper pods held on these nodes before. The `rbac-hardening` justification is that mounting into another pod's volume directory is impossible without it.

### 7.2 OpenShift

The plugin's ServiceAccount is bound to `system:openshift:scc:privileged` by a RoleBinding, `simplyblock-controlplane-storage-scc-privileged`, in the control plane's namespace. The operator may create the binding because its own ServiceAccount already uses that SCC (P0-5), and the API server allows binding a role whose permissions the binder holds. The control plane's namespace needs no new grant.

### 7.3 RBAC

The plugin's ServiceAccount carries what a distributed external-provisioner needs and nothing else. The plugin's own sweep (§5.8) lists PVs and claims and creates its event with the same grants. A ClusterRole grants `get`, `list`, `watch`, and `update` on `persistentvolumeclaims`, because a claim a node refused for capacity is sent back to the scheduler by removing its selected-node annotation. It grants `get`, `list`, and `watch` on `storageclasses`, `nodes`, and `csinodes`, `get`, `list`, `watch`, `create`, `patch`, and `delete` on `persistentvolumes`, and `create` and `patch` on `events`. A Role in the control plane's namespace grants `get`, `list`, `watch`, `create`, `update`, `patch`, and `delete` on `csistoragecapacities`, and `get` on `pods` and `daemonsets` to resolve the capacity owner. The same Role grants `get` on `secrets` restricted by `resourceNames` to `simplyblock-controlplane-storage-kek`, the Secret the key store of §5.9.3 reads, and `simplyblock-controlplane-storage-recovery`, the Secret a recovery puts the private key in (§5.9.4). The plugin cannot list, watch, or write any Secret. The KMIP credentials reach it as a volume the kubelet mounts, so they need no grant. The registrar needs no Kubernetes permission.

Whoever may update the ControlPlane controls `recoveryKey`, and within one pass every volume key is sealed under the public key that writer chose, replacing the copies under the previous one. That grants nothing the writer lacks already, because the same writer chooses the plugin's image, but it makes the ControlPlane part of the key's custody. `ControlPlaneVolumeKeyRewrapped` names the recovery key's ID on every volume it reseals.

The operator gains `get`, `create`, and `patch` on `validatingadmissionpolicies` and `validatingadmissionpolicybindings`, which it applies and never reads back or removes, `get`, `list`, `watch`, `patch`, and `delete` on `persistentvolumes` for the orphan removal of §6.8, `get`, `list`, and `watch` on `csistoragecapacities` for `AwaitingStorage`, and `create` on `secrets` for the KEK (§6.10), which other controllers of the operator already hold. It already manages `csidrivers` for the CSI driver, and it writes the plugin's DaemonSet with the namespaced DaemonSet writes it holds in its own namespace.

---

## 8. Failure Modes

| Failure                                                                         | Detection                                                                                                                | Behavior                                                                                                                                                                                                                                                       |
|---------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Node has no loop devices                                                        | The probe in `CreateVolume` fails                                                                                        | Directory backing. `ControlPlaneVolumeUnbounded` event, the node listed in `status.localStorage.unboundedNodes`                                                                                                                                                |
| Node lost loop devices after a `LoopFile` volume was created                    | `NodeStageVolume` cannot attach                                                                                          | `FailedPrecondition`, the pod stays `ContainerCreating`. fdb-kubernetes-operator replaces the process group after its failure detection time                                                                                                                   |
| Request larger than the node's available capacity                               | `CreateVolume` capacity check                                                                                            | `ResourceExhausted`, the provisioner's `ProvisioningFailed` event on the PVC, and the scheduler picks another node on its next attempt                                                                                                                         |
| No eligible node has capacity                                                   | Every node's `CSIStorageCapacity` is below the request                                                                   | The pod stays `Pending` with the scheduler's insufficient-capacity message. Nothing is provisioned                                                                                                                                                             |
| Claim from another namespace                                                    | The admission policy, else the namespace check in `CreateVolume`                                                         | Rejected at creation with the policy's message. If the policy is missing, `PermissionDenied` and `ProvisioningFailed` on the PVC                                                                                                                               |
| Plugin not running on a node with control-plane volumes                         | DaemonSet `numberReady` below `desiredNumberScheduled`, or a volume-holding node without a ready plugin pod              | Running pods keep their mounts. A pod starting or stopping there waits. `ControlPlaneStorageUnavailable` event, component Degraded                                                                                                                             |
| Plugin restarts mid-`NodeStageVolume`                                           | The kubelet retries the call                                                                                             | The retry finds the attached device or the existing mount and completes                                                                                                                                                                                        |
| `CreateVolume` interrupted between allocation and metadata                      | Image present, metadata absent                                                                                           | The retry removes the image and creates the volume again                                                                                                                                                                                                       |
| Node deleted while holding volumes                                              | No `Node` object for a PV's affinity                                                                                     | Pods are recreated elsewhere with new claims. The released PVs are removed by the operator (§6.8), `ControlPlaneVolumeOrphanRemoved` event                                                                                                                     |
| Deleted node rejoins under its name, volumes on disk                            | The plugin's sweep finds metadata files no PV on this node or claim describes                                            | Each volume older than ten minutes and in no mount is deleted (§5.8), `ControlPlaneVolumeLeftoverDeleted` event on the `Node`                                                                                                                                  |
| Encryption configured on a node without loop devices or `dm_crypt`              | The checks in `CreateVolume` (§5.9.2)                                                                                    | `FailedPrecondition` naming the cause and `ProvisioningFailed` on the PVC. No directory volume is created                                                                                                                                                      |
| The KEK Secret cannot be read when a volume stages                              | `NodeStageVolume` fails to unwrap the volume key                                                                         | `Unavailable`, the pod stays `ContainerCreating`, and the kubelet retries. A plugin that read the Secret since it started stages from memory                                                                                                                   |
| The KEK Secret is deleted                                                       | `NodeStageVolume` cannot read the Secret, and once the operator created a new one, finds no KEK with the volume's key ID | `Unavailable` while it is missing, then `FailedPrecondition` naming the key ID. No encrypted volume stages again until the backed-up entries are merged into the Secret (§6.10) or the recovery of §5.9.4 runs. Only new volumes are wrapped under the new KEK |
| The newest KEK entry is removed, or the Secret reverted to a version without it | `NodeStageVolume` and the rewrap pass find no KEK with the key ID of a volume's `encryption`                             | Each volume stages through its previous wrap, and the next pass wraps it under the newest entry left with `ControlPlaneVolumeKeyRewrapped`. Only a volume created under the removed entry has no previous wrap and needs the recovery of §5.9.4                |
| The KEK is lost and no recovery copy or backup exists                           | The rewrap pass finds the volume's KEK missing and no recovery copy                                                      | The volume stays unreadable and is logged on every pass. fdb-kubernetes-operator replaces its process group after its failure detection time, and the database reseeds from the other replicas                                                                 |
| The KMIP server cannot be reached                                               | `NodeStageVolume`, `CreateVolume`, or the rewrap pass fails to connect                                                   | `Unavailable`, which the kubelet and the provisioner retry. Volumes of the Secret store are unaffected, and the rewrap pass drops no previous wrap                                                                                                             |
| No active key on the KMIP server carries `kmip.keyName`                         | `Locate` returns no key                                                                                                  | `CreateVolume` of an encrypted volume fails with `FailedPrecondition` naming the Name. Existing volumes stage under the keys their metadata names                                                                                                              |
| A volume's KMIP key is destroyed                                                | `Decrypt` reports the key missing or destroyed                                                                           | Each volume stages through a previous wrap that still opens, else the rewrap pass recovers it as §5.9.4 describes, else it does not stage                                                                                                                      |
| The KMIP server chooses a classical key exchange                                | The group the handshake ended with                                                                                       | `PostQuantumPreferred`: used, with `ControlPlaneKMSKeyExchangeClassical` on the `Node`. `PostQuantumRequired`: the handshake fails and every call is `Unavailable`                                                                                             |
| `kmip.credentialsSecretRef` names no Secret                                     | The plugin's pods cannot mount it                                                                                        | The DaemonSet does not become ready, and `AwaitingStorage` holds with the pods' reason                                                                                                                                                                         |
| A rewrap pass cannot write a metadata file                                      | The write fails                                                                                                          | Logged, the volume keeps its previous wrap, which still opens, and the next pass tries again                                                                                                                                                                   |
| Root filesystem fills from outside the driver                                   | `available` drops to zero                                                                                                | Loop-file volumes are unaffected, their space being allocated. New volumes are refused. A directory volume's writes fail with `ENOSPC`                                                                                                                         |
| Plugin namespace deleted by hand                                                | DaemonSet gone                                                                                                           | The operator recreates the namespace and its objects on the next pass. Teardown on the nodes waits until the plugin is back                                                                                                                                    |
| OpenShift without the `privileged` SCC for the operator                         | Creating the RoleBinding is forbidden                                                                                    | The install step fails with the API server's message, `ControlPlaneStorageUnavailable` event, and requeue                                                                                                                                                      |
| The install holds in `AwaitingStorage`                                          | `status.message` and `AwaitingDependency` events                                                                         | No FoundationDB object is applied until the plugin serves. `StepDeadlineExceeded` after 15 minutes, and the step keeps being performed                                                                                                                         |
| An allowlisted environment without a class of its driver                        | No such StorageClass during `ApplyingStorage`                                                                            | `simplyblock-controlplane-storage` is chosen and installed                                                                                                                                                                                                     |
| Existing install depends on local-path and it is gone                           | No StorageClass of `rancher.io/local-path` while a claim template names no class                                         | New claims bind to whatever default class exists or stay `Pending`. `LocalPathProvisionerMissing` event. The operator does not reinstall it                                                                                                                    |

---

## 9. Observability

The ControlPlane reconciler emits events and exports `simplyblock_controlplane_*` metrics, and reports each component in `status.components`. The events and metrics below are additions to that surface. The two new install steps report through the existing `AwaitingDependency` and `StepDeadlineExceeded` events and the existing `simplyblock_controlplane_install_step_duration_seconds` histogram, labeled with the step. The driver exports no metrics, and emits four events, from its sweep (§5.8), its rewrap pass (§5.9.5), and its KMIP connection (§5.9.6). The provisioner sidecar's own `ProvisioningFailed` and `ProvisioningSucceeded` events on the PVC are upstream behavior and unchanged.

### Kubernetes Events

Events land on the `ControlPlane`. It is the object a user owns and looks at for the control plane's health, and it outlives the claims and pods, which fdb-kubernetes-operator and the prometheus-operator create and replace. The exceptions are the plugin's events, which land on its node's `Node` object: the plugin reads no `ControlPlane`, and a volume is a file on that node.

| Event                                                                                                                    | Type      | Reason                                |
|--------------------------------------------------------------------------------------------------------------------------|-----------|---------------------------------------|
| A control-plane volume was provisioned without a size limit, because its node provides no loop devices                   | `Warning` | `ControlPlaneVolumeUnbounded`         |
| A node holding control-plane volumes has no ready storage plugin, so pods there cannot start or stop                     | `Warning` | `ControlPlaneStorageUnavailable`      |
| A released control-plane volume's node no longer exists, so its PV was removed                                           | `Normal`  | `ControlPlaneVolumeOrphanRemoved`     |
| A node's plugin deleted a volume under its root that no PV on that node describes (§5.8)                                 | `Normal`  | `ControlPlaneVolumeLeftoverDeleted`   |
| A node's plugin wrapped a volume's key under the newest KEK or the configured recovery key (§5.9.5)                      | `Normal`  | `ControlPlaneVolumeKeyRewrapped`      |
| A node's plugin recovered a volume's key from its recovery copy after its KEK was lost (§5.9.4)                          | `Normal`  | `ControlPlaneVolumeKeyRecovered`      |
| A node's plugin connected to the KMIP server with a classical key exchange, which `PostQuantumPreferred` allows (§5.9.6) | `Warning` | `ControlPlaneKMSKeyExchangeClassical` |
| The control plane's claims name no class and no local-path-provisioner exists to serve them                              | `Warning` | `LocalPathProvisionerMissing`         |
| No PersistentVolume uses local-path-provisioner any more, so the operator stopped upgrading the one it installed         | `Normal`  | `LocalPathProvisionerReleased`        |

`ControlPlaneVolumeUnbounded` is emitted once per PV the first time a reconciler process observes it, so an operator restart repeats it once and a steady state is quiet.

### Prometheus Metrics

| Metric                                                   | Labels                         | Description                                                          |
|----------------------------------------------------------|--------------------------------|----------------------------------------------------------------------|
| `simplyblock_controlplane_storage_volumes_count`         | `namespace`, `node`, `backing` | The control plane's volumes per node, by backing                     |
| `simplyblock_controlplane_storage_available_bytes`       | `namespace`, `node`            | The capacity each node publishes, read from its `CSIStorageCapacity` |
| `simplyblock_controlplane_storage_orphans_removed_total` | `namespace`                    | PVs removed because their node was gone                              |

The DaemonSet's readiness is already covered by `simplyblock_controlplane_component_ready_count` and `_desired_count` with `component="controlplane-storage"`.

`simplyblock_controlplane_storage_volumes_count{backing="Directory"}` above zero is the alert for a control-plane volume that can fill its node. `simplyblock_controlplane_storage_available_bytes` falling below the size of one FoundationDB volume on every eligible node is the alert that the next process replacement will not be placed.

---

## 10. Testing Strategy

Full scenario matrix, coverage status, and hand-off test concepts:
[`tests/test-plan-controlplane-storage.md`](../tests/test-plan-controlplane-storage.md).

- **Unit:** the capacity formula and its boundaries, backing selection, idempotency of every CSI call against a temporary root with a scripted command runner, the namespace check, `atlas-lib/loopdev` against a fake `/sys` tree, and the operator's builders for the DaemonSet placement, the policy binding, and the class choice.
- **Integration:** the ControlPlane reconcile loop against `envtest`: the two install steps with and without this driver, class choice per platform on a fresh and an existing install, the objects applied in order, `status.localStorage` from PVs, the orphan-PV removal, and the local-path retirement.
- **E2E:** a live cluster where FoundationDB and Prometheus run on the class, survive a node reboot with their data intact, and reseed after a node is removed.
- **Where the risk concentrates:** reattachment after a reboot (§5.3.1), the capacity check under concurrent creates (§5.4), the class choice per platform and never changing an existing install (§6.6), `AwaitingStorage` holding FoundationDB until the plugin serves (§6.9), and SELinux relabeling of a directory volume on RHCOS (§6.3), which only a live OpenShift node can prove.

---

## 11. Migration Strategy

Nothing moves. An existing install keeps the class its claims were created with, by §6.6: a class named in the spec or recorded in status stays, and claim templates that name no class keep naming none, so neither FoundationDB nor Prometheus sees a change. An installed control plane never enters the two new steps, because its machine is past them, and an install interrupted before FoundationDB was applied re-enters `ApplyingStorage` (§6.9).

local-path-provisioner leaves the prerequisites:

- **New installs** never get it, and nothing is made the cluster's default class.
- **Existing installs** where the operator installed it (its marker StorageClass `local-path` carries the operator's label) keep it upgraded while `installLocalPathProvisioner` is on and a PersistentVolume of `rancher.io/local-path` exists. When the last such PV is gone, the operator stops managing it and emits `LocalPathProvisionerReleased`. It never deletes it, because claims outside the control plane may use it.
- **An existing install whose local-path-provisioner was removed** is not repaired: `LocalPathProvisionerMissing` names the cause.

An administrator who wants an existing install on the new class changes the class FoundationDB and Prometheus claim, which replaces FoundationDB's process groups one at a time and recreates the Prometheus StatefulSet. That is an operation of its own and outside this design (Open Question 1).

---

## 12. Open Questions

| #   | Question                                                                                                                                                                                                                                   | Owner         |
|-----|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------|
| 1   | **Moving an existing install to the new class.** Whether a `ControlPlaneOps` action that switches the class, replaces FoundationDB's process groups, and rebuilds the Prometheus StatefulSet is wanted                                     | Operator team |
| 2   | **Retiring a KEK.** How an administrator learns that no volume's `encryption` on any node names an old KEK any more, so its entry can be removed: a per-node report of the key IDs in use, or a ControlPlane status field aggregating them | Operator team |

---

## Appendix A: `controlplane_types.go`

The declarations of `ControlPlane` this design changes or adds. Every other field and constant of the kind is unchanged.

```go
// ControlPlaneStep is one step of the installation path. There is one graph
// rather than a MultiConfig, because an entity has no spec.action to key one on.
// +kubebuilder:validation:Enum=ApplyingStorage;AwaitingStorage;ApplyingFoundationDB;AwaitingFoundationDB;BuildingIndices;ApplyingAPI;AwaitingAPI;Installed
type ControlPlaneStep string

const (
	// ControlPlaneStepApplyingStorage decides the class of the control plane's
	// volumes and, where that class is simplyblock-controlplane-storage, applies
	// the driver serving it. It is the first step, because every later one
	// claims volumes of that class.
	ControlPlaneStepApplyingStorage ControlPlaneStep = "ApplyingStorage"
	// ControlPlaneStepAwaitingStorage holds until the driver serves enough
	// nodes for FoundationDB's first claims. With a class the platform
	// provides, it finishes at once.
	ControlPlaneStepAwaitingStorage ControlPlaneStep = "AwaitingStorage"
	// The existing steps follow, unchanged.
)

// ControlPlaneStatus.Step (the rule lists the two new steps)

	// Step is the position of the installation machine, and Installed once the
	// installation is complete. The rule repeats the ControlPlaneStep enum
	// because a marker cannot reach a field of the shared snapshot type.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['ApplyingStorage','AwaitingStorage','ApplyingFoundationDB','AwaitingFoundationDB','BuildingIndices','ApplyingAPI','AwaitingAPI','Installed']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

// LocalControlPlane (one field added)

	// LocalStorage configures the control plane's own storage driver, which
	// serves the control plane's volumes where the platform provides no
	// block-storage driver. It is consulted only while the class in use is
	// simplyblock-controlplane-storage.
	// +optional
	LocalStorage *ControlPlaneLocalStorage `json:"localStorage,omitempty"`

// ControlPlanePrerequisites (one field changed)

	// InstallLocalPathProvisioner is deprecated. The operator no longer
	// installs local-path-provisioner. While this is on, it keeps upgrading one
	// it installed earlier for as long as a PersistentVolume of
	// rancher.io/local-path exists. Off, it leaves an existing one alone. Unset
	// is on.
	// +kubebuilder:default=true
	// +optional
	InstallLocalPathProvisioner *bool `json:"installLocalPathProvisioner,omitempty"`

// ControlPlaneStatus (one field changed, one added)

	// StorageClassName is the StorageClass the operator chose for the control
	// plane's volumes (FoundationDB and Prometheus) when
	// spec.source.local.foundationDB.storageClassName names none: the class of
	// the block-storage CSI driver the platform provides (a gp3 class on Amazon
	// EKS), and simplyblock-controlplane-storage where it provides none. It is chosen once, before the database
	// is first applied, and never changed afterward, because the volumes cannot
	// move to another class.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// LocalStorage is what the operator observes of the volumes the control
	// plane's own storage driver serves. Unset while the control plane uses
	// another class.
	// +optional
	LocalStorage *ControlPlaneLocalStorageStatus `json:"localStorage,omitempty"`
```

```go
// ControlPlaneLocalStorage configures the driver behind
// simplyblock-controlplane-storage.
type ControlPlaneLocalStorage struct {
	// ReservePercent is the share of each node's root filesystem that volumes
	// of simplyblock-controlplane-storage never take, so the kubelet's
	// eviction threshold is not reached by them. A change applies to the
	// capacity published and the volumes created from then on. Unset is 15.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=90
	// +kubebuilder:default=15
	// +optional
	ReservePercent *int32 `json:"reservePercent,omitempty"`

	// Encryption encrypts the volumes of simplyblock-controlplane-storage
	// created from then on with LUKS2, each under its own key wrapped by a
	// key-encryption key. Unset leaves new volumes unencrypted. A change
	// never converts an existing volume, and an encrypted volume stays
	// readable after the block is removed.
	// +optional
	Encryption *ControlPlaneLocalStorageEncryption `json:"encryption,omitempty"`
}

// ControlPlaneKeyStore is where the key-encryption key of the control plane's
// encrypted volumes is kept.
// +kubebuilder:validation:Enum=Secret;KMIP
type ControlPlaneKeyStore string

const (
	// ControlPlaneKeyStoreSecret keeps the key-encryption key in the Secret
	// simplyblock-controlplane-storage-kek in the control plane's namespace,
	// which the operator creates and never deletes.
	ControlPlaneKeyStoreSecret ControlPlaneKeyStore = "Secret"
	// ControlPlaneKeyStoreKMIP keeps the key-encryption key on a KMIP server,
	// which wraps and unwraps every volume key itself.
	ControlPlaneKeyStoreKMIP ControlPlaneKeyStore = "KMIP"
)

// ControlPlaneKMIPKeyExchange is how the plugin's TLS connection to the KMIP
// server may agree on its keys.
// +kubebuilder:validation:Enum=PostQuantumPreferred;PostQuantumRequired
type ControlPlaneKMIPKeyExchange string

const (
	// ControlPlaneKMIPKeyExchangePostQuantumPreferred offers the hybrid
	// X25519MLKEM768 group first and accepts a classical one, with a warning
	// event.
	ControlPlaneKMIPKeyExchangePostQuantumPreferred ControlPlaneKMIPKeyExchange = "PostQuantumPreferred"
	// ControlPlaneKMIPKeyExchangePostQuantumRequired offers X25519MLKEM768
	// alone over TLS 1.3 and refuses a server that does not choose it.
	ControlPlaneKMIPKeyExchangePostQuantumRequired ControlPlaneKMIPKeyExchange = "PostQuantumRequired"
)

// ControlPlaneKMIPKeyStore configures the KMIP key store.
type ControlPlaneKMIPKeyStore struct {
	// Endpoint is the KMIP server, host:port, for example
	// kmip.example.com:5696. An IPv6 address is written in brackets, as in
	// [2001:db8::1]:5696. The port is 1 to 65535.
	// +kubebuilder:validation:Pattern=`^([a-zA-Z0-9.-]+|\[[0-9a-fA-F:.]+\]):([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$`
	// +kubebuilder:validation:Required
	Endpoint string `json:"endpoint"`

	// KeyName is the KMIP Name of the key-encryption key: an active AES-256
	// key the administrator creates on the server, and rotates by rekeying
	// it. The operator never creates it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:default=simplyblock-controlplane-storage
	// +optional
	KeyName string `json:"keyName,omitempty"`

	// CredentialsSecretRef names a Secret in this namespace holding the
	// plugin's client certificate as tls.crt and tls.key, and optionally the
	// server's CA as ca.crt. A renewed certificate is used without a restart.
	// +kubebuilder:validation:XValidation:rule="size(self.name) > 0",message="credentialsSecretRef needs the name of a Secret"
	// +kubebuilder:validation:Required
	CredentialsSecretRef corev1.LocalObjectReference `json:"credentialsSecretRef"`

	// KeyExchange is whether a classical TLS key exchange with the server is
	// accepted. The volume keys cross that connection, so a recording of it
	// is readable once its key exchange is broken.
	// +kubebuilder:default=PostQuantumPreferred
	// +optional
	KeyExchange ControlPlaneKMIPKeyExchange `json:"keyExchange,omitempty"`
}

// ControlPlaneLocalStorageEncryption configures the encryption of the control
// plane's volumes.
// +kubebuilder:validation:XValidation:rule="self.keyStore != 'KMIP' || has(self.kmip)",message="keyStore KMIP needs the kmip block"
type ControlPlaneLocalStorageEncryption struct {
	// KeyStore keeps the key-encryption key of the volumes created from
	// then on. Secret keeps it in a Secret, which is protected at rest only
	// as far as the API server encrypts Secrets in etcd. KMIP keeps it on the
	// KMIP server kmip names.
	// +kubebuilder:validation:Required
	KeyStore ControlPlaneKeyStore `json:"keyStore"`

	// KMIP configures the KMIP key store. Required while keyStore is KMIP,
	// and kept while volumes it wrapped exist, because they cannot stage
	// without it.
	// +optional
	KMIP *ControlPlaneKMIPKeyStore `json:"kmip,omitempty"`

	// RecoveryKey is the public half of a recovery key, in base64, as
	// "simplyblock-recovery keygen" prints it. Every volume key is
	// also wrapped under it, so a volume whose key-encryption key is lost is
	// recovered with the private half. Removing it keeps the copies that
	// exist, and replacing it replaces them.
	// It is the 1216 bytes of an MLKEM768-X25519 public key, 1624 characters.
	// +kubebuilder:validation:MinLength=1624
	// +kubebuilder:validation:MaxLength=1624
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9+/]+==$`
	// +optional
	RecoveryKey string `json:"recoveryKey,omitempty"`
}

// ControlPlaneLocalStorageStatus is the state of the control plane's volumes on
// simplyblock-controlplane-storage, derived from their PersistentVolumes on
// every pass.
type ControlPlaneLocalStorageStatus struct {
	// UnboundedNodes lists, sorted, every node holding at least one of the
	// control plane's volumes with Directory backing: a directory whose size
	// nothing enforces, because the node provided no loop devices when the
	// volume was created. Empty when every volume is a loop file.
	// +listType=set
	// +optional
	UnboundedNodes []string `json:"unboundedNodes,omitempty"`
}
```
