// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node service: the CSI RPCs that run on the node the volume is attached
// to, rather than wherever the controller plugin happens to be.
package node

import (
	"context"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/simplyblock/atlas/freeze"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/nvme"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
	"github.com/simplyblock/csi-driver/internal/fabric"
	"github.com/simplyblock/csi-driver/internal/guardian"
	sbkube "github.com/simplyblock/csi-driver/internal/kubernetes"
	"github.com/simplyblock/csi-driver/internal/mount"
)

type Server struct {
	*csicommon.DefaultNodeServer
	// mounter performs the node-local half of staging: reading a device,
	// formatting and mounting it, and managing the path it is mounted on. It is
	// injectable so a test can script the probe's answers and observe exactly
	// which commands staging chose to run, which is how the never-format
	// contract is asserted.
	mounter *mount.Mounter
	// stack is the volume stack the node RPCs drive: the host seams a plan is
	// built with, and the runner that walks it. It is injectable for the same
	// reason the mounter is, so a test can assert which verb an RPC chose
	// without a fabric under it.
	stack *stack
	// repairFabric diagnoses a subsystem a bring-up could not get a device out
	// of, and reports whether it tore anything down. It is a field so a test can
	// drive the retry without a kernel, and because the repair reaches sysfs
	// directly rather than through the stack.
	repairFabric func(ctx context.Context, subsystemNQN string, nsID nvme.NamespaceID) bool
	// identifyStaged names the namespace behind a staging path by reading the
	// host, for a volume whose stashed context and stack record both fall short.
	// It is a field for the reason repairFabric is one: it reaches sysfs and the
	// mount table directly, and a test has neither.
	identifyStaged func(ctx context.Context, stagingTargetPath string) (lvol.Connection, error)
	// ensureInitiator reports why this node cannot connect a volume, or nil when
	// it can. It is a field because it asks the kernel, and a test has none.
	ensureInitiator func(ctx context.Context) error
	// unstagePNFSFn replaces unstagePNFSVolume in a test, which has no NFS
	// mount and no fabric. It is given the volume ID, the staging target
	// path, and the stashed volume context.
	unstagePNFSFn func(ctx context.Context, volumeID, stagingTargetPath string, vc map[string]string) error
	// pnfsConnectionFn replaces the control plane's answer in pnfsConnection
	// for a test, which has no control plane, and releaseDeletedFn replaces
	// releaseDeletedBacking, which reaches the fabric.
	pnfsConnectionFn func(ctx context.Context, volumeID string, vc map[string]string) (lvol.Connection, string, error)
	releaseDeletedFn func(ctx context.Context, subsystemNQN, volumeUUID string) error
	volumeLocks      *csicommon.VolumeLocks
	// freezes are the striped volumes suspended on this node for a snapshot
	// (freeze.go).
	freezes *freeze.Holds
	// swapGate is the node's swap service, asked whether it is holding a
	// volume's I/O before a stage, unstage, publish, or expand touches the
	// mapping it holds. Nil before the service is built, when nothing is held.
	swapGate   swapGate
	kubeClient kubernetes.Interface
	// exports reads NFSExports for a pNFS volume's health. Nil disables it.
	exports  dynamic.Interface
	manager  *sbkube.Manager
	guardian *guardian.Guardian
	// maxAttachedVolumes is how many volumes this worker may have attached at a
	// time, reported to the scheduler by NodeGetInfo. Zero is no limit.
	maxAttachedVolumes int64
	// deviceMapper is whether this host can run the dmLinear indirection, as
	// the probe at start found it. Set before the service serves.
	deviceMapper bool
	// publishMapper makes the read-only device a raw-block volume is published
	// through when a pod asks for it read-only (publish_readonly.go). Nil is
	// the host's dmsetup.
	publishMapper publishMapper
}

// New builds the node service. It performs no I/O and starts nothing: the
// background loops the node plugin runs, the connection monitor and the
// guardian, are started by the driver, next to the operator link, so that
// constructing a service does not launch a daemon.
//
//nolint:unparam // error return kept for constructor symmetry / future use
func New(d *csicommon.CSIDriver, kubeClient kubernetes.Interface, manager *sbkube.Manager) (*Server, error) {
	mounter := mount.New()
	return &Server{
		DefaultNodeServer: csicommon.NewDefaultNodeServer(d),
		mounter:           mounter,
		stack:             newStack(mounter, stackRecordDir),
		repairFabric:      fabric.RepairAttach,
		identifyStaged:    stagedIdentity(nvme.SysfsConfig{}),
		ensureInitiator:   hostInitiatorCheck().ensure,
		volumeLocks:       csicommon.NewVolumeLocks(),
		freezes:           newFreezes(),
		kubeClient:        kubeClient,
		manager:           manager,
	}, nil
}

// AttachGuardian gives the node service the guardian to report a volume's total
// path loss to. It is set after construction because the guardian and the
// service are started by the driver in that order.
func (ns *Server) AttachGuardian(g *guardian.Guardian) {
	ns.guardian = g
}
