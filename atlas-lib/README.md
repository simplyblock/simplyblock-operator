<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Atlas

Shared Go library for the simplyblock **Kubernetes operator** and **CSI
driver**. It holds the node-level storage primitives both consumers need
(NVMe discovery, NVMe-oF fabric management, NQN handling, and the
logical-volume ↔ NVMe-device mapping) so neither re-implements them.

![](../assets/simplyblock-logo.svg)

> Part of the [simplyblock-operator](../README.md) monorepo. For the repository overview, license,
> and contribution guidelines, see the [root README](../README.md).

The library lives in this monorepo and is consumed by the operator and CSI driver via a Go
`replace` directive (module path `github.com/simplyblock/atlas` → `../atlas-lib`). It is not
published or installed independently.

## Layout

```
atlas/
├── doc.go                  Library overview + package index
├── go.mod
│
├── nvme/                   Read-only NVMe subsystem/controller/namespace lookups
│   ├── device.go           Subsystem, Controller, Address, ANAState, Path, Namespace, Device
│   ├── resolver.go         SubsystemResolver (List/ByNQN) + DeviceResolver (List/ListWithSelector/ByUUID/ByDevicePath/ByNamespace)
│   ├── selector.go         DeviceSelector: NQN/NSID/UUID/device filter (Matches/Filter)
│   ├── reachability.go     Device.Accessible: can this device serve I/O
│   ├── sysfs_resolver.go   local impl: NewSysfsSubsystemResolver / NewSysfsDeviceResolver
│   ├── sysfs_scan.go       sysfs tree walk + attribute parsing
│   ├── siblings.go         Siblings (same volume, other paths) + CoTenants (other volumes, same subsystem)
│   ├── multinamespace.go   IsMultiNamespace / Controller.MaxNamespaces (MNAN)
│   ├── identify*.go        Identify Controller and Identify Namespace ioctls (Linux) + MNAN and AWUPF decoding
│   ├── atomicity.go        PowerFailAtomicity (NSFEAT, NAWUPF, NABSPF, NABO, AWUPF), AtomicAt
│   ├── disclaimed.go       AtomicityDisclaimed: controllers whose atomicity statement is not believed
│   ├── lbaformat.go        LBAFormat, ReadNamespaceFormats, ControllerNamespaceIDs, NSIDAll
│   └── test/               LoadSysfs: replay a captured sysfs snapshot (nvmeof/testdata/sysfs) for tests
├── nvmeof/                 NVMe-oF fabric connect/disconnect (TCP)
│   ├── connector.go        Connector iface; Target, Targets + TargetOptions
│   ├── fabrics.go          local impl: NewFabricsConnector (/dev/nvme-fabrics)
│   ├── wait.go             ConnectMultipathDevice: attach all paths -> nvme.Device (start here);
│   │                       WaitForPathsToServe: wait out a new path's namespace scan
│   ├── reconcile.go        ReconcilePaths: make attached paths match the control plane + PathState
│   ├── detach.go           DetachDevice: disconnect unless the subsystem is shared
│   ├── dhchap.go           RefreshDHCHAPKeys: rekey attached controllers, one path at a time, after a pool key rotation
│   └── multipath.go        the halves: ConnectPaths (ordered per-path connect) + PathResult
├── nqn/                    Build & parse simplyblock lvol NQNs
│   └── default_host.go     DefaultHost: the node's nvme-cli default host NQN; NVMeHost
├── fiemap/                 What a byte range of a file is made of: data, unwritten, delalloc, or hole
├── nfsclient/              The kernel NFS client's own view of its mounts
│   └── mountstats.go       Mount, ParseMountstats, ReadMountstats: op counts, layout types, reconnects
├── blockdev/               What a Linux block device is, and what it carries
│   ├── device.go           Device: path, kernel name, device numbers, block sizes, size, read-only
│   ├── content.go          Content, Reading, Reader/Opener seam, Prober.Read
│   ├── signatures.go       The signature catalog and the offsets each format writes to
│   ├── scan.go             Scan: enumerate class/block; Disk, Kind, Transport, ScanConfig
│   ├── usage.go            Usage: who already uses a device (mounts, swap, holders, O_EXCL)
│   │                       ScanConfig.MountinfoPath: in a pod, point it at the host's table
│   ├── candidate.go        Inspector.Candidates: may this device be handed over, and why not
│   ├── local_linux.go      OpenLocal (O_DIRECT), ResolveDevice, OpenExclusive, plus a non-Linux stub
│   └── blkid.go            BlkidProber: the shadow the reading is migrating off, with Runner and its default Exec
├── pci/                    What is on the PCI bus, and which driver owns each device
│   ├── doc.go              Why a block-device scan is blind to a controller SPDK took
│   ├── scan.go             Device, Scan, NVMeControllers, IsNVMe, BoundToUserspace
│   ├── userspace.go        HeldBy: which process is driving it, from /proc (needs hostPID)
│   └── rebind.go           BindTo / Unbind, refusing a device something holds
├── inventory/              What there is to deploy on, gathered in one call
│   ├── doc.go              The entry point, and why NUMA is the join rather than a detail
│   ├── inventory.go        Config (roots + MountinfoPath), Inventory, Collect, AvailableDevices, ByNUMANode
│   ├── cpu.go              CPU: online/present/affinity counts, sockets, cores, hyperthreading, NUMACPUs
│   ├── memory.go           Memory: total, free, available, huge-page and swap, per NUMA node
│   ├── hugepages.go        HugePages: per size and per NUMA node, allocated and free
│   ├── netiface.go         Interface: link speed, state, driver, PCI slot, NUMA node
│   │                       (Inventory.NVMeControllers comes from pci/, see below)
│   ├── nvmeformats.go      ReadNVMeFormats: the LBA formats of every kernel-driven NVMe controller
│   ├── hostos.go           ReadHostOS: the worker's distro, family, version, and architecture
│   ├── environment.go      DetectEnvironment: OpenShift / Talos / K3s / Rancher / Vanilla, with the evidence
│   ├── provider.go         Provider (aws / gce / azure / oci) from the nodes' spec.providerID, on Environment
│   └── netattach.go        CollectNetworkAttachments: whether Multus's kind is served, a namespace's
│                           definitions, and the host interface each CNI configuration builds on
├── lvm/                    Linux LVM commands + content-based identity
│   ├── doc.go              Why identity is read from content, and how scoping is decided
│   ├── lvm.go              Manager, Run (the escape hatch)
│   ├── identity.go         VolumeGroup, HasLogicalVolume, ListLogicalVolumes, Rescan
│   ├── volume.go           Create/Activate/Deactivate/Remove a PV, VG, or LV
│   ├── clone.go            ResolveClonedVolumeGroup(Set) (rescan + import + rename)
│   ├── grow.go             Expand a PV, VG, or LV, read an LV's current size
│   ├── dm.go               RemoveOrphanedDMNodes, HasOrphanedDMNodes
│   ├── devices.go          ForgetDevice: prune the node's LVM devices file
│   └── vdo.go              The VDO VolumeProvisioning handler, registered by this package's init
├── devmapper/              Single-segment dm-linear mappings: the indirection a volume's consumer holds
│   ├── devmapper.go        Mapper: Create, Table, Swap, Suspend/Resume, ReloadResume, Remove, List
│   └── readonly.go         CreateReadOnly, ReadOnly, MakeReadOnly; every reload keeps the mapping's mode
├── volstack/               A volume's node-side stack, as ordered layers
│   ├── layer.go            Layer, State, Artifact, Geometry + the optional interfaces (Composite, Healer, Yielder, Grower, NodeRequirements, Recorder), Plan
│   ├── runner.go           Runner: Up / Down / Heal / Grow, and the order they walk the plan in
│   ├── record.go           Store: what was planned for a volume and how far bring-up got
│   ├── layers/             The layer implementations
│   │   ├── fabric.go       fabric: the volume's namespace, attached
│   │   ├── members.go      members: several namespaces presented upward as one
│   │   ├── lvmpv.go        lvmPhysicalVolume: the device labeled into this volume's group
│   │   ├── lvmvolumegroup.go  lvmVolumeGroup: the group between the physical volumes and the logical one
│   │   ├── lvmvolume.go    lvmLogicalVolume: linear, striped, or VDO, by definition
│   │   ├── filesystem.go   filesystem: format if blank, mount, refuse anything else
│   │   └── filesystem_strategy.go  FilesystemLayerStrategy: what each fs type formats, mounts, and resizes with
│   └── plans/              The plan shapes: one constructor per row of the design's plan table
│       ├── plans.go        RawBlock / Plain / LVM / LVMRawBlock / Striped / StripedRawBlock + the LVM naming rule
│       └── node.go         NodeConfig: the seams every plan on this host is built over
├── lvol/                   Logical-volume identity, control-plane + device resolution
│   ├── volume.go           VolumeHandle, Volume
│   ├── handle.go           Handle: a volume handle taken apart; ParseHandle, IsCanonicalUUID
│   ├── stripe.go           The striped-volume marker: ParseStripedHandle, SplitStripeMarker, WithStripeMarker
│   ├── normalized.go       NormalizeHandle: the annotated handle over the field's, §16.4's rule
│   ├── groupsnapshot.go    GroupSnapshotHandle: a consistency-group generation's CSI id
│   ├── resolver.go         Resolver: control-plane lookup (info + Connection)
│   └── mapping.go          Mapper: attached lvol → local nvme.Device
├── xfs/                    How XFS is laid out on an erasure-coded volume
│   └── xfs.go              StripeBytes, Kernel.MaxBlockBytes, HostKernel, Layout.FormatOptions, ReadBlockBytes
├── kube/                   lvol ↔ PV / PVC / VolumeAttachment mapping
│   ├── names.go            driver name, param/context/label/annotation/finalizer keys, pool label key
│   ├── derived.go          Formula: bounded, deterministic derived names and labels
│   ├── identity.go         VolumeHandle↔PV, VolumeContext, pin annotations
│   ├── normalized.go       NormalizedHandle / NormalizedVolumeHandleFromPV: §16.4's rule on an object
│   ├── binding.go          Binding: resolved PV+PVC+Node view of an lvol
│   ├── resolver.go         Resolver iface + ResolveBinding aggregation
│   ├── storageclass.go     Properties: typed StorageClass provisioning params
│   ├── params.go           String/Int/Float/BoolParam map helpers
│   ├── stripe.go           ParseStripe: stripe_width / stripe_size, read the same by the driver and the operator
│   ├── claimshapes.go      ClaimShapesFor / HostBound / CanBeCloneTarget: the access and volume modes a class allows
│   ├── index.go            shared index names + pure key funcs
│   ├── informer.go         InformerResolver: client-go informer-backed Resolver
│   ├── live.go             LiveResolver: uncached clientset-backed Resolver
│   └── id.go               DNS-label-safe short ids / object names
├── controlplane/           Client for the simplyblock control-plane v2 API
│   ├── client.go           Config + New (bearer auth, timeout)
│   ├── ca_transport.go     ParseCABundle / CATransport: a remote cluster's own CA bundle, and nothing else, verifies it
│   ├── errors.go           StatusError: a refused call, its status, and its body
│   ├── errordetail.go      ErrorDetail: the bounded message of an error response, for events and status
│   ├── volumes.go          create / clone / list / resize / delete / connection
│   ├── pools.go            storage pools (incl. by-name lookup)
│   ├── storagenodes.go     storage nodes + their data NICs
│   ├── consistencygroups.go consistency groups: by members, by name, member handles
│   ├── subsystemmoves.go   late joins and leaves: join plan, join, detach, and the subsystem move a member joins or leaves through
│   ├── migrations.go       subsystem migrations: create / get / list / continue / cancel, of a volume or a whole subsystem
│   ├── volumemove.go       moving a volume to another cluster: start / stop / commit / release the cutover
│   ├── chain.go            WalkChain: from a handle to the volume serving it, across relationships
│   └── tasks.go            control-plane tasks: read one, as a caller waiting on queued work
├── link/                   gRPC operator ↔ CSI, over connections the CSI driver opens
│   ├── doc.go              why the connection runs backwards, and how gRPC still works on it
│   ├── session.go          Session: yamux-multiplexed link, gRPC server + client on both ends, Heartbeat
│   ├── hub.go              Hub: the operator side; accepts links, serves the handshake
│   ├── agent.go            Agent: the CSI side; dials, identifies, serves, reconnects
│   ├── registry.go         Registry: who is linked right now (ErrNoSession when not)
│   ├── peer.go             PeerKind/PeerID/Claim/Identity/Peer
│   ├── peercontext.go      hub services: refused before Hello, PeerFromContext names the caller
│   ├── auth.go             Authenticator iface, bearer-token plumbing, TokenSource
│   ├── kubeauth.go         KubeAuthenticator: TokenReview → the pod's node, not the peer's word
│   ├── dial.go             TLSFileDialer / TLSDialer / InsecureDialer
│   ├── peercontext.go      PeerFromContext; the hub refuses calls before Hello
│   ├── linkv1/             the Hello handshake protocol (buf-generated, committed)
├── storage/                one node's storage as one value, with no gRPC in here
│   ├── accessor.go         Accessor: every lookup flat, plus the questions that re-scan
│   │                       Local(sysfs) fills one in; storagerpc.Remote fills the same struct
│   └── storagerpc/         the same Accessor, served over a link and reached over one
│       ├── server.go       NewServer(storage.Accessor); Register is the link agent's hook
│       ├── client.go       Remote(conn) + the nvme resolver interfaces, remoted
│       ├── convert.go      nvme snapshot types ↔ wire form (total, both directions)
│       └── storagev1/      SubsystemService + DeviceService (buf-generated, committed)
├── conntrack/              Forget the host's conntrack entries translated to one dead backend
│   ├── conntrack.go        Selector (protocol, port, reply source), Tuple, Matches, Forget
│   ├── forget_linux.go     netlink delete, filtered by Selector.Matches (non-Linux: ErrUnsupported)
│   └── conntrackrpc/       FlowService: served by the CSI node plugin, called by the operator
│       ├── conntrackrpc.go NewServer(conntrack.Forget), Remote(conn).Forget
│       └── conntrackv1/    the FlowService protocol (buf-generated, committed)
├── netcheck/               Ask the host's namespace about its network: a NIC's addresses, a TCP connect
│   ├── netcheck.go         Selector (name or PCI address), Report, Lookup, Interface, Connect
│   └── netcheckrpc/        CheckService: served by the CSI node plugin, called by the operator
│       ├── netcheckrpc.go  NewServer(read, connect), Remote(conn).InterfaceAddresses/.Connect, ErrUnavailable
│       └── netcheckv1/     the CheckService protocol (buf-generated, committed)
├── placement/
│   └── placementrpc/       PlacementService: served by the operator, called by the CSI controller
│       ├── placementrpc.go NewServer(Placer), Remote(conn).Place; controllers only
│       └── placementv1/    the PlacementService protocol (buf-generated, committed)
├── loopdev/                Attach a file as a loop device (autoclear, direct I/O), find, detach, probe
│   ├── loopdev.go          Manager.Attach/Find/Detach/Probe, Device (held open until mounted), ErrNoLoopDevices
│   └── kernel_linux.go     the loop ioctls; kernel_other.go reports no loop devices off Linux
├── luks/                   Format a LUKS2 container, open and close its dm-crypt mapping, through cryptsetup
│   └── luks.go             LUKS.Format/Open/Close, IsOpen from /sys/block/dm-*/dm/name, HeaderBytes; keys on stdin only
├── freeze/                 Hold a device-mapper device suspended under a token, with a deadline
│   ├── freeze.go           Holds: Freeze/Thaw/Recover, records on disk; a striped volume's snapshot freeze
│   └── freezerpc/          FreezeService: served by the CSI node plugin, relayed by the operator
│       ├── freezerpc.go    NewServer(Freezer), NewRelay(conn), Remote(conn).Freeze/.Thaw
│       └── freezev1/       the FreezeService protocol (buf-generated, committed)
├── bucketdelivery/         Deliver an S3 bucket's mount to its gateway's node set
│   ├── paths.go            GatewayMountRoot: the one hostPath both the CSI node plugin (bind-mounts a
│   │                       bucket there) and the operator's ObjectStoreReconciler (mounts every gateway
│   │                       pod's hostPath there, HostToContainer) have to agree on without calling
│   │                       each other
│   └── bucketdeliveryrpc/  BucketDeliveryService: served by the CSI node plugin, called by the operator.
│       │                   No sibling local-action package: Deliver/Withdraw wrap the node plugin's
│       │                   own NodeStageVolume/NodePublishVolume, already written for kubelet.
│       ├── bucketdeliveryrpc.go  Bucket, Deliverer, NewServer(deliverer), Remote(conn)
│       └── bucketdeliveryv1/     the BucketDeliveryService protocol (buf-generated, committed)
├── prometheus/             The telemetry simplyblock exports about itself (PromQL)
│   ├── doc.go              Why this is not part of controlplane, and how fresh a value is
│   ├── client.go           Provider, New, NewWithAPI (the test seam), query helpers
│   ├── capacity.go         Capacity + Cluster/Volume/Device/Node/PoolCapacity (size + sample date)
│   ├── volumeio.go         VolumeIO: per-volume IOPS + throughput
│   └── latency.go          ClusterLatencies / ClusterLatencySamples (p50/p99), ErrLatencyDataNotReady
├── statemachine/           Deterministic state machine declared as data
│   ├── statemachine.go     Config, StateDef, Machine, Snapshot, deadlines
│   ├── multiconfig.go      MultiConfig: one graph per action over one state type
│   ├── abort.go            StateDef.Abortable read three ways: CanAbort + the two graph queries
│   ├── kubernetes.go       KubeSnapshot + ToKube/FromKube: the CRD form of a Snapshot
│   └── claim.go            KubeClaim + WithClaim: fire a state's side effect once, under a leased claim
├── net/                    Outbound URL validation (SSRF guard)
├── ptr/                    Pointer/optional-field helpers for generated + K8s types
├── crdtypes/               Validated value types CRD fields share; the markers sit on the type
│   └── image.go            ImageReference: any registry, a tag, a digest, or both
├── bounded/                Hard deadlines for calls no context reaches
│   ├── bounded.go          Call/Do: a sysfs read, ioctl, or open under a deadline + the stuck-key guard
│   └── command.go          CombinedOutput/Output: a child process that returns even when it cannot be reaped
├── errs/                   Sentinel errors (errors.Is across packages)
│   └── deferrers/          defer-friendly Close/Run (and CloseFn/RunFn) that log instead of dropping errors
│
├── internal/               Private — not importable by consumers
│   ├── cpapi/              oapi-codegen client for the control-plane v2 API (generated)
│   ├── recordfile/         Path: the file a per-volume record is kept in (volstack, freeze)
│   ├── sysfs/              low-level sysfs primitives (paths, attr reads)
│   └── version/            build metadata (stamped via -ldflags)
│
└── .github/workflows/ci.yml
```

## Use cases

The flows below are the ones the operator and CSI driver actually perform. Each
shows the atlas-idiomatic implementation, and a _Today_ note points at the live call
site where one exists, so it is visible which patterns are already wired and
which are available but not yet adopted.

All examples assume the usual preamble:

```go
client, err := controlplane.New(controlplane.Config{
    Endpoint: clusterEndpoint,
    Token:    clusterSecret, // cluster secret, sent as a bearer token
    Timeout:  30 * time.Second,
})
```

### Control plane

#### Provision a volume for a StorageClass

The CSI controller's `CreateVolume`. The returned `lvol.VolumeHandle`
(`clusterID:poolID:volumeID`) is the CSI `volume_id` and the value that ends up
in `PV.Spec.CSI.VolumeHandle`.

```go
// StorageClass parameters arrive as a map; parse them with the shared helpers
// so operator and CSI agree on keys and defaults.
maxNS, err := kube.IntParam(params, kube.ParamMaxNamespacePerSubsys, 1)
if err != nil {
    handleError(err)
}

// Pools are addressed by UUID; a class names one, so resolve it once.
poolName := kube.StringParam(params, kube.ParamPool, "")
pool, err := client.StoragePoolByName(ctx, clusterID, poolName)
if err != nil {
    handleError(err) // errors.Is(err, errs.ErrNotFound) → misconfigured class
}

handle, err := client.CreateVolume(ctx, clusterID, pool.ID, controlplane.CreateVolumeParams{
    Name:                  req.GetName(),
    SizeBytes:             uint64(capacity),
    HAType:                "ha",
    Namespaced:            maxNS > 1,
    MaxNamespacePerSubsys: maxNS,
    HostID:                placementTarget, // from the pin/hint annotations, may be ""
    PVCName:               pvcName,
})
```

`ResizeVolume`, `DeleteVolume`, `CloneVolume` and `ListVolumes` complete the
lifecycle. `DeleteVolume` is idempotent, since an already-absent volume is not
an error, so a retried `DeleteVolume` RPC needs no pre-check.

_Today:_ `csi-driver/internal/csi/controller` uses the `kube` param helpers
but still calls the control plane through its own `internal/controlplane/cluster.go` client.

#### Migrate a subsystem to another storage node

The operator's `PersistentVolumeOps` reconciler, for action `Migrate`. A
migration is created, observed by phase, then either continued past its pre-created checkpoint or canceled.

**A migration is addressed by subsystem, not by volume.** One subsystem exports
several volumes on a namespaced pool, so the volume is not the thing that moves:
a subsystem configured for several namespaces migrates as one coordinated group,
and one configured for a single namespace migrates that volume. The control
plane decides which from the subsystem's own namespace capacity, so a request
names a target node and nothing about the shape, and the answer says which was
made.

```go
migration, err := client.CreateMigration(ctx, clusterID, nqn, targetNodeID)
if err != nil {
    handleError(err)
}

// Poll until the control plane parks the migration at its pre-created
// checkpoint, then validate the new paths before committing to the cutover.
for {
    m, err := client.GetMigration(ctx, clusterID, nqn, migration.ID)
    if err != nil {
        handleError(err)
    }
    switch m.Kind {
    case controlplane.MigrationOfVolume:
        log.Info("migration", "phase", m.Phase,
            "snapshots", fmt.Sprintf("%d/%d", m.SnapsMigrated, m.SnapsTotal))
    case controlplane.MigrationOfSubsystem:
        // A group has no single volume whose snapshots could be counted.
        log.Info("migration", "phase", m.Phase, "members", m.MemberCount)
    }
    if m.Phase == "pre_created" { // atlas keeps Phase a plain control-plane string
        break
    }
    // ... sleep / requeue
}

if err := validateTargetPaths(ctx); err != nil {
    // Roll back rather than cut over to paths the consumer cannot reach.
    _ = client.CancelMigration(ctx, clusterID, nqn, migration.ID)
    handleError(err)
}
if err := client.ContinueMigration(ctx, clusterID, nqn, migration.ID); err != nil {
    handleError(err)
}
```

A refused create or cancel says which refusal it was, so a caller never matches
the control plane's wording itself. `controlplane.ErrMigrationBlocked` is a create
that clears by itself and is asked again; `ErrMigrationAlreadyOnTarget` is a create
for a volume already on the target. A cancel refused with `ErrMigrationNotActive`
or `errs.ErrNotFound` found a migration that has already ended, which is what the
cancel asked for, so the caller goes on to release what it built.

`validateTargetPaths` connects the new paths on each consuming host and checks
them. Between the two, `nvmeof.WaitForPathsToServe` waits, under a deadline, for
every live path to serve every namespace of the subsystem: the connect returns
once a controller is live, and the kernel attaches the namespaces to it one by
one afterward, so a check run straight away sees a scanning path as a broken
one. *Today:* the validation Job's settle step,
`operator/cmd/simplyblock-rebalancer/validate_migration.go` through
`volumemigration.SettleMigrationPaths`.

`ListMigrations` returns everything one subsystem has in flight, of both kinds,
because the control plane returns them in one list. `Kind` is decided on a field
the other shape does not carry rather than on whether a decode succeeds: both
shapes decode as each other, and a group read as a volume's migration is a
migration of volume "" with no snapshots, which reads as a finished one.

_Today:_ `operator/internal/controllers/volume/steps.go` runs exactly this
sequence through the control-plane client, and addresses migrations by cluster
and subsystem NQN, which is what these calls take.

#### Choose or validate a placement target

The volume-placement webhook picks the least-loaded node at creation time. The
PVC pin controller only needs to confirm that a user-supplied node exists.

```go
nodes, err := client.ListStorageNodes(ctx, clusterID)
if err != nil {
    handleError(err)
}

var best controlplane.StorageNode
for _, n := range nodes {
    if n.Status != "online" || (n.MaxLvols > 0 && n.Lvols >= n.MaxLvols) {
        continue // full or unavailable
    }
    if best.ID == "" || n.Lvols < best.Lvols {
        best = n
    }
}

// The data-plane addresses a node exports (traddr candidates for a connect).
nics, err := client.ListStorageNodeNICs(ctx, clusterID, best.ID)
```

#### Read how full a volume or a device is

The control plane's own DTOs are not the source for this. A `VolumeDTO` carries
a capacity block and reports zeros in it, and while a `DeviceDTO` is populated,
the device watch stream sends no event when the numbers move, so anything fed by
that stream is only as fresh as its last snapshot. The metrics the same service
exports are the source that has the current answer.

```go
provider, err := prometheus.New(prometheusURL) // the Prometheus base URL
if err != nil {
    handleError(err)
}

// One query per call, keyed by volume UUID. A volume with no sample is absent
// rather than present and zero.
capacity, err := provider.VolumeCapacity(ctx, clusterID)
if err != nil {
    handleError(err)
}

for _, handle := range handles {
    _, _, volumeID := handle.Split()
    c, ok := capacity[volumeID]
    if !ok || !c.Sampled() {
        continue // never measured, which is not the same as empty
    }
    report(volumeID, c.Used, c.Total, c.SampledAt)
}
```

Every value is a scrape, so it is at most one scrape interval old, and
Prometheus offers no push or watch for samples, so a caller reads at the moment
it needs a number. A cache adds staleness on top of the scrape interval and has
no event to invalidate it. `DeviceCapacity`, `NodeCapacity`, and `PoolCapacity`
are the same call keyed by device, node, and pool UUID. `ClusterCapacity` is the
odd one out and hands back a single sample rather than a map: the cluster is the
scope every one of these queries is already narrowed to, so grouping by it
yields the one entry the caller asked for.

_Today:_ `operator/internal/metricsapi/storage.go` reads `VolumeCapacity` once
per cluster per request to serve the measured half of a `LogicalVolumeMetrics`
reading, and takes the provisioned size from the volume itself.
`operator/internal/metricsapi/poolstorage.go` and `clusterstorage.go` do the
same with `PoolCapacity` and `ClusterCapacity`. `DeviceCapacity` has no caller:
`operator/internal/controller/storagedevice_controller.go` still publishes the
device capacity its subscription cached, which the device stream never updates.

#### Rank nodes by write latency

The rebalancer compares each node against its own baseline, so it needs one
reading per node across every cluster it is considering.

```go
provider, err := prometheus.New(prometheusURL)
if err != nil {
    handleError(err)
}

// One query for every cluster named. p50 is the stable signal; p99 is dominated
// by journal, erasure-coding, and high-availability tail spikes.
byCluster, err := provider.ClusterLatencies(ctx, clusterIDs, prometheus.PercentileP50)
if errors.Is(err, prometheus.ErrLatencyDataNotReady) {
    return // the probe has not finished its first cycle; wait rather than fail
} else if err != nil {
    handleError(err)
}

for nodeID, latencyNS := range byCluster[clusterID] {
    compareToBaseline(nodeID, latencyNS)
}
```

A node with no measurement is absent from the result rather than zero, because
zero latency and no reading are not the same claim.

The baseline each reading is compared against comes from the same series over a
window rather than from its latest sample, so that one bad scrape does not move
it. `ClusterLatencySamples` returns every sample in `[now-window, now]` per
node, unrounded, for the caller to reduce:

```go
// The step should match the cadence the probe sidecar publishes at: finer
// repeats a sample, coarser drops readings the window contains.
samples, err := provider.ClusterLatencySamples(
    ctx, clusterIDs, prometheus.PercentileP50, 6*time.Hour, 5*time.Minute,
)
if err != nil {
    handleError(err)
}

for nodeID, window := range samples[clusterID] {
    setBaseline(nodeID, rejectOutliersAndTakeMedian(window))
}
```

_Today:_ `operator/internal/autoplacement/storage_node_selector.go` calls
`ClusterLatencies`, `baseline_strategy.go` calls `ClusterLatencySamples` for the
rolling-window baseline, and `logical_volume_selector.go` calls `VolumeIO` to
score candidates.

### Kubernetes correlation

#### Wire the resolver once per consumer

`kube.Resolver` is the single seam for every PV/PVC/VolumeAttachment/StorageClass
lookup. Pick the implementation that matches the consumer's caching, and keep the
rest of the code on the interface.

```go
// CSI driver: a standalone client-go informer factory.
resolver, err := kube.NewResolverFromFactory(factory)

// Operator: the controller-runtime manager cache — same implementation, so
// PV/PVC caching is not reimplemented per consumer.
resolver, err := kube.NewResolver(kube.ResolverConfig{
    PersistentVolumes:      pvInformer,
    PersistentVolumeClaims: pvcInformer,
    VolumeAttachments:      vaInformer, // optional; nil ⇒ Node/Attached stay zero
    StorageClasses:         scInformer, // optional; nil ⇒ ErrUnsupported
})

// One-shot paths, or where a stale cache is unacceptable: uncached reads.
resolver := kube.NewLiveResolver(clientset)
```

Indexers must be registered before the informers start. A controller-runtime
operator that indexes on its own manager cache should reuse the exported key
funcs so both consumers index identically:

```go
mgr.GetFieldIndexer().IndexField(ctx,
    &corev1.PersistentVolume{}, kube.IndexPVByVolumeHandle,
    func(o client.Object) []string {
        return kube.VolumeHandleKeys(o.(*corev1.PersistentVolume))
    })
```

_Today:_ `operator/internal/autoplacement/logical_volume_selector.go` holds an
`atlaskube.Resolver`, which `operator/internal/controller/volumerebalancer_controller.go`
backs with `NewLiveResolver`, and `csi-driver/internal/csi/controller/striped_freeze.go`
builds one the same way.

#### Answer "where is this volume attached?"

One call assembles the cross-resource view a drain, migration, or rebalancing
decision needs.

```go
binding, err := kube.ResolveBinding(ctx, resolver, handle)
if err != nil {
    handleError(err) // errs.ErrNotFound: no PV carries this handle
}
// binding.PersistentVolumeName / .PersistentVolumeClaim / .Node / .Attached
```

#### Split a volume handle instead of parsing it by hand

Every control-plane call keys off the three UUIDs the handle encodes.

```go
handle, err := kube.VolumeHandleFromPV(pv) // errs.ErrUnsupported for foreign PVs
if err != nil {
    handleError(err)
}
clusterID, poolID, volumeID, err := handle.Split()
```

_Today:_ several operator call sites still do `strings.SplitN(pv.Spec.CSI.VolumeHandle, ":", 3)`
(`logical_volume_selector.go`, `persistentvolumeclaim_controller.go`).
`VolumeHandle.Split` is the typed replacement and rejects malformed handles.

#### Read how a volume was provisioned

When you hold the `StorageClass` object (operator), parse the whole parameter set
at once instead of key by key.

```go
props, err := kube.ResolvePropertiesForPV(ctx, resolver, pv)
if err != nil {
    // errs.ErrUnsupported: not our driver; errs.ErrNotFound: PV names no class
    handleError(err)
}
_ = props.Pool
_ = props.QoS.RWIOPS
```

#### Exclude volumes that must not be moved alone

A namespaced volume shares its NVMe subsystem with siblings, so migrating or
rebalancing it disturbs every co-tenant. The StorageClass answers this centrally,
without host access:

```go
if props.IsMultiNamespace() { // max_namespace_per_subsys > 1
    // migration is subsystem-wide: skip rebalancing, or flag the migration
}
```

An unresolvable StorageClass is treated as single-namespace and logged,
because one unreadable class must not stall a migration.

_Today:_ the rebalancer's namespaced-set collection in
`operator/internal/autoplacement/logical_volume_selector.go`.

#### Respect a pinned volume

Pins block drains and rebalancing and drive
pin-change migrations. Use the helpers rather than reading annotations directly:
they encode the precedence (canonical annotation, then the two legacy host-id
forms) and deliberately exclude the one-shot `AnnoPlacementHint`, which is a
creation hint and not a pin.

```go
if kube.IsPinnedVolume(pvc.Annotations) {
    target := kube.PinnedNode(pvc.Annotations)
    // Migrate only when the pin actually changed, so the controller's own
    // writes do not re-trigger one.
    if target != pvc.Annotations[kube.AnnoSelectedStorageNodeApplied] {
        requestMigration(target)
    }
}
```

_Today:_ `operator/internal/controller/persistentvolumeclaim_controller.go`,
`simplyblockstoragenodeset_drain.go`, the rebalancer, and the placement webhook.

#### Gate a pool's volumes to its allowed nodes

A DHCHAP-gated pool restricts its volumes to the nodes in its `allowedNodes`,
through one label per pool on each of them. The operator and the CSI controller
service have to agree on that label, which is why its key is built here.

```go
// The operator, labeling a node it is allowing.
node.Labels[kube.PoolNodeLabelKey(pool.Status.UUID)] = kube.LabelPoolAllowed

// The operator, naming the same key in the pool's StorageClass.
params["dhchap_node_selector"] = kube.PoolNodeLabelKey(pool.Status.UUID)

// The CSI controller service, pinning the volume's PV to that key.
segments[params["dhchap_node_selector"]] = kube.LabelPoolAllowed
```

The controller matches the whole key the StorageClass names, since
prefix-matching a node in two pools would AND both pools' labels together.

The CSI node service does not publish these labels as topology keys. kubelet
records a node plugin's keys in the `CSINode` once, at registration, while the
operator adds and removes the labels as a pool's allowed nodes change, and a key
the `CSINode` lists but the `Node` no longer carries makes external-provisioner
fail `CreateVolume` for every claim on that worker (#1090).

_Today:_ `operator/internal/controllers/pool/storagepool_controller.go`
writes the labels, `operator/internal/controllers/pool/assignment.go` writes the
StorageClass parameter, and `csi-driver/internal/csi/controller/params.go`
matches the whole key.

#### Name generated objects

Migration Jobs, per-volume CRs and the like, named so the result is a valid DNS
label even for long prefixes:

```go
name := kube.NameWithID("mig-" + pv.Name) // "<prefix>-<6 char id>", ≤63 chars
```

Ids are random, not derived: retry with a fresh call on a name collision.

### Node & fabric

Everything in this section goes through `storage.Accessor`, one node's storage
as one value. There are two ways to get one, and the code after that point is
identical either way:

```go
// On the node itself:
store := storage.Local(nvme.SysfsConfig{})

// In the operator, for a node at the other end of a link:
store := storagerpc.Remote(peer.Conn())
```

Both give a `storage.Accessor`, which is a plain struct holding the two
resolvers:

```go
type Accessor struct {
    SubsystemResolver nvme.SubsystemResolver
    DeviceResolver    nvme.DeviceResolver
}
```

Call it two ways. The lookups are flat on the accessor and each says what it
returns, which is the usual way:

```go
dev, err := store.DeviceByUUID(ctx, lvolUUID)
sub, err := store.SubsystemByNQN(ctx, nqn)
all, err := store.ListDevices(ctx)
```

Or reach a resolver through its field, which is what you do when something else
wants the interface. `nvmeof.ConnectMultipathDevice(ctx, c, store.DeviceResolver, …)`
below is the example:

```go
store.DeviceResolver     // nvme.DeviceResolver
store.SubsystemResolver  // nvme.SubsystemResolver
```

#### Inspect a worker before it is given to a cluster

What a discovery run asks before it writes a document: which disks are free,
what the machine has to run a storage node with, which operating system it
boots, and which distribution installed the kubelet. One call, because a run
wants all of it about one worker and every caller would otherwise repeat the
same reads and the same partial-failure handling.

```go
inv, err := inventory.Collect(ctx, inventory.Config{
    // Reading a host from a pod means naming where its trees are mounted, and
    // the mount table is the one that matters: see the warning below.
    SysfsRoot:     "/host/sys",
    ProcRoot:      "/host/proc",
    HostRoot:      "/host",
    MountinfoPath: "/host/proc/1/mountinfo",

    // Omit these and the machine is read without a cluster around it.
    Kubernetes: inventory.KubernetesSources{
        Discovery: clientset.Discovery(),
        Nodes:     nodes.Items,
        // The Multus definitions one namespace holds. Independent of the two
        // above: giving it does not conclude the environment.
        NetworkAttachments: inventory.NetworkAttachmentSource{
            Discovery: clientset.Discovery(),
            Dynamic:   dynamicClient,
            Namespace: "simplyblock",
        },
    },
})
if err != nil {
    // inv still holds every reading that succeeded: a worker whose CPU tree is
    // unreadable has disks and NICs worth reporting. Record it and go on.
}

inv.CPU.OnlineCount             // logical CPUs; PhysicalCores and AffinityCount differ
inv.CPU.HyperThreading          // the kernel's own answer where it gives one
inv.Memory.AvailableBytes       // what a process could get; not the same as FreeBytes
inv.HugePages.AllocatedBytes()  // what is already set aside, across every size
inv.Interfaces                  // .SpeedMbps, .Virtual, .PCIAddress, .NUMANode
inv.HostOS.Distro               // ubuntu / rocky / rhel / talos, as os-release names it
inv.HostOS.Family               // Debian / RedHat / SUSE / Alpine / Arch; which packaging
inv.HostOS.Architecture         // uname's machine: x86_64, aarch64
inv.Environment.Distribution    // OpenShift / Talos / K3s / Rancher / Vanilla
inv.Environment.Evidence        // what it rested on, for the reviewer who corrects it
inv.NetworkAttachments.State    // Served / NotServed (no Multus) / Unread; empty when not asked
inv.NetworkAttachments.Definitions // .Name, .Config.Type, .Config.HostInterface, .ResourceName

// Every block device is returned, refused ones included, so that an
// administrator can be told why the disk they expected is not a candidate.
for _, c := range inv.Devices {
    switch {
    case c.Available():
        // Free: a whole disk, on a bus this recognized, that nothing is using
        // and that positively reads as holding nothing.
    case c.OnlyRejectedFor(blockdev.ReasonPartitioned):
        // The one refusal an administrator may override, for a stale table.
    default:
        // c.Rejections says what was found, in words, per ground.
    }
}
```

**NUMA is the join, not a detail.** A storage node is pinned to a socket and
needs its SPDK cores, its huge-page memory, its data NIC, and its disks on the
same side of the interconnect, so every reading carries the memory node it
belongs to and `ByNUMANode` puts them together:

```go
for _, node := range inv.ByNUMANode() {
    node.CPUs         // which online CPUs, over how many physical cores
    node.HugePages    // one entry per page size, each carrying that size
    node.Interfaces   // the NICs in this node's slots
    node.Devices      // the disks in this node's slots
}
```

The last entry is `NUMANodeUnknown` when something could not be placed — a
bridge, loopback, a disk behind a controller whose bus reports no node — and it
is absent when everything was. Dropping the unplaceable would make the rollup
read as the whole inventory while missing part of it.

**Reading a host from inside a pod: name its root filesystem too.** Every
container image carries an `/etc/os-release` of its own, so a collection that
leaves `HostRoot` at its default reads the probe image's distribution and
reports it as the worker's, with nothing about the answer looking wrong. The
architecture is the exception and needs no mount: `uname` answers for the
kernel, which is the host's.

**Reading a host from inside a pod: name its mount table.** A pod has its own
mount namespace, so `/proc/self/mountinfo` lists none of the host's mounts. A
collection that leaves `MountinfoPath` at its default therefore finds nothing
mounted and reports the disk carrying the host's root filesystem as free — the
one mistake in this whole flow that loses data. The host's table is PID 1's.
Everything else defaults sensibly; this one does not, and it is a field rather
than a guess because only the caller knows where it mounted `/proc`.

**A worker's NVMe disks may be invisible to the disk reading entirely.** A
controller is taken by rebinding it from the kernel's `nvme` driver to
`uio_pci_generic` or `vfio-pci`, and from that moment the kernel presents no
block device for it. SPDK does this, and so does a hypervisor passing a disk
through to a guest, a DPDK application, and anything else driving hardware from
userspace. On the fleet this was developed against, three of four workers had
four NVMe controllers each on `uio_pci_generic` and not one NVMe block device
between them — so a `class/block` scan reports "no NVMe disks" about a machine
with four. `inv.NVMeControllers` is the second half of the answer, and
`inv.ControllersBoundToUserspace()` is the question worth asking whenever a
draft came back empty.

Which driver is bound comes from sysfs; whether anything is still driving it
does not, and sysfs exports nothing that changes while a process holds the
character device — that was measured rather than assumed. `Collect` therefore
runs `pci.CheckHolders` and reports the answer per controller as `InUse`, and a
controller it could not check leaves `InUse` false and records why in the error
it returns. Dropping that error turns unknown into free, which is the one
mistake here that takes a running guest's disk away:

```go
if len(inv.AvailableDevices()) == 0 {
    if bound := inv.ControllersBoundToUserspace(); len(bound) > 0 {
        // Not a machine without storage: a machine whose storage something
        // else has. Which of the two answers applies is per controller —
        // InUse false is a leftover that pci.BindTo can reclaim, and InUse
        // true is a disk in service, which may belong to something this
        // product knows nothing about. pci.HeldBy names the process, and
        // pci.BindTo refuses while anything holds it either way.
    }
}
```

Two refusals are worth knowing about before writing anything that filters
devices by name. A fabric NVMe namespace is a simplyblock volume this node has
attached, it is called `nvmeXnY` exactly like a local disk, and the kernel puts
its multipath head under `devices/virtual` beside a dual-ported local disk's —
so neither the name nor the sysfs path separates them, and only the controllers'
`transport` does (`ReasonFabricNamespace`). And a device whose usage or content
could not be established is refused as `ReasonUnreadable` rather than being read
as free, which is the same rule the content reading below rests on.

_Today:_ nothing is wired to these yet. They are the node-side half of the
discovery action in
[`design-clusterdeploymentconfig.md`](../operator/docs/designs/crd-redesign/design-clusterdeploymentconfig.md)
§8, and the operator reaching a worker's inspection over the link is not built.

#### Decide whether a device may be formatted

The reading an irreversible write rests on: a `mkfs` or a `pvcreate` may only run
against a device positively read as holding nothing. Asking a tool what it
recognized cannot answer that. `blkid` reports "no filesystem here" and "this
device could not be read" with the same exit code, and it reports nothing at all
for a signature it does not know: a Linux software-RAID member with metadata 1.1
makes it exit 2 on a device that is neither degraded nor unreadable. So the
reading is taken from the device's own bytes, and a read failure is an error
rather than any reading at all.

```go
dev, err := blockdev.ResolveDevice("/dev/disk/by-id/nvme-...")  // size and block size
if err != nil {
    // The device could not be inspected. Refuse, and let the caller retry.
}

reading, err := blockdev.NewProber().Read(ctx, dev)
switch {
case err != nil:
    // The device could not be read. Never treat this as an empty device.
case reading.Content == blockdev.ContentBlank:
    // Positively all zeros in the first mebibyte, with no signature matched
    // anywhere. The only reading that permits a format.
case reading.Content == blockdev.ContentFilesystem:
    // reading.Type names it. Mount it; never re-probe and never hand it to a
    // helper that formats on its own probe.
case reading.Content == blockdev.ContentStackLayer:
    // An LVM physical-volume label. Activate the stack; do not pvcreate.
case reading.Content == blockdev.ContentSimplyblock:
    // This product's own storage superblock, from a deployment that is gone: a
    // device a storage node is driving is bound to a userspace driver and is
    // not a block device at all, so one readable here is held by nobody.
default:
    // ContentForeign: somebody else's data. Refuse, and say what was found
    // through reading.Detail.
}
```

`nvme.Namespace.BlockDevice()` produces the same `Device` for an attached volume,
which is the path a node service takes rather than resolving one from `/dev`.

_Today:_ the reading is built and covered by images captured from devices real
tools formatted (`atlas-lib/blockdev/testdata/images`, regenerated by
`hack/blockdev/capture-image.sh`). The `alceml` image is the exception that has
to be captured off a device a storage node wrote, since no formatting tool
produces that superblock and neither blkid nor wipefs knows it. Its consumers are still on the blkid probe:
the CSI driver's `NodeStageVolume` calls `BlkidProber` through `probeDiskFormat`
in `csi-driver/internal/csi/node`, and moving it onto `Read` is Phase 1 of
[`design-device-content-detection.md`](../operator/docs/designs/design-device-content-detection.md).

#### Attach a volume

The CSI node service's `NodeStageVolume`. Outside a single-node installation the
control plane answers with several endpoints in descending priority (primary,
secondary, tertiary), and attaching means
establishing *all* of them, in that order: a single-path attach leaves the
volume one node failure away from losing I/O, and connecting out of order hands
I/O to the wrong node until the kernel has the full ANA picture. So the flow is
always "ask the control plane where the volume lives → build a target per path →
connect them in order → wait for the block device."

```go
// The wait for a path to go live is bounded per path (10s by default), not per
// connect, so one unreachable node cannot eat the whole NodeStage deadline.
connector := nvmeof.NewFabricsConnector(nil, // nil ⇒ local sysfs resolver
    nvmeof.WithPathTimeout(15*time.Second))
store := storage.Local(nvme.SysfsConfig{})

// controlplane.Client implements lvol.Resolver, so the node service can depend
// on the interface and be tested without a control plane.
conn, err := client.Connection(ctx, handle)
if err != nil {
    handleError(err) // errs.ErrNotConnected: the volume is not published
}

// One target per endpoint, in the control plane's priority order. The connect
// tunables come with each endpoint; options override them and add what only
// the node knows (its host identity, a local timeout policy).
targets := nvmeof.Targets(conn,
    nvmeof.WithCtrlLossTMOSec(60), // explicit: 0 and -1 are both meaningful
    nvmeof.WithHostNQN(hostNQN),
)

// The whole of NodeStage in one call: attach every path in the given order,
// then wait for the block device that comes up behind them. NSID picks the
// namespace on a multi-namespace subsystem; 0 means the subsystem's only one.
//
// It takes an nvme.DeviceResolver rather than the accessor, hence the field —
// and it must be a local one, because the wait resolves device symlinks against
// whatever filesystem it runs on. Never hand it a storagerpc.Remote.
dev, results, err := nvmeof.ConnectMultipathDevice(ctx, connector,
    store.DeviceResolver, targets, nvme.NamespaceID(conn.NSID))

// results comes back even on error, so per-path reporting happens either way.
for _, r := range results {
    switch {
    case !r.Live:
        log.Info("path unavailable", "address", r.Target.Address, "error", r.Err)
    case r.AlreadyPresent:
        log.V(1).Info("path already attached", "address", r.Target.Address)
    }
}
if err != nil {
    handleError(err) // no path came up at all, or none produced a device
}
stage(dev.Namespace.DevicePath) // /dev/nvme0n1 — the multipath head, not a leg
```

Prefer the composed call over assembling it by hand. Both halves have a failure
mode that is easy to get wrong and expensive when you do: the paths must be
attached in the control plane's order, because the first one up carries I/O
until the kernel has the full ANA picture; and the device wait must not guess
between a freshly connected namespace and a stale one the kernel has yet to
reap, since handing back the wrong block device is a data-corruption-grade
mistake. A path whose node is down is skipped, not reordered, so a partially
reachable volume still stages.

Connecting is idempotent per path, since a controller already fronting an
endpoint is left alone rather than duplicated, so a retried NodeStage
re-establishes only
what is missing. `Connector.Connect` is the single-path form (`ConnectPaths` with
one target), and `nvmeof.ConnectDevice` pairs it with the device wait for the
cases that genuinely have one path.

Once attached, `nvme.DeviceSelector` addresses the volume in any later lookup,
with `ListDevicesBySelector` when a caller wants to see *every* match rather
than the first:

```go
sel := nvme.DeviceSelector{NQN: conn.NQN, UUID: volumeID.String()}
matched, err := store.ListDevicesBySelector(ctx, sel)
```

_Today:_ the CSI node service still connects, repairs, and ANA-reconciles paths
with nvme-cli in `csi-driver/internal/initiator/initiator.go`. `FabricsConnector` is the
kernel-direct replacement (it needs no nvme-cli binary in the node image).

#### Detach without collateral damage

Disconnecting a subsystem tears down every namespace on it, so a namespaced
volume must not disconnect on unstage:

```go
out, err := nvmeof.DetachDevice(ctx, connector, dev)
if err != nil {
    handleError(err) // the question went unanswered; the fabric was not touched
}
if out.SharedSubsystem {
    // Unmount only, leave the fabric up for the volumes that share it.
    // store.CoTenants(ctx, dev) names the current ones for an event.
    return nil
}
```

The gate is `nvme.Device.IsMultiNamespace`, meaning *can* this subsystem hold
other volumes, not whether it currently does. Enumerating the neighbors describes
only the moment it was looked at: a namespace can join a shared subsystem
between the check and the disconnect, and then a correct "none right now" answer
is still destructive. So a subsystem provisioned to be shared is never
disconnected on one volume's behalf, even while it happens to hold only that one.

That answer sometimes needs an Identify Controller command, which wants a live
controller and Linux. `DetachDevice` returns the error rather than assuming, so
reaping a subsystem whose controllers are all dead is an explicit
`connector.Disconnect`, never a default.

`Disconnect` takes down every path of the subsystem, releasing them in ANA order
(unusable and non-optimized legs first, the optimized one last) so I/O still in
flight keeps the best path it has until the end.

Every one of these questions also has a pure form taking a snapshot the caller
owns, which is the cheap way to sweep many devices, since one `List` answers all
four for all of them:

```go
all, err := store.ListDevices(ctx)
if err != nil {
    handleError(err)
}
for _, d := range all {
    if nvme.HasCoTenants(d, all) || nvme.HasSiblings(d, all) {
        report(d, nvme.CoTenants(d, all), nvme.Siblings(d, all))
    }
}
```

#### Watch and repair path health

The node-side connection guardian. `Device` values are immutable snapshots, so
re-resolve to observe change rather than expecting a value to update.

```go
dev, err := store.DeviceByUUID(ctx, volumeID.String()) // fresh snapshot
if err != nil {
    handleError(err)
}

// One question, whatever the multipath configuration: can this volume serve
// I/O? Accessible weighs the ANA view when there is one and falls back to
// controller liveness when the kernel publishes no per-path legs.
if !dev.Accessible() {
    log.Info("volume attached but unusable", "device", dev.Namespace.DevicePath)
}
for _, p := range dev.Namespace.Paths {
    if !p.ANAState.Accessible() { // inaccessible / persistent-loss / change
        log.Info("path carries no servable I/O", "path", p.Name, "ana", p.ANAState)
    }
}

// How many paths *should* exist is a control-plane question — the set changes
// after a migration or a node replacement — so repair re-asks and reconnects.
conn, err := client.Connection(ctx, handle)
if err != nil {
    handleError(err)
}

// The whole repair in one call: establish the published paths that are not up,
// in priority order, and report what is left over. Safe on every tick —
// connecting is idempotent per path, so a volume already attached over all of
// them costs one controller lookup each and changes nothing.
state, err := nvmeof.ReconcilePaths(ctx, connector, store.SubsystemResolver, conn,
    nvmeof.WithCtrlLossTMOSec(60))
if err != nil {
    handleError(err) // non-nil only when no path could be established at all
}
switch {
case state.Down():
    log.Error(nil, "volume cannot serve I/O", "nqn", state.NQN)
case state.Degraded():
    log.Info("volume short of paths", "live", state.Live, "expected", state.Expected)
}

// Stale paths are reported, never removed: a path missing from the control
// plane's answer right now is not necessarily gone for good — a node in restart
// is the obvious case — and tearing down a controller changes a live data path.
for _, c := range state.Stale {
    log.Info("attached path no longer published", "controller", c.ID, "address", c.Address.TrAddr)
}
```

`connector.IsConnected(ctx, nqn)` is the cheap coarse check ("any live
controller at all") for callers that only need to know whether the subsystem is
attached, e.g., before deciding to clean up.

#### Follow a DHCHAP key rotation

Once a rotation has switched the target to a new key pair, a controller
attached under the old pair fails its next authentication, a reconnect
included. Rekey the controllers in place, from the connect string the control
plane answers for the host they present, rather than reconnecting them. Do it
only after the target serves the new pair: a controller given a key the target
does not accept yet loses its path.

```go
rekeyed, err := nvmeof.RefreshDHCHAPKeys(ctx, store.SubsystemResolver, conn.NQN, nvmeof.DHCHAPKeys{
    HostNQN:    hostNQN, // only controllers presenting it are touched
    Secret:     conn.Endpoints[0].DHCHAPSecret,
    CtrlSecret: conn.Endpoints[0].DHCHAPCtrlSecret,
})
```

It writes `dhchap_secret` and `dhchap_ctrl_secret` under one controller at a
time, skips a key the controller already holds and a controller connected
without DHCHAP, and names no secret in its error. A rekey takes its path down
for a moment, so it writes nothing while any path of the subsystem is not
`live` (`ErrPathNotLive`), waits for each rekeyed controller to stay `live`
before the next, and stops at one that does not come back
(`ErrRekeyedPathDown`). `nvmeof.Rekeyer` sets that pacing. `nvmeof.HoldsDHCHAPSecret(ctrl)` answers which
controllers authenticate at all without handing the caller the secret.

*Today:* the CSI node plugin's `internal/keyrotation` watches each pool's
`dhchap_keys` and calls it for the pool's attached subsystems once the
rotation has reached every storage node.

#### Find the other devices of one volume

A volume can surface as several block devices sharing its namespace UUID when a
stale controller has not been reaped yet, and a teardown has to release every
one of them. This is a state to detect and clear, not one to run in: a live
simplyblock volume is one namespace head, with its paths selected inside it by
ANA state.

```go
siblings, err := store.Siblings(ctx, dev) // re-scans the node
if err != nil {
    handleError(err)
}
for _, s := range siblings {
    release(s.Namespace.DevicePath)
}
```

These live on the accessor, not on `nvme.Device`, because they re-scan and a
rescan needs a resolver — a device that quietly carried one would hide the cost,
which over a link is a round trip each. `nvme.Siblings(dev, all)` is the pure
form over a snapshot you already hold, and the one to use when sweeping many
devices.

Siblings and co-tenants are the two opposite relations, and mixing them up is a
data-loss bug: siblings are the *same* volume reached another way and all have to
go, co-tenants are *other* volumes that must be left alone. `nvme.IsSibling` and
`nvme.IsCoTenant` are the single-pair predicates behind all of them.

#### Detect a namespaced volume host-side

Where no StorageClass is in reach. Conclusive sysfs cases cost nothing, and only a
lone namespace at NSID 1 needs an Identify Controller command (Linux only, live
controller required):

```go
multi, err := dev.IsMultiNamespace()
switch {
case errors.Is(err, errs.ErrUnsupported):   // not Linux
case errors.Is(err, errs.ErrNotConnected):  // no live controller to Identify
}
```

#### Build or parse an lvol NQN

Without string formatting at the call site:

```go
subsysNQN := nqn.Make(clusterID.String(), volumeID.String())

if s, ok := nqn.Parse(dev.Subsystem.NQN); ok {
    _, _ = s.ClusterID, s.LvolID
}
```

A host NQN is the same story from the other end. `nqn.Host(nodeUID)` composes
the identity an access-controlled pool authorizes, and `nqn.HostUUID` reads it
back out — which is what a `--hostid` has to be derived from, since the kernel
pairs hostid with hostnqn by comparison.
`nqn.DefaultHost` reads the node's other host identity, the one nvme-cli
presents on a connect that names none: `/etc/nvme/hostnqn`, or the persisted
hostid in `/var/lib/nvme/hostid` composed with `nqn.NVMeHost` while that file
is not written yet.

_Today:_ the CSI driver builds every host NQN with `nqn.Host` (its node service
and its reconnect loop), derives the DHCHAP `--hostid` with `nqn.HostUUID`
(`csi-driver/internal/initiator`), and reads the cluster and lvol out of a
subsystem NQN with `nqn.Parse` (`internal/controlplane`, `internal/initiator`,
`internal/reconnect`). It kept its own copies of the last two until the
`internal/csi/common` split, when they were adopted and deleted.
The CSI node plugin publishes `nqn.DefaultHost` on its Node
(`internal/csi/node/host_nqn.go`), so the operator can name both identities
when a two-node fence revokes them.

#### Assemble an LVM stack on a device

LVM answers "which device does this volume group live on" by scanning devices
and matching the UUIDs and names it finds written in their content. That is
unambiguous while no two visible devices carry the same content, which is the
normal case here: every volume group is named after its own lvol and every
`pvcreate` mints a fresh PV UUID, so a node's other tenants cannot answer a
lookup meant for this volume however many are attached.

Cloning breaks that on purpose. A byte-level clone or snapshot restore copies
its source's PV and VG UUIDs *and its VG name* verbatim, so from the moment a
clone is attached beside its source until `ImportClonedVolumeGroup` has
re-stamped it, the two are the same volume group as far as a name lookup is
concerned. Two consequences, both confirmed live:

- **A scan reports a duplicate PV** and can resolve later commands against
  whichever of the two its cache happened to pick.
- **A name-based existence check isn't tied to a device.** `vgs <name>` answers
  "does a volume group called X exist anywhere LVM is allowed to look?" rather
  than "does it exist *on this device*." That reported a volume group as
  already present when it had never been created on the device being asked
  about, leaving no logical volume behind it and failing `mkfs`.

This package answers identity questions from a device's own content rather than
a name lookup, and scopes the commands that need it (`--devices`) so a scan
cannot reach the other copy. **Which commands need it is the package's decision,
not its caller's**, and no method takes a device list. A command that names a
device scopes itself to it. A command that addresses a volume group or logical
volume by name runs unscoped, because by then the name is unique.

Identity is typed, not a bare string: `PhysicalVolume`, `VolumeGroup`, and
`LogicalVolume` each wrap the one string that identifies them, so passing a
device path where a VG name belongs is a compile error, not an LVM failure
discovered at runtime. `LogicalVolume` carries its `VolumeGroup` rather than a
bare name for the same reason: a caller pairing the wrong VG with an LV by
hand is a mistake the type system catches instead of one that surfaces as
"volume group not found." None of the three references a `Manager`: they are
plain values, comparable with `==`, and the same value works with any
`Manager` instance.

```go
mgr := lvm.NewManager()
pv := lvm.PhysicalVolume{DevicePath: devicePath}

// Content-based, not "vgs <name>": the zero VolumeGroup means genuinely blank,
// or unreadable — both read the same way to a caller deciding whether to
// create fresh.
volumeGroup, err := mgr.VolumeGroup(ctx, pv)
if err != nil {
    handleError(err)
}
switch {
case volumeGroup != expectedVolumeGroup:
    // Genuinely blank device (or a foreign identity to resolve first, e.g. a
    // byte-level clone) — create fresh.
default:
    logicalVolume := lvm.LogicalVolume{VolumeGroup: volumeGroup, Name: logicalVolumeName}
    hasLV, err := mgr.HasLogicalVolume(ctx, logicalVolume)
    if err != nil {
        handleError(err)
    } else if hasLV {
        err = mgr.ActivateVolumeGroup(ctx, volumeGroup) // reactivate, never recreate
    } else {
        // Orphaned: pvcreate/vgcreate completed, the final lvcreate did not.
        err = mgr.RemoveVolumeGroup(ctx, volumeGroup) // fall through to a fresh create
    }
}

if _, err := mgr.CreatePhysicalVolume(ctx, pv); err != nil {
    handleError(err)
}
// Variadic: one device for VDO, several for a striped volume group.
if _, err := mgr.CreateVolumeGroup(ctx, expectedVolumeGroup, pv); err != nil {
    handleError(err)
}
if _, err := mgr.CreateLogicalVolume(ctx, expectedVolumeGroup, poolName, logicalVolumeName, def); err != nil {
    handleError(err)
}
```

Every named method has this shape: build the right LVM/dm-vdo command, scope it
if its operands call for that, and wrap the error with the operation it was
attempting. `Run` stays available as an escape hatch for a command that doesn't
have a named method yet, and is always unscoped: a command that has to be scoped
belongs in the package as a named method, since the scope follows from the
operands. Reaching for `Run` first is exactly the duplication this package
exists to prevent.

A freshly attached device may turn out to be a byte-level clone or snapshot
restore of another volume, and resolving that is one call, safe and cheap to
make on any device before staging it:

```go
// Refresh, probe the device's own identity, and if it is somebody else's
// volume group, re-stamp it and rename the logical volume inside. Returns the
// foreign VolumeGroup it found, or the zero value when there was nothing to
// resolve. A group without the ownership tag is re-stamped only when the
// recognizer knows its layout as the driver's from before the tag existed;
// plans.RecognizeStack is the one the driver uses.
previous, err := mgr.ResolveClonedVolumeGroup(ctx, pv, volumeGroup, logicalVolumeName,
    plans.RecognizeStack(poolName), poolName)
if err != nil {
    handleError(err)
}
if previous != (lvm.VolumeGroup{}) {
    log.Warnf("device %s carried a foreign VG identity %q, re-stamped as %s",
        devicePath, previous.Name, volumeGroup.Name)
}
```

The order is not the caller's to get right, which is why the sequence lives in
the package: the refresh has to precede the probe or the probe reads a stale
cache, the probe has to be content-based or it cannot see a foreign identity at
all (the volume group on disk is still named after the source), and the rename
has to follow the import because `vgimportclone` renames the volume group but
leaves the logical volume inside named after the source. The trailing arguments
name logical volumes to preserve, for the structural ones a stack names
identically in every volume, such as VDO's pool. `ImportClonedVolumeGroup` and
`RenameLogicalVolume` remain available for a recovery path that needs one step
alone.

A group spanning several devices, such as a striped volume's members, is
resolved with `ResolveClonedVolumeGroupSet`, which takes every device of the
group and imports them in one `vgimportclone`. LVM refuses to re-stamp a group
from one of its devices while the command is scoped away from the rest, so
calling `ResolveClonedVolumeGroup` once per member fails on the first. Devices
that disagree about their group are `ErrSplitClone`, and nothing is changed.
The physical-volume layer (`volstack/layers/lvmphysicalvolume.go`) is the one
caller today.

VDO is a built-in `VolumeProvisioning` handler in `lvm` itself (`vdo.go`),
registered by this package's own `init` rather than requiring a caller to
import a separate subpackage for the side effect: `CreateLogicalVolume`
consults the registry for the extra `lvcreate` flags a `LogicalVolumeDefinition`
asking for compression or deduplication implies, so a caller spells neither
`--type vdo` nor `y`/`n` itself. A forgotten import used to be how this
degenerated silently to a plain linear volume; making the registration
unconditional is what closed that gap.

`RemoveOrphanedDMNodes` is the fallback when the backing device is already gone
and `RemoveVolumeGroup`/`DeactivateVolumeGroup` can no longer read the metadata
they need: it clears the live dm nodes directly, retrying across a few passes so
removing a dependent unblocks what it was blocking. `HasOrphanedDMNodes` answers
the same listing without removing anything, for a caller — `volstack`'s own
`lvmVolumeGroup` layer — that has to tell "the group is gone" from "the group's
members are gone but it is still mapped" with no member device left to read.

`ForgetDevice` runs `lvmdevices --deldev` against one device, which is the only
thing that prunes an entry from `/etc/lvm/devices/system.devices`. Nothing else
does, so a node otherwise accumulates one stale entry per device that went away
without a clean teardown. It is hygiene rather than correctness, and the one
caller is the release that already had to fall back to the dm-node cleanup
above, which is the release whose device is gone for good.

The per-volume stack lifecycle PR #402 originally built as `lvm/vdo`
(`CreateOrAttach`, `ResolveClone`, `Deactivate`, `Remove`, `Grow`,
`SetFeatures`) retired once `volstack`'s three LVM layers absorbed it (issue
#277, below): each of those operations is now one layer's `Ensure`, `Release`,
`Destroy`, or `Grow`, composed through the runner rather than called directly,
and the flat package was deleted with nothing left importing it.

#### Bring up a volume's stack

`volstack` is a volume's node side expressed as ordered layers, and
`volstack/plans` is the catalog of the orders that mean something. Build the node
once per process, because the seams are the host's rather than any volume's, then
name the kind of volume and hand the plan to the runner.

```go
node := plans.NewNode(plans.NodeConfig{
	HostNQN:    hostNQN,
	HostID:     hostID,
	Connector:  nvmeof.NewCLIConnector(subsystems),
	Devices:    nvme.NewSysfsDeviceResolver(nvme.SysfsConfig{}),
	Manager:    lvm.NewManager(),
	Content:    blockdev.NewProber(),
	Filesystem: mounter, // the consumer's own mount library
})

plan := node.Plain(connection, plans.Volume{
	UUID:        handle.VolumeID,
	StagingPath: stagingPath,
	FsType:      fsType,
})

runner := volstack.NewRunner(volstack.NewStore("/var/lib/simplyblock/stacks"))
artifact, err := runner.Up(ctx, handle.String(), plan)
```

There are five shapes, and they are the design's plan table: `RawBlock`
(`fabric` alone, which is raw block mode as a shorter plan rather than a flag
inside a stage function), `Plain` (`fabric` → `filesystem`), `LVM` (`fabric` →
`lvmPhysicalVolume` → `lvmVolumeGroup` → `lvmLogicalVolume` → `filesystem`, for
client-side deduplication or compression), `LVMRawBlock` (the same without the
filesystem, because what deduplicates a volume is the logical volume rather than
the filesystem over it), and `Striped` (the LVM layers above a `members`
composite, for a volume assembled over several namespaces). The last three take
a `LogicalVolumeOptions`, which is the only thing separating a linear volume
from a VDO or a striped one: one layer, three definitions.

`LogicalVolumeOptions.PoolName` reaches two layers. The logical-volume layer
takes it as `lvcreate`'s `<vg>/<pool>` target, and the physical-volume layer
takes it as a name to leave alone when it resolves a clone: the pool is
structural and named identically in every volume's group, so a resolution that
did not know about it would rename the pool instead of the volume carrying the
source's name.

Deciding which shape a volume gets stays with the consumer, because that answer
comes from a StorageClass, a volume capability, and the node's role for the
volume, none of which this library knows about. What it does own is the layer
list each shape means, so that a node service and the tests that cover it cannot
disagree about what a staged volume looks like.

`VolumeGroupName` and `LogicalVolumeName` are the LVM naming rule on their own,
for a caller that has a volume's identity and no plan: a teardown driven from a
stack record, or a sweep looking for what this driver left behind, has to name
the group the way the plan that created it did, character for character.

Building a plan reaches nothing. It resolves no device, runs no command, and
reads no sysfs, so a consumer can unit-test the selection it makes and only the
runner needs a host.

_Today:_ the CSI node service is the consumer. `csi-driver/internal/csi/node`
builds the seams once in `stack.go`, selects one of the four single-namespace
rows per volume in `plan.go`, and every node RPC on the data path is one runner call
against the result: `NodeStageVolume` is `Up`, `NodeUnstageVolume` is `Down`,
`NodePublishVolume` and a restage are `Heal`, `NodeExpandVolume` is `Grow`, and
an unstage of a volume that is being deleted is the one caller of `Destroy`. A
class asking for client-side compression or deduplication is what selects `LVM`,
with `LogicalVolumeOptions` carrying the VDO pool name and the capability a node
has to advertise. The on-node integration suite (`test/integration/onnode`) is
the other caller, and it fills the seams with the implementations that ship:
nvme-cli, the sysfs resolvers, `lvm.Manager`, and `blockdev.Prober`. The
`Striped` shape has no consumer yet.

### Operator ↔ CSI link

#### Reach a node's services from the operator

The operator needs to ask nodes questions, but nothing listens on a node. The CSI
pods dial the operator instead and hold the connection open; the operator issues
its RPCs back down it. Each link is a yamux session, so both ends run an ordinary
gRPC server *and* an ordinary client on it — which end dialed stops mattering
once the session exists.

Operator side, as a leader-election `Runnable`:

```go
hub, err := link.NewHub(link.HubConfig{
    Listener: tls.NewListener(lis, servingTLS), // bearer tokens: encrypt the link
    Auth: &link.KubeAuthenticator{
        Client:    clientset,
        Audiences: []string{"atlas-link"},
        ServiceAccounts: map[link.PeerKind][]string{
            link.PeerKindNode:       {"simplyblock/csi-node"},
            link.PeerKindController: {"simplyblock/csi-controller"},
        },
    },
    // Only the replica doing the reconciling may hold peers; the rest turn them
    // away so they redial to the leader.
    Accepting: func() bool {
        select {
        case <-mgr.Elected():
            return true
        default:
            return false
        }
    },
})
go hub.Serve(ctx)
```

CSI side, one call for the whole lifecycle — dial, identify, serve, reconnect:

```go
// The files are read on every attempt: they are mounted from Secrets that can
// be populated after the pod starts, and rotated in place later. A missing
// file fails the attempt and never downgrades it to plaintext.
dial, err := link.TLSFileDialer("simplyblock-csi-link.simplyblock.svc:9500", link.TLSFiles{
    CAFile:   "/etc/simplyblock/tls/ca.crt",
    CertFile: "/etc/simplyblock/tls/tls.crt", // mutual TLS only
    KeyFile:  "/etc/simplyblock/tls/tls.key",
})
agent, err := link.NewAgent(link.AgentConfig{
    Dial:        dial,
    ID:          link.NodePeer(os.Getenv("NODE_NAME")),   // downward API
    InstanceUID: os.Getenv("POD_UID"),                    // supersedes a stale session
    Token:       link.TokenFile("/var/run/secrets/atlas/link/token"),
    Register:     nodeServer.Register,  // see "Serve a node's NVMe state" below
    Capabilities: storagerpc.Capabilities(),
})
go agent.Run(ctx)
```

A peer's identity is never taken from what it says. Every node plugin pod shares
one ServiceAccount, so a token proves DaemonSet membership, not which node sent
it; `KubeAuthenticator` derives the node from the token's bound-pod claims and
refuses a `Hello` that disagrees.

#### Serve a node's NVMe state, and read it from the operator

This is the other half of `storage.Accessor` (see [Node & fabric](#node--fabric)):
the node serves its own, and the operator fills in the same struct with clients
that reach it. Everything written against the local resolvers runs unchanged
against a node elsewhere in the cluster — which is the point of there being one
type and no mixed form. `storage` itself carries no gRPC; the transport is
`storage/storagerpc`.

On the node:

```go
nodeServer, err := storagerpc.NewServer(storage.Local(nvme.SysfsConfig{}))
// nodeServer.Register is the link agent's Register hook, above.
```

In a reconciler:

```go
conn, err := hub.Registry().Conn(link.NodePeer(nodeName))
if errors.Is(err, link.ErrNoSession) {
    // Not a failure: the node is mid-rollout, or leadership just moved.
    // ErrNoSession classifies as Unavailable/retryable, so requeue.
    return ctrl.Result{RequeueAfter: backoff}, nil
}

store := storagerpc.Remote(conn)                // a storage.Accessor
dev, err := store.DeviceByUUID(ctx, lvolUUID)   // errs.ErrNotFound as usual
if err != nil {
    return ctrl.Result{}, err
}
if !dev.Accessible() {                         // derived from fields that crossed
    // attached, but nothing can serve I/O to it
}

// Needs to be current, not as-of-scan-time — costs a round trip:
shared, err := store.HasCoTenants(ctx, dev)
```

The snapshot crosses whole, so everything derived from it is just as true on the
operator: `Accessible`, and the pure filters `nvme.Siblings` / `nvme.CoTenants`.
The re-scanning questions on `Accessor` work too — by asking the same node again.

Two things to keep in mind. Each call is a round trip, so a caller wanting
several answers should `List` once and use the package-level filters
(`nvme.Siblings`, `nvme.CoTenants`, `DeviceSelector.Filter`) over the snapshot;
the `Accessor` methods of the same name are for when being current is the point.
And the `nvmeof` composition helpers must not be assembled across a link:
`WaitForDevice` resolves device symlinks against the filesystem it runs on, so
in the operator it would consult the operator's `/dev`. Those belong on the node,
behind their own RPC.

#### Forget the flows translated to a dead backend

A Service's ClusterIP is translated to a backend by the first packet of a
connection, and conntrack keeps that translation for the life of the entry. When
the backend goes away, a client that retries its SYN on the same tuple keeps the
entry alive and keeps reaching the dead address, after the EndpointSlice has
moved on. kube-proxy clears such entries for UDP only. The node forgets them when
asked, for one protocol, one port, and one address, never more:

```go
// On the node (the CSI node plugin, host network, privileged):
srv, err := conntrackrpc.NewServer(conntrack.Forget)
cfg.Register = func(r grpc.ServiceRegistrar) { storageSrv.Register(r); srv.Register(r) }
cfg.Capabilities = append(storagerpc.Capabilities(), conntrackrpc.Capabilities()...)

// From the operator, per node peer:
sel := conntrack.Selector{Protocol: conntrack.TCP, DstPort: 2049, ReplySource: oldPodIP}
for _, p := range registry.PeersOfKind(link.PeerKindNode) {
    if p.HasCapability(conntrackrpc.CapabilityFlows) {
        n, err := conntrackrpc.Remote(p.Conn()).Forget(ctx, sel)
    }
}
```

*Today:* the operator's `NFSExport` reconciler asks for it when a pNFS metadata
server pod goes away, through `operator/internal/csilink/flows.go`, and
`csi-driver/internal/driver/driver.go` serves it on every node plugin.

#### Read a host NIC's address and test a connection from the host

A NIC that a `host-device` definition moves into a pod holds its address in the
host's namespace until the pod takes it, and the kernel NVMe/TCP initiator
connects from that same namespace. Only a process on the host's network sees
either, so the operator asks the CSI node plugin, which runs there:

```go
// On the node (the CSI node plugin, host network, privileged):
srv, err := netcheckrpc.NewServer(
    func(sel netcheck.Selector) (netcheck.Report, error) { return netcheck.Interface(inventory.Config{}, sel) },
    netcheck.Connect,
)
cfg.Register = func(r grpc.ServiceRegistrar) { storageSrv.Register(r); srv.Register(r) }
cfg.Capabilities = append(storagerpc.Capabilities(), netcheckrpc.Capabilities()...)

// From the operator, for the worker's own peer:
report, err := netcheckrpc.Remote(p.Conn()).InterfaceAddresses(ctx, netcheck.Selector{Name: "ens4"})
res, err := netcheckrpc.Remote(p.Conn()).Connect(ctx, "10.10.100.200", 4426, 5*time.Second)
```

An interface the host lacks, a refused connection, and a timeout are answers
(`Found` false, `Connected` false with a reason), and only a call that fails is
an error. A worker with no linked plugin that advertises
`netcheckrpc.CapabilityCheck` is `netcheckrpc.ErrUnavailable`, which a caller
treats as not yet verifiable and never as passed.

*Today:* the storage node reconciler reads the NIC address before a node is added
and runs the reachability gate after it is online, through
`operator/internal/csilink/hostcheck.go`, and `csi-driver/internal/driver/driver.go`
serves it on every node plugin.

#### Deliver a bucket's mount to a gateway node

An `S3Bucket`'s gateway Deployment runs on a changing set of nodes, and every
pod on a node needs the same bucket mounted at the same path with no pod spec
of its own changing to get it (`design-bucket-provisioning.md` §5). No new
component runs on the node for this: `DeliverBucket` and `WithdrawBucket` wrap
the CSI node plugin's own `NodeStageVolume`/`NodePublishVolume` and
`NodeUnpublishVolume`/`NodeUnstageVolume`, called by the operator instead of
kubelet, over the same `csi-link` session `NFSExport` assembly already reaches
a node through.

```go
// On the node (the CSI node plugin), wrapping its own NodeServer:
type deliverer struct{ ns *node.Server }

func (d *deliverer) Deliver(ctx context.Context, b bucketdeliveryrpc.Bucket) error {
    path := derivedTargetPath(b.Name) // under the DaemonSet's own Bidirectional hostPath subtree
    if _, err := d.ns.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
        VolumeId: b.VolumeHandle, StagingTargetPath: path, VolumeContext: b.VolumeContext,
    }); err != nil {
        return err
    }
    _, err := d.ns.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
        VolumeId: b.VolumeHandle, StagingTargetPath: path, TargetPath: path,
    })
    return err
}

srv, err := bucketdeliveryrpc.NewServer(&deliverer{ns: nodeServer})
cfg.Register = func(r grpc.ServiceRegistrar) { nodeServer.Register(r); srv.Register(r) }
cfg.Capabilities = append(cfg.Capabilities, bucketdeliveryrpc.Capabilities()...)

// From the operator, per node newly in the gateway Deployment's pod set:
conn, err := registry.Conn(link.NodePeer(nodeName)) // the same lookup NFSExport assembly uses
if err == nil {
    err = bucketdeliveryrpc.Remote(conn).Deliver(ctx, bucketdeliveryrpc.Bucket{
        Name: bucketName, VolumeHandle: pv.Spec.CSI.VolumeHandle, VolumeContext: volumeContext,
    })
}
```

The bind mount `NodePublishVolume` makes under the plugin's own `Bidirectional`
`hostPath` subtree reaches every gateway pod on that node via `HostToContainer`
propagation, already confirmed on a live cluster
(`operator/docs/designs/design-bucket-provisioning.md` §5.4). `Withdraw` reverses it the same way,
and both read and write the plugin's existing stack record, so its own
restart-recovery path covers a delivered bucket with no new persistence.

*Today:* wired end to end. `csi-driver/internal/csi/node/bucketdelivery.go`
is the node-side `deliverer` (W-11), `S3BucketReconciler` is the
operator-side caller (W-12, `kubernetes/operator/internal/controllers/
objectstore/s3bucket_delivery.go`), and `ObjectStoreReconciler` mounts every
gateway pod's `GatewayMountRoot` hostPath so a bucket delivered after the pod
started still reaches it (`kubernetes/operator/internal/controllers/
objectstore/objectstore_build.go`).

### Cross-cutting

#### Map errors at the consumer's boundary

Every package wraps the `errs` sentinels, so a CSI service translates once:

```go
func status(err error) error {
    switch {
    case errors.Is(err, errs.ErrNotFound):
        return grpcstatus.Error(codes.NotFound, err.Error())
    case errors.Is(err, errs.ErrAlreadyExists):
        return grpcstatus.Error(codes.AlreadyExists, err.Error())
    case errors.Is(err, errs.ErrNotConnected):
        return grpcstatus.Error(codes.FailedPrecondition, err.Error())
    case errors.Is(err, errs.ErrUnsupported):
        return grpcstatus.Error(codes.InvalidArgument, err.Error())
    }
    return grpcstatus.Error(codes.Internal, err.Error())
}
```

#### Handle optional fields

Generated request bodies and Kubernetes types are full of them. Read them without
one-off nil checks:

```go
target := ptr.To(60)                              // *int for a set-or-omit field
scName := ptr.From(pvc.Spec.StorageClassName, "")  // deref with default, trimmed
replicas := ptr.IntFromOrZero(spec.Replicas)
size := ptr.ClampToInt(sizeBytes, false)           // saturates, never wraps
```

#### Never drop a cleanup error

`deferrers` logs it with the call site that scheduled the defer:

```go
defer deferrers.Close(resp.Body)
defer deferrers.Run(cancelWatch)
```

Where an API takes a `func()` instead of a call, such as `t.Cleanup`, `CloseFn`
and `RunFn` return the cleanup and log the site that registered it:

```go
t.Cleanup(deferrers.CloseFn(conn))
t.Cleanup(deferrers.RunFn(func() error { return os.RemoveAll(dir) }))
```

#### Bound a call that blocks in the kernel

A sysfs read, an ioctl, a device open, or the wait for a child process can sit
in the kernel until a wedged controller is torn down, and no context reaches it.
Run it under `bounded`, which gives up at the deadline with an error wrapping
`context.DeadlineExceeded`, and fails at once while an earlier call on the same
key is still stuck:

```go
b, err := bounded.Call(path, bounded.ReadTimeout, func() ([]byte, error) {
    return os.ReadFile(path)
})

// nvme-cli: the key names the target and never the secrets on the command line.
out, err := bounded.Output(ctx, bounded.CommandTimeout, "nvme list", "nvme", "list", "-o", "json")
```

Everything in `nvme` and `nvmeof` that touches the kernel already goes through
it, so a resolver or a connector never needs wrapping again.

_Today:_ `csi-driver/internal/initiator/initiator.go` (`execNVMeQuery`).

#### Validate user-supplied outbound URLs

Before the operator sends a request to one (e.g., a Prometheus endpoint from a
CR):

```go
if err := net.ValidateExternalURL(spec.PrometheusURL); err != nil {
    handleError(err) // non-http(s) scheme, unresolvable host, or blocked IP range
}
```

_Today:_ `operator/internal/controllers/cluster/storagecluster_controller.go`.

### Testing against the seams

Every public API is an interface or accepts a config, so consumer tests need no
kernel, `/sys`, `nvme-cli`, cluster, or control plane:

```go
// Point the whole accessor at a fixture tree.
store := storage.Local(nvme.SysfsConfig{
    SysRoot: "testdata/sys",
    DevRoot: "testdata/dev",
})

// Or compose one from fakes — the resolvers are the seam worth faking, and a
// partial accessor is fine: what is missing reports errs.ErrUnsupported rather
// than answering as an empty node.
store := storage.Accessor{DeviceResolver: &fakeDevices{...}}

// Uncached resolver over a fake clientset — real index/aggregation logic.
resolver := kube.NewLiveResolver(kfake.NewSimpleClientset(pv, pvc, sc))

// Fake the fabric: implement nvmeof.Connector (4 methods) or lvol.Resolver (2).
```

## Design

- **Domain packages are public and read like the problem** (`nvme`,
  `nvmeof`, `lvol`), one cohesive concern each. No `pkg/` prefix.
- **Public APIs are interfaces** (`nvme.SubsystemResolver`/`nvme.DeviceResolver`, `nvmeof.Connector`,
  `lvol.Mapper`) so the operator and CSI driver can unit-test against
  fakes without a kernel, `/sys`, or `nvme-cli` present.
- **One node's storage is one value** (`storage.Accessor`), reached the same way
  whether it is this machine or one across a link. It is a struct, not an
  interface: there is a single implementation and the variation is in what goes
  *in* it, which is also what lets the questions that re-scan live on it instead
  of becoming an obligation on every implementer.
- **Snapshots carry no handles.** `nvme.Device` and friends are immutable scans
  with nothing pointing back at what produced them, so they compare, copy and
  cross a wire as the values they look like. Anything needing a fresh scan is a
  method on the accessor, where the cost of asking is visible.
- **The Linux grunt work hides in `internal/`** (sysfs parsing, command
  execution). It can change freely, and consumers depend on behavior, not
  mechanism.
- **Dependency direction flows one way:** `kube`/`controlplane`/`nvmeof` →
  `lvol` → `nvme`, with `errs`/`nqn`/`ptr`/`net` as leaf utilities. No import
  cycles. `nvmeof` depends on `lvol` only to turn a control-plane `Connection`
  into fabric targets, and the fabric mechanics know nothing about volumes.
- **Kubernetes deps are confined to `kube`.** Only that package imports
  `k8s.io/api` and `k8s.io/client-go`, and importing `nvme`/`nvmeof`/etc.
  pulls no Kubernetes deps. (client-go is already in both the operator and
  CSI driver, so this adds nothing to either consumer's graph.)
- **One shared resolution implementation.** `kube.NewResolver(ResolverConfig)`
  returns an `InformerResolver` that works off any `cache.SharedIndexInformer`,
  whether a standalone client-go `SharedInformerFactory` (CSI driver) or a
  controller-runtime manager cache (operator), so PV/PVC/VolumeAttachment
  caching lives here once instead of being reimplemented per consumer. The
  pure index key funcs in `index.go` are reused by both the client-go
  indexer and a controller-runtime `FieldIndexer`.
- **Errors are sentinels in `errs`** so CSI can map them to gRPC status
  codes (`ErrNotFound` → `codes.NotFound`) at its boundary.

## Development

```bash
go test -race ./...
go vet ./...
```
