// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package sysfs provides low-level access to the Linux sysfs hierarchy:
// path-layout constants, (raw and typed) attribute-reading helpers, and the
// device-tree questions in paths.go. It is internal so these details stay out
// of the public APIs built over it and can change freely.
//
// The layout constants below are NVMe's, because that is the hierarchy the
// public `nvme` package builds its Subsystem/Controller/Namespace model out of.
// The readers and the path helpers are not: class/block and class/net are the
// same shape of tree, and `blockdev` and `inventory` read them with these.
//
// Observed layout (NVMe-oF/TCP, multipath, kernel 5.14 / Rocky 9):
//
//	<mount>/class/nvme/nvme0                   -> controller (path/leg)
//	  address, transport, state, cntlid, cntrltype, subsysnqn,
//	  hostnqn, hostid, queue_count, sqsize, kato, ctrl_loss_tmo,
//	  reconnect_delay, fast_io_fail_tmo, numa_node, dev, ...
//
//	<mount>/class/nvme-subsystem/nvme-subsys0  -> subsystem
//	  subsysnqn, model, serial, firmware_rev, subsystype, iopolicy,
//	  nvme0 -> ../../nvme-fabrics/ctl/nvme0    (controller links)
//	  nvme0n1/                                 (block namespace head)
//	  ng0n1/                                   (generic char namespace)
//
//	<mount>/class/nvme-subsystem/nvme-subsys0/nvme0n1 -> namespace
//	  nsid, uuid, nguid, wwid, csi, size, nuse, metadata_bytes,
//	  ro, hidden, dev, queue/logical_block_size, ...
//
// Per-controller namespace legs appear as nvmeXcYnZ under the controller
// (e.g., nvme0c0n1), and the host I/O device is the subsystem-level nvmeXnY.
package sysfs

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/simplyblock/atlas/bounded"
)

const (
	// DefaultMount is the conventional sysfs mount point.
	DefaultMount = "/sys"
	// DefaultDev is the conventional device-node directory.
	DefaultDev = "/dev"

	// Subpaths under the sysfs mount point.
	ClassNVMe      = "class/nvme"           // one dir per controller (nvmeN)
	ClassSubsystem = "class/nvme-subsystem" // one dir per subsystem (nvme-subsysN)
	ClassFabrics   = "class/nvme-fabrics"   // NVMe-oF fabrics control
)

// ReadAttr reads the sysfs attribute file at the joined path and returns
// its contents with surrounding whitespace trimmed (the kernel terminates
// values with a newline and pads some fields with spaces).
//
// The read gives up after bounded.ReadTimeout with an error wrapping
// context.DeadlineExceeded. Some attributes are produced by the driver at read
// time, and a controller wedged in error recovery can hold such a read in the
// kernel until the controller is torn down.
func ReadAttr(elem ...string) (string, error) {
	path := filepath.Join(elem...)
	b, err := bounded.Call(path, bounded.ReadTimeout, func() ([]byte, error) {
		return os.ReadFile(path)
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// List returns the entry names of the joined directory path. A missing
// directory yields an empty slice and no error, the common case on hosts
// with no NVMe devices.
//
// A listing that does not return within bounded.ReadTimeout is an error, never
// an empty slice: a caller reading "no devices" from a stuck scan would report
// every attached device gone.
func List(elem ...string) ([]string, error) {
	path := filepath.Join(elem...)
	entries, err := bounded.Call(path, bounded.ReadTimeout, func() ([]os.DirEntry, error) {
		return os.ReadDir(path)
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, nil
}

// --- typed attribute readers ---
//
// These wrap ReadAttr with the parsing sysfs values commonly need. A
// missing or unparsable attribute falls back to the zero value (or the
// supplied default), matching the kernel's own "absent means unset"
// convention, and so does one whose read timed out. Callers that must
// distinguish absence or a timeout use ReadAttr directly.

// String reads a sysfs attribute and returns its trimmed contents, or the
// empty string if the attribute is missing or unreadable.
func String(elem ...string) string {
	s, _ := ReadAttr(elem...)
	return s
}

// Int reads a sysfs attribute as a base-10 integer, returning def if the
// attribute is missing or unparsable (e.g., numa_node's "-1" sentinel).
func Int(def int, elem ...string) int {
	s := String(elem...)
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// Uint16 reads a sysfs attribute as a base-10 unsigned 16-bit integer,
// returning 0 if the attribute is missing or unparsable.
func Uint16(elem ...string) uint16 {
	n, _ := strconv.ParseUint(String(elem...), 10, 16)
	return uint16(n)
}

// Uint32 reads a sysfs attribute as a base-10 unsigned 32-bit integer,
// returning 0 if the attribute is missing or unparsable.
func Uint32(elem ...string) uint32 {
	n, _ := strconv.ParseUint(String(elem...), 10, 32)
	return uint32(n)
}

// Uint64 reads a sysfs attribute as a base-10 unsigned 64-bit integer,
// returning 0 if the attribute is missing or unparsable.
func Uint64(elem ...string) uint64 {
	n, _ := strconv.ParseUint(String(elem...), 10, 64)
	return n
}

// Bool reads a sysfs boolean attribute, reporting true only for the
// kernel's "1" (missing or any other value reads as false).
func Bool(elem ...string) bool {
	return String(elem...) == "1"
}

// ModTime is the modification time of a sysfs node, zero when it cannot be
// stat'd.
//
// For a kernfs directory this is when the kernel created the object, and it
// stays put for the object's lifetime: kernfs does not touch a directory's
// mtime when children are added to it, so a controller's mtime is not disturbed
// by its namespaces attaching afterward. Verified on 5.14 against a live
// NVMe-oF attach: the controller directory's mtime landed 2ms before
// `nvme connect` returned, and was unchanged 81s later with the namespace
// attached and the volume mounted.
func ModTime(elem ...string) time.Time {
	fi, err := os.Stat(filepath.Join(elem...))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}
