// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a plan is built with: this node's identity, and an implementation of
// every seam the layers take.
//
// It is resolved once and shared by every plan a process builds, because these
// are properties of the host rather than of a volume: one connector, one view of
// sysfs, and one LVM. Keeping them here is also what keeps the shapes in
// plans.go free of construction detail, so that a row of the plan table reads as
// the list of layers it is.

package plans

import (
	"context"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/devmapper"
	"github.com/simplyblock/atlas/lvm"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/nqn"
	"github.com/simplyblock/atlas/nvme"
	"github.com/simplyblock/atlas/nvmeof"
	"github.com/simplyblock/atlas/volstack"
	"github.com/simplyblock/atlas/volstack/layers"
)

// NodeConfig is what a node is built from. Every field is a seam the layers take
// as an interface, which is what lets a consumer's tests build real plans and
// run them against recorded doubles rather than a kernel.
type NodeConfig struct {
	// HostNQN and HostID are this node's identity, presented on every connect so
	// that an allowed-hosts pool authorizes the right host.
	HostNQN string
	HostID  string

	// Connector attaches and detaches the fabric, and Devices answers what is
	// attached.
	Connector nvmeof.Connector
	Devices   nvme.DeviceResolver

	// Manager runs the LVM commands the middle layers are made of.
	Manager *lvm.Manager

	// Content is the reading a formatting decision rests on. A device that could
	// not be read, or that carries something this driver did not put there, is
	// not an empty device, and this is what says so.
	Content layers.ContentReader

	// Filesystem formats and mounts. The CSI driver passes the Kubernetes mount
	// utilities, because atlas has no business depending on them.
	Filesystem layers.FilesystemOps

	// PriorFormat answers what a volume is recorded as carrying, from a record
	// kept away from the device itself, and which volume the record was written
	// for (layers.RecordOwner). It is consulted only when the device reads
	// blank. It is what stands between a probe that failed and a volume
	// that gets reformatted, so a consumer holding such a record should pass it:
	// the CSI driver reads the volume's claim. A consumer that keeps none leaves
	// it nil, and the reading decides alone.
	PriorFormat func(ctx context.Context, volume Volume) (layers.PriorRecord, error)

	// Mapper runs the device-mapper commands of the dmLinear indirection, and
	// defaults to the host's dmsetup.
	Mapper layers.DMMapper

	// Resolve answers what the kernel says about a device path, and defaults to
	// blockdev.ResolveDevice. It is a seam only because the logical-volume layer
	// creates a device-mapper node and has to describe it upward, which a test
	// has no device-mapper for, so a caller running on a real node has nothing to
	// decide here.
	Resolve layers.DeviceResolver
}

// Node is everything the layers need from the host, resolved once so that every
// plan a process builds shares one connector and one view of sysfs.
type Node struct {
	cfg NodeConfig
}

// NewNode holds the given seams, filling in those that have a single shipped
// implementation.
//
// The two filled in here are the two whose absence is not an error but a panic.
// Both are concrete types rather than interfaces, so a layer reaching a nil one
// dereferences it: the manager is a *lvm.Manager whose methods take a pointer
// receiver, and a nil receiver panics inside the command it was about to run
// rather than returning. In a node plugin that is the process, and with it that
// node's CSI. A consumer that wants its own passes it; one that forgets gets the
// real thing rather than a crash on the first LVM command.
//
// The host id is taken from the host NQN's own UUID rather than from the node's
// /etc/nvme/hostid, because the kernel keeps the pair strictly 1:1: a node
// holding even one connection under the default identity would otherwise refuse
// every connect naming this one. A caller that set both keeps what it set.
//
// It still validates nothing else. A missing interface seam surfaces at the
// first call through it as an ordinary nil-interface panic that names the seam,
// and refusing to build a plan here would only move that failure earlier without
// making it clearer.
func NewNode(cfg NodeConfig) *Node {
	if cfg.Resolve == nil {
		cfg.Resolve = blockdev.ResolveDevice
	}
	if cfg.Manager == nil {
		cfg.Manager = lvm.NewManager()
	}
	if cfg.HostID == "" && cfg.HostNQN != "" {
		if hostID, ok := nqn.HostUUID(cfg.HostNQN); ok {
			cfg.HostID = hostID
		}
	}
	return &Node{cfg: cfg}
}

// fabric is the bottom layer of every plan: one namespace, attached.
// dmLinear is the indirection between the fabric and what uses the volume
// (docs/consistency-group-colocation.md §6 in sbcli): its device survives a
// move of the volume's namespace to another subsystem.
func (n *Node) dmLinear(volume Volume) volstack.Layer {
	mapper := n.cfg.Mapper
	if mapper == nil {
		mapper = devmapper.New(nil)
	}
	return layers.NewDMLinear(layers.DMLinearConfig{
		Name:     layers.DMLinearName(volume.UUID),
		Mapper:   mapper,
		Resolve:  n.cfg.Resolve,
		ReadOnly: volume.ReadOnly,
	})
}

func (n *Node) fabric(connection lvol.Connection) volstack.Layer {
	return layers.NewFabric(layers.FabricConfig{
		Connection: connection,
		Connector:  n.cfg.Connector,
		Devices:    n.cfg.Devices,
		HostNQN:    n.cfg.HostNQN,
		HostID:     n.cfg.HostID,
	})
}

// filesystem is the top layer of every plan that has one.
func (n *Node) filesystem(volume Volume) volstack.Layer {
	return layers.NewFilesystem(layers.FilesystemConfig{
		FsType:                volume.FsType,
		DefaultFsType:         volume.DefaultFsType,
		StagingPath:           volume.StagingPath,
		MountFlags:            volume.MountFlags,
		FormatOptions:         volume.FormatOptions,
		ReservedBlocksPercent: volume.ReservedBlocksPercent,
		Encrypted:             volume.Encrypted,
		PriorFormat:           n.priorFormat(volume),
		Ops:                   n.cfg.Filesystem,
		Content:               n.cfg.Content,
	})
}

// priorFormat binds the node's record to one volume, which is the shape the
// layer takes it in: the layer knows it is asking about the device beneath it
// and has no volume to name.
//
// A node keeping no record contributes nothing, rather than a function that
// answers with an empty string, so that the layer can tell a consumer without a
// record from one whose record is empty.
func (n *Node) priorFormat(volume Volume) func(context.Context) (layers.PriorRecord, error) {
	if n.cfg.PriorFormat == nil {
		return nil
	}
	return func(ctx context.Context) (layers.PriorRecord, error) {
		return n.cfg.PriorFormat(ctx, volume)
	}
}

// physicalVolume labels the device below as belonging to this volume's group.
// It is told the logical volume's name as well as the group's, because resolving
// a clone renames the group and leaves the volume inside it named after the
// source.
//
// The pool, when the options name one, is passed as a name to preserve for the
// same reason: it is structural rather than per-volume, carries the same name in
// every volume's group, and renaming it along with the clone's source-named
// volume would leave the logical volume pointing at a pool that no longer
// answers to what its metadata calls it.
func (n *Node) physicalVolume(volume Volume, options LogicalVolumeOptions) volstack.Layer {
	var preserve []string
	if options.PoolName != "" {
		preserve = []string{options.PoolName}
	}
	return layers.NewLVMPhysicalVolume(layers.LVMPhysicalVolumeConfig{
		VolumeGroup:            volume.VolumeGroup(),
		LogicalVolume:          volume.LogicalVolume(),
		PreserveLogicalVolumes: preserve,
		RecognizeStack:         RecognizeStack(preserve...),
		Manager:                n.cfg.Manager,
		Content:                n.cfg.Content,
	})
}

// volumeGroup is the layer between the physical volumes and the logical one.
func (n *Node) volumeGroup(volume Volume, options LogicalVolumeOptions) volstack.Layer {
	var preserve []string
	if options.PoolName != "" {
		preserve = []string{options.PoolName}
	}
	return layers.NewLVMVolumeGroup(layers.LVMVolumeGroupConfig{
		VolumeGroup:            volume.VolumeGroup(),
		LogicalVolume:          volume.LogicalVolume(),
		PreserveLogicalVolumes: preserve,
		Tags:                   volume.InformationalTags(),
		Manager:                n.cfg.Manager,
	})
}

// logicalVolume is the one volume inside that group, whatever type the options
// say it is to be.
func (n *Node) logicalVolume(volume Volume, options LogicalVolumeOptions) volstack.Layer {
	return layers.NewLVMLogicalVolume(layers.LVMLogicalVolumeConfig{
		VolumeGroup:   volume.VolumeGroup(),
		LogicalVolume: volume.LogicalVolume(),
		PoolName:      options.PoolName,
		Definition:    options.Definition,
		Capability:    options.Capability,
		Manager:       n.cfg.Manager,
		Resolve:       n.cfg.Resolve,
	})
}
