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
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/mount-utils"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/csi-driver/internal/recoverykey"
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
	// KeyStore names the key store new volumes are encrypted with, and is
	// empty when they are not encrypted (design §5.9).
	KeyStore string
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

// ValidateKeyStore checks that --key-store is empty or names one of the
// stores the plugin runs.
func (c Config) ValidateKeyStore(running ...string) error {
	if c.KeyStore == "" || slices.Contains(running, c.KeyStore) {
		return nil
	}
	return fmt.Errorf("--key-store is %q, and the plugin runs only %s", c.KeyStore, strings.Join(running, " and "))
}

// Loops is the part of atlas-lib/loopdev the driver uses, so tests replace it.
type Loops interface {
	// Probe reports whether the node can hand out a loop device.
	Probe() error
	// Find returns the loop device a file is attached to.
	Find(backing string) (device string, found bool, err error)
	// Attach attaches a file with autoclear and direct I/O and returns the
	// device held open: release closes it, which detaches it unless it was
	// mounted in between.
	Attach(backing string) (device string, release func() error, err error)
}

// Deps are the driver's ways into the host.
type Deps struct {
	// FS reads the filesystem holding the root.
	FS FS
	// Run runs fallocate and mkfs.ext4.
	Run blockdev.Runner
	// Loops attaches, finds, and probes loop devices.
	Loops Loops
	// Mounter mounts and unmounts on the host.
	Mounter mount.Interface
	// Now, read by the directory-usage cache, is the clock.
	Now func() time.Time
	// Walk sums the bytes a directory volume holds.
	Walk func(dir string) (int64, error)
	// Sys is the sysfs mount point, /sys unless a test replaces it.
	Sys string
	// HostEtc is where the plugin mounts the host's /etc.
	HostEtc string
	// PersistentVolumes lists the cluster's PVs for the sweep (§5.8).
	PersistentVolumes func(context.Context) ([]corev1.PersistentVolume, error)
	// PersistentVolumeClaims lists the cluster's claims for the sweep, which
	// keeps the volume of a claim that still exists.
	PersistentVolumeClaims func(context.Context) ([]corev1.PersistentVolumeClaim, error)
	// Event records an event on this node's Node object.
	Event func(reason, message string)
	// Crypt formats, opens, and closes LUKS2 containers.
	Crypt Crypt
	// KeyStores are the key stores the plugin runs. A volume's metadata names
	// the one that wrapped its key.
	KeyStores []KeyStore
	// Recovery is the recovery key every new volume key is also sealed under,
	// or nil (design §5.9.4).
	Recovery *recoverykey.PublicKey
	// RecoveryPrivateKey reads the private recovery key from the recovery
	// Secret, and returns nil without an error when the Secret does not exist.
	RecoveryPrivateKey func(ctx context.Context) ([]byte, error)
}

// Driver serves the identity, controller, and node services for one node.
type Driver struct {
	cfg  Config
	deps Deps

	// mu serializes the capacity check and the allocation it admits, so two
	// creates on one node cannot both pass a check only one of them fits.
	// Every call that creates or removes a volume holds it.
	mu sync.Mutex

	// usage caches each directory volume's walked size, so the kubelet's
	// periodic stats calls walk a directory at most once a minute.
	usageMu sync.Mutex
	usage   map[string]walked
}

// walked is one directory volume's size and when it was read.
type walked struct {
	bytes int64
	at    time.Time
}

// New returns a Driver for cfg, reaching the host through deps.
func New(cfg Config, deps Deps) *Driver {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Walk == nil {
		deps.Walk = walkSize
	}
	if deps.Sys == "" {
		deps.Sys = "/sys"
	}
	if deps.HostEtc == "" {
		deps.HostEtc = "/host/etc"
	}
	return &Driver{cfg: cfg, deps: deps, usage: map[string]walked{}}
}
