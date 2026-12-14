// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// How many devices an NVMe controller a document names hands over: its
// namespaces, read from a probe report.
//
// A document names an NVMe controller once, by its PCI address, and the control
// plane hands every namespace on it to the data plane as a device of its own. A
// GCP worker's local SSDs are one controller with a namespace per disk, so a
// count of addresses is a count of controllers and undercounts the devices the
// cluster gets. It lives here because the report and what makes a device usable
// are discovery's subject, and the deployment's device floors ask it.

package discovery

import (
	"github.com/simplyblock/atlas/blockdev"

	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

// inUseReasons are the refusals that say something on the host is using a
// device. Claiming a controller detaches it from the kernel whole, which takes
// every namespace on it, so one namespace in use leaves the controller nothing
// to hand over. The other refusals are about what a device carries or how it
// was read, which the control plane formats away or a reviewer decides on, and
// do not take the device's siblings with them.
var inUseReasons = []blockdev.Reason{
	blockdev.ReasonMounted,
	blockdev.ReasonSwapArea,
	blockdev.ReasonStacked,
	blockdev.ReasonRAIDMember,
	blockdev.ReasonBusy,
	blockdev.ReasonHeldOpen,
}

// NamespacesOn is how many namespaces the NVMe controller at address hands
// over, as the report saw it.
//
// A controller something holds hands over none, and so does one with any
// namespace or partition in use, since the data plane can only take the
// controller with all of them. known is false when the report shows the
// controller presenting no namespace at all: a controller already detached from
// the kernel, by a storage node or by a run that failed after claiming it,
// presents none, and nothing else says how many it has.
func NamespacesOn(report nodeprobe.Report, address string) (count int, known bool) {
	for _, controller := range report.NVMeControllers {
		if controller.Address == address && controller.Held() {
			return 0, true
		}
	}
	for _, device := range report.Devices {
		if device.PCIAddress != address {
			continue
		}
		for _, reason := range inUseReasons {
			if device.RejectedFor(string(reason)) {
				return 0, true
			}
		}
		if device.Kind == string(blockdev.KindDisk) && device.Parent == "" {
			count++
		}
	}
	return count, count > 0
}
