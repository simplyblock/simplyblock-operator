// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package atlas is the root of the simplyblock shared library used by the
// Kubernetes operator and the CSI driver.
//
// It holds what both consumers need and neither should re-implement. Most of it
// is node-level storage: NVMe device discovery, NVMe-oF fabric connection
// management, NQN handling, and the mapping between a logical volume and the
// local NVMe namespace that backs it. The rest is the vocabulary around that:
// the control-plane client, the classification of a failure into what a caller
// should do about it, and the small helpers both sides would otherwise write
// twice.
//
// Public packages, each one cohesive concern:
//
//	nvme            Discover and look up local NVMe controllers and namespaces;
//	                nvme/test rebuilds a captured sysfs tree for tests.
//	nvmeof          Connect and disconnect NVMe-oF (TCP) targets.
//	nvmepr          Register, acquire, and preempt a namespace's persistent
//	                reservation, and read who is registered under which host;
//	                nvmepr/test is an in-memory namespace for tests.
//	nqn             Build and parse NVMe Qualified Names.
//	blockdev        What a Linux block device is, and what it carries: the
//	                reading a formatting decision rests on, plus the scan that
//	                enumerates a host's devices and decides which are free.
//	pci             What PCI devices a machine has and which driver owns each,
//	                so that an NVMe controller a userspace driver holds is
//	                visible at all: it has no block device.
//	inventory       What there is to deploy on, in one call: CPU topology and
//	                hyperthreading, the huge pages already allocated, the
//	                network interfaces with their link speeds, the free disks,
//	                and which Kubernetes distribution this is. Every reading
//	                carries its NUMA node, and the join is per node.
//	lvm             Run Linux LVM commands scoped to a device, and answer
//	                content-based identity questions about them.
//	lvol            Logical-volume identity, and lvol -> NVMe device mapping.
//	volstack        A volume's node-side stack as ordered layers, with the
//	                runner that brings it up and the record that makes a
//	                half-built one removable.
//	volstack/layers The layer implementations: the fabric, the members
//	                composite, the three LVM layers, and the filesystem.
//	volstack/plans  Which layers a kind of volume is brought up from, and in
//	                what order: one constructor per plan the design names.
//	xfs             How XFS is laid out on an erasure-coded volume, and which
//	                block sizes a kernel mounts.
//	kube            Map a logical volume to the Kubernetes objects representing it.
//	controlplane    Client for the simplyblock control-plane API.
//	nfsexport       Publish a pNFS export on its metadata-server host.
//	bucketdelivery  GatewayMountRoot: the one hostPath the CSI node plugin's
//	                bucket bind mounts and the operator's gateway pods have
//	                to agree on without calling each other.
//	bucketdeliveryrpc
//	                Deliver and withdraw an S3 bucket's mount on a gateway
//	                node, over a link (bucketdelivery/bucketdeliveryrpc). No
//	                local action package: the node-side work is the CSI node
//	                plugin's own NodeStageVolume/NodePublishVolume, already
//	                written for kubelet.
//	fiemap          What a byte range of a file is made of on disk: data,
//	                unwritten, delalloc, or hole.
//	nfsclient       What the kernel's NFS client says about its mounts:
//	                per-operation counts, layout types, and reconnects.
//	link            gRPC between the operator and the CSI driver, over
//	                connections the CSI driver opens.
//	storage         One node's storage as one value (Accessor);
//	                storage/storagerpc serves it over a link and reaches
//	                another node's.
//	conntrack       Forget a host's connection-tracking entries for one dead
//	                backend; conntrack/conntrackrpc serves it over a link.
//	placement/placementrpc
//	                Which member of a supercluster a new volume goes to: the
//	                operator serves it, the CSI controller calls it.
//	prometheus      Read the telemetry simplyblock exports about itself:
//	                capacity, per-volume load, and node write latency.
//	errs            Sentinel errors shared across atlas, matched with errors.Is.
//	errs/class      Classify a failure: the gRPC status to answer with, and
//	                whether retrying can help.
//	errs/deferrers  Deferred cleanup that logs its error instead of dropping it.
//	locks           Scope a mutex to one function call, always unlocked by defer.
//	bounded         Hard deadlines for calls no context reaches: a sysfs read,
//	                an ioctl, a device open, a child process that cannot be
//	                reaped.
//	statemachine    Deterministic state machine declared as data, with entry
//	                hooks and context deadlines.
//	net             Reject URLs that are unsafe to forward to the backend.
//	ptr             Pointers to values, for the optional fields of generated
//	                request bodies and Kubernetes types.
//	crdtypes        Validated value types custom resource fields share across
//	                API groups and versions, so a validation rule is written once.
//
// Everything under internal/ (sysfs scanning, the generated control-plane API
// client, and build metadata) is implementation detail and carries no
// compatibility guarantee.
//
// README.md next to this file carries the worked flows both consumers actually
// perform: the idiomatic call sequence for each, a file-level index of every
// package, and a note on which patterns are already wired at a live call site.
// Read it before writing a helper.
//
// A new public package belongs in the list above, and a new flow in the README:
// they are what the next person reads before deciding to write their own copy of
// something.
package atlas
