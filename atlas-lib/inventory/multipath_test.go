// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// NVMe disks the kernel presents through native multipath, read off a captured
// OpenShift worker.
//
// It lives beside the other tests that replay a host capture because the
// layout is the kernel's and not one a fixture could be trusted to invent:
// RHEL 9 and RHCOS enable nvme_core.multipath, and a drive that advertises more
// than one controller is then published as a head under
// devices/virtual/nvme-subsystem, with its controller only reachable through
// the subsystem.

package inventory

import (
	"testing"

	"github.com/simplyblock/atlas/blockdev"
)

// multipathWorker is an HPE Gen11 OpenShift worker with six Samsung PM1733a
// drives and an NS204i boot controller. Every namespace on it is a multipath
// head, each reached through exactly one PCIe controller. The capture is
// sanitized: serials, namespace identifiers, MAC addresses, UUIDs, and the
// hostname are synthetic, and the PCI topology is the machine's.
const multipathWorker = "ocp-worker-nvme-multipath"

// Regression: a discovery run in NVMe mode on this worker found no disk at all,
// while a logical block device run found all of them. The scan took the PCI
// address and the memory node by climbing the head's own sysfs path, which is
// under devices/virtual and reaches no PCI device, so every disk was reported
// with no address and on no node. The NVMe class names a disk by its PCI
// address, and refused every one.
//
// The controller is where both live, and a head with one PCIe controller is
// reached through that controller and nothing else. A partition of a head sits
// inside the head's directory, one level further from the subsystem, and was
// read on no bus at all: the same run refused every partition on the worker as
// UnknownTransport.
func TestAMultipathHeadIsReadAtItsControllersAddress(t *testing.T) {
	root := hostFixture(t, multipathWorker)
	cfg := syntheticHost(root)
	cfg.DevRoot = devRootOf(root)

	devices, err := cfg.inspector().Candidates(t.Context())
	if err != nil {
		t.Fatalf("read the block devices: %v", err)
	}

	want := map[string]struct {
		pci  string
		numa int
	}{
		"nvme0n1": {"0000:de:00.0", 1},
		"nvme1n1": {"0000:df:00.0", 1},
		"nvme2n1": {"0000:e0:00.0", 1},
		"nvme3n1": {"0000:e1:00.0", 1},
		"nvme4n1": {"0000:02:00.0", 0},
		"nvme5n1": {"0000:4e:00.0", 0},
		"nvme6n1": {"0000:4f:00.0", 0},
		// Partitions of the two 3.84 TB drives, on their disks' controllers.
		"nvme2n1p1": {"0000:e0:00.0", 1},
		"nvme3n1p2": {"0000:e1:00.0", 1},
	}
	found := map[string]bool{}
	for _, device := range devices {
		w, ok := want[device.Name]
		if !ok {
			continue
		}
		found[device.Name] = true
		if device.Transport != blockdev.TransportNVMe {
			t.Errorf("%s is on %s, want NVMe: its controller reports pcie", device.Name, device.Transport)
		}
		if device.PCIAddress != w.pci {
			t.Errorf("%s has the PCI address %q, want %s, which is its controller's", device.Name, device.PCIAddress, w.pci)
		}
		if device.NUMANode != w.numa {
			t.Errorf("%s is on memory node %d, want %d, which is its controller's", device.Name, device.NUMANode, w.numa)
		}
	}
	for name := range want {
		if !found[name] {
			t.Errorf("%s is missing from the scan", name)
		}
	}
}
