// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The finding a draft raises for a device it names by its slot.
//
// A logical block device with no link but /dev/disk/by-path is recorded by that
// link (see DeviceClass.Address), which is the best name such a device has and
// a weaker one than the others: it names the slot, so a disk replaced in that
// slot is taken as the one recorded. The draft is still the right one to write,
// and the finding is how the reviewer learns what it rests on. It lives beside
// the other findings' code rather than in the rules, because nothing is refused.

package discovery

import (
	"fmt"
	"path/filepath"
	"strings"
)

// findSlotNames raises one DeviceNamedBySlot finding per worker that has a
// drafted device named by its by-path link.
func (p *Plan) findSlotNames() {
	for _, worker := range p.Workers {
		if worker.Class != ClassBlock {
			continue
		}
		var named []string
		for _, device := range worker.Devices {
			if isSlotLink(device.StablePath) {
				named = append(named, fmt.Sprintf("%s (%s)", device.Name, device.StablePath))
			}
		}
		if len(named) == 0 {
			continue
		}
		p.Findings = append(p.Findings, Finding{Reason: DeviceNamedBySlot, Message: fmt.Sprintf(
			"on worker %s, %s %s recorded by %s by-path link, which names the slot and not the "+
				"disk: a disk replaced in that slot is taken as the one recorded. Give the %s a "+
				"serial in the machine's definition, which udev publishes as a by-id link, and "+
				"run discovery again",
			worker.Name, strings.Join(named, ", "), plural(len(named), "is", "are"),
			plural(len(named), "its", "their"), plural(len(named), "disk", "disks"))})
	}
}

// isSlotLink reports whether a persistent name is a /dev/disk/by-path link.
func isSlotLink(path string) bool {
	return filepath.Base(filepath.Dir(path)) == "by-path"
}
