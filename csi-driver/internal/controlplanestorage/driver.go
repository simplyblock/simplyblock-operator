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

import "fmt"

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

// Driver serves the identity, controller, and node services for one node.
type Driver struct {
	cfg Config
	fs  FS
}

// New returns a Driver for cfg, reading the filesystem through fs.
func New(cfg Config, fs FS) *Driver {
	return &Driver{cfg: cfg, fs: fs}
}
