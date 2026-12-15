// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package controlplanestorage is the CSI driver that serves the simplyblock
// control plane's own volumes (FoundationDB and its Prometheus) from the root
// filesystem of the node the pod runs on (design-controlplane-storage.md §5).
//
// It is a separate driver from csi.simplyblock.io, built as its own binary
// (cmd/controlplane-storage) into the same image, and it never calls the
// control plane: the control plane's database lives on these volumes, so the
// driver has to start and serve while the control plane is down. Each node
// runs the node plugin and its own external-provisioner in distributed mode,
// so the controller service answers for the node it runs on only.
package controlplanestorage

import (
	"fmt"
	"sync"

	"github.com/simplyblock/atlas/blockdev"
)

const (
	// DriverName is the CSI driver's name.
	DriverName = "controlplane-storage.csi.simplyblock.io"

	// TopologyKey is the one topology segment the driver reports: each node is
	// its own segment, which is what distributed provisioning requires.
	TopologyKey = "topology.controlplane-storage.csi.simplyblock.io/node"
)

// Config is what the binary's flags set.
type Config struct {
	// Version is reported by GetPluginInfo.
	Version string
	// NodeID is the node's name.
	NodeID string
	// Root is where volumes live, the same path inside the container and on
	// the host.
	Root string
	// AllowedNamespace is the only namespace CreateVolume accepts claims from.
	AllowedNamespace string
	// ReservePercent is the share of the filesystem holding Root that volumes
	// never take.
	ReservePercent int
}

// Validate refuses a configuration the driver cannot serve with, naming the
// flag that carries the bad value.
func (c Config) Validate() error {
	switch {
	case c.NodeID == "":
		return fmt.Errorf("--node-id is required")
	case c.Root == "":
		return fmt.Errorf("--root is required")
	case c.AllowedNamespace == "":
		return fmt.Errorf("--allowed-namespace is required")
	case c.ReservePercent < 0 || c.ReservePercent >= 100:
		return fmt.Errorf("--reserve-percent is %d, and has to be at least 0 and below 100", c.ReservePercent)
	}
	return nil
}

// Loops is the part of atlas-lib/loopdev the driver uses, so tests replace it.
type Loops interface {
	// Probe reports whether the node can hand out a loop device.
	Probe() error
	// Find returns the loop device a file is attached to.
	Find(backing string) (device string, found bool, err error)
}

// Deps are the driver's ways into the host.
type Deps struct {
	// FS reads the filesystem holding the root.
	FS FS
	// Run runs fallocate and mkfs.ext4.
	Run blockdev.Runner
	// Loops attaches, finds, and probes loop devices.
	Loops Loops
}

// Driver serves the identity, controller, and node services for one node.
type Driver struct {
	cfg  Config
	deps Deps

	// mu serializes the capacity check and the allocation it admits, so two
	// creates on one node cannot both pass a check only one of them fits.
	// Every call that creates or removes a volume holds it.
	mu sync.Mutex
}

// New returns a Driver for cfg, reaching the host through deps.
func New(cfg Config, deps Deps) *Driver {
	return &Driver{cfg: cfg, deps: deps}
}
