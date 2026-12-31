// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether a SCSI disk is a volume a hardware RAID controller assembled, or a
// physical disk the controller passes through as itself.
//
// The question belongs to the scan rather than to candidacy: it is what the
// device is, read from sysfs alone, and a captured tree answers it as well as a
// live host. The scan reports it and refuses nothing over it, so that a caller
// can decide what a RAID volume is worth before any rule does.
//
// No attribute common to every driver says it. Each RAID driver states it in
// its own way: hpsa and smartpqi write a raid_level attribute, aacraid a level
// attribute, mpt3sas registers its volumes with the kernel's raid_devices class
// and puts them on their own SCSI channel, and megaraid_sas puts its logical
// drives on channels 2 and above. A driver this file does not know leaves only
// the identity strings, which a controller fills with its own name for a
// volume, and a match there is reported as a suspicion and not as a finding.

package blockdev

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/simplyblock/atlas/internal/sysfs"
)

// HardwareRAIDFinding is what the scan established about a disk and the RAID
// controller in front of it.
type HardwareRAIDFinding string

const (
	// HardwareRAIDNone is a disk no RAID controller's driver said anything
	// about: an NVMe namespace, a disk behind AHCI, an HBA whose driver
	// cannot assemble volumes.
	HardwareRAIDNone HardwareRAIDFinding = ""

	// HardwareRAIDPassthrough is a physical disk that a RAID-capable
	// controller's driver reports as presented directly: a JBOD, a system
	// physical drive, or a disk behind a controller in HBA mode.
	HardwareRAIDPassthrough HardwareRAIDFinding = "Passthrough"

	// HardwareRAIDVolume is a logical volume that the controller's driver
	// reports it assembled. The host sees one disk and none of the physical
	// disks under it.
	HardwareRAIDVolume HardwareRAIDFinding = "Volume"

	// HardwareRAIDSuspectedVolume is a disk whose identity strings name a
	// RAID controller's volume, behind a driver this scan cannot ask.
	HardwareRAIDSuspectedVolume HardwareRAIDFinding = "SuspectedVolume"
)

// HardwareRAID is what the scan read about a disk's RAID controller.
type HardwareRAID struct {
	// Finding is what was established.
	Finding HardwareRAIDFinding

	// Level is the RAID level in the driver's own spelling, such as "RAID 5"
	// from hpsa, "RAID-1(1+0)" from smartpqi, or "raid1" from mpt3sas. It is
	// empty when the driver does not report one, which megaraid_sas never
	// does.
	Level string

	// Evidence says in words what the finding rests on, so that a report can
	// show which attribute or which rule produced it.
	Evidence string
}

// The SCSI channels the drivers put their volumes on, from the kernel source.
// mpt3sas puts volumes on RAID_CHANNEL and nothing else there, and NVMe
// devices on the channel after it. megaraid_sas puts physical drives on the
// channels below MEGASAS_MAX_PD_CHANNELS and logical drives on every channel
// from there up.
const (
	mpt3sasRAIDChannel     = 1
	megaraidFirstLDChannel = 2
)

// physicalDiskRAIDLevel is what hpsa and smartpqi write into raid_level for a
// device that is not a logical drive.
const physicalDiskRAIDLevel = "N/A"

// volumeModels are fragments of the model string a RAID controller writes into
// a volume's INQUIRY data, compared without regard to case. They name the
// controller or the volume, which no physical disk's model does: "LOGICAL
// VOLUME" from HPE Smart Array, "PERC" from Dell, "MegaRAID" from Broadcom's
// own firmware, "ServeRAID" from IBM and Lenovo.
//
// Broadcom's firmware also names its volumes "Virtual Disk" and the fragment is
// still left out: VMware and Hyper-V name every guest disk the same way, and
// Broadcom's volumes sit behind megaraid_sas, whose channel decides before the
// model is read.
//
// A vendor string is deliberately not among the evidence. HPE and Dell sell
// physical disks under their own vendor string, so a disk reporting HP is as
// likely to be a passed-through drive as a volume.
var volumeModels = []string{"logical volume", "perc ", "megaraid", "serveraid"}

// hostDriverOf reads the driver of the SCSI host a resolved device path passes
// through, or returns "" for a path through no SCSI host.
//
// The driver names itself in the proc_name of the host's scsi_host class
// entry, which sits in the host's own directory. The nearest host segment to
// the device is the one read, because a device behind a USB or a SAS bridge
// can pass through more than one directory a SCSI host is named for.
func hostDriverOf(resolved string) string {
	clean := filepath.Clean(resolved)
	tail := deviceSegments(clean)
	segments := strings.Split(clean, string(filepath.Separator))
	above := len(segments) - len(tail)
	for i := len(segments) - 1; i >= above; i-- {
		if !numbered(segments[i], "host") {
			continue
		}
		hostDir := string(filepath.Separator) + filepath.Join(segments[:i+1]...)
		return strings.TrimSpace(sysfs.String(hostDir, "scsi_host", segments[i], "proc_name"))
	}
	return ""
}

// hardwareRAIDOf decides what the controller in front of a SCSI device says
// about it. device is the resolved SCSI device directory, whose name is the
// device's H:C:T:L address.
func hardwareRAIDOf(driver, device, model string) HardwareRAID {
	switch driver {
	case "hpsa", "smartpqi":
		return fromRAIDLevelAttr(driver, device)
	case "aacraid":
		return fromAACRAIDLevel(device)
	case "mpt3sas", "mpt2sas":
		return fromMPT3SAS(driver, device)
	case "megaraid_sas":
		return fromChannel(driver, device, megaraidFirstLDChannel)
	case "":
		return HardwareRAID{}
	}
	return fromIdentity(driver, model)
}

// fromRAIDLevelAttr reads raid_level, which hpsa and smartpqi write for every
// device: N/A for a physical disk, and the volume's level for a logical drive.
func fromRAIDLevelAttr(driver, device string) HardwareRAID {
	level, err := sysfs.ReadAttr(device, "raid_level")
	if err != nil || level == "" {
		return HardwareRAID{}
	}
	if level == physicalDiskRAIDLevel {
		return HardwareRAID{
			Finding:  HardwareRAIDPassthrough,
			Evidence: driver + " reports raid_level N/A, a physical disk",
		}
	}
	return HardwareRAID{
		Finding:  HardwareRAIDVolume,
		Level:    level,
		Evidence: fmt.Sprintf("%s reports raid_level %q, a logical drive", driver, level),
	}
}

// fromAACRAIDLevel reads aacraid's level attribute: the container type for a
// container, JBOD for a disk passed through, and nothing for a disk on the
// physical channel that is neither.
func fromAACRAIDLevel(device string) HardwareRAID {
	level, err := sysfs.ReadAttr(device, "level")
	switch {
	case err != nil, level == "", level == "Hidden":
		return HardwareRAID{}
	case level == "JBOD":
		return HardwareRAID{
			Finding:  HardwareRAIDPassthrough,
			Evidence: "aacraid reports level JBOD, a physical disk",
		}
	}
	return HardwareRAID{
		Finding:  HardwareRAIDVolume,
		Level:    level,
		Evidence: fmt.Sprintf("aacraid reports level %q, a container", level),
	}
}

// fromMPT3SAS reads the channel, which mpt3sas reserves for volumes, and takes
// the level from the raid_devices class entry the driver registers for each of
// them. Firmware in IT mode has no volumes, so every device behind it is a
// passed-through disk.
func fromMPT3SAS(driver, device string) HardwareRAID {
	channel, ok := channelOf(device)
	switch {
	case !ok:
		return HardwareRAID{}
	case channel != mpt3sasRAIDChannel:
		return HardwareRAID{
			Finding:  HardwareRAIDPassthrough,
			Evidence: fmt.Sprintf("%s puts the device on channel %d, a physical disk's", driver, channel),
		}
	}
	return HardwareRAID{
		Finding:  HardwareRAIDVolume,
		Level:    strings.TrimSpace(sysfs.String(device, "raid_devices", filepath.Base(device), "level")),
		Evidence: fmt.Sprintf("%s puts the device on channel %d, its RAID channel", driver, channel),
	}
}

// fromChannel reads the SCSI channel from the device's H:C:T:L name and calls
// every channel from firstVolume up a volume's.
func fromChannel(driver, device string, firstVolume int) HardwareRAID {
	channel, ok := channelOf(device)
	if !ok {
		return HardwareRAID{}
	}
	if channel >= firstVolume {
		return HardwareRAID{
			Finding:  HardwareRAIDVolume,
			Evidence: fmt.Sprintf("%s puts the device on channel %d, a logical drive's", driver, channel),
		}
	}
	return HardwareRAID{
		Finding:  HardwareRAIDPassthrough,
		Evidence: fmt.Sprintf("%s puts the device on channel %d, a physical disk's", driver, channel),
	}
}

// channelOf parses the channel out of a SCSI device directory named H:C:T:L.
func channelOf(device string) (int, bool) {
	parts := strings.Split(filepath.Base(device), ":")
	if len(parts) != 4 {
		return 0, false
	}
	channel, err := strconv.Atoi(parts[1])
	return channel, err == nil
}

// fromIdentity is the fallback for a driver none of the rules above ask: a
// volume is suspected when its model names a controller's volume.
func fromIdentity(driver, model string) HardwareRAID {
	lower := strings.ToLower(model) + " "
	for _, fragment := range volumeModels {
		if strings.Contains(lower, fragment) {
			return HardwareRAID{
				Finding:  HardwareRAIDSuspectedVolume,
				Evidence: fmt.Sprintf("the model %q names a RAID controller's volume, behind %s", model, driver),
			}
		}
	}
	return HardwareRAID{}
}
