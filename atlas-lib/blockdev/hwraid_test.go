// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the scan reports about the RAID controller in front of a SCSI disk.
//
// The host below carries one disk behind each driver the detection asks, in
// both of the shapes that driver distinguishes, so that a rule that reads the
// wrong attribute or the wrong channel fails on a named disk. The attribute
// values are the ones the drivers write, taken from the kernel source: hpsa's
// raid_level_show, smartpqi's pqi_raid_level_show, aacraid's
// aac_show_raid_level, mpt3sas's RAID_CHANNEL and raid_class registration, and
// megaraid_sas's MEGASAS_IS_LOGICAL.

package blockdev

import "testing"

// scsiDisk adds a SCSI disk at H:C:T:L behind the host directory hostDir, whose
// SCSI host is named hostName and driven by driver. via is the path between the
// host and the target, such as a SAS port and end device, and is empty for a
// target directly below the host. It returns the directory of the SCSI device,
// which is where a driver's per-device attributes live.
func (t2 tree) scsiDisk(name, devNo, hostDir, hostName, via, driver, hctl string) string {
	host := hostDir + "/" + hostName
	t2.files[host+"/scsi_host/"+hostName+"/proc_name"] = driver
	target := host + via + "/target" + hctl[:len(hctl)-2]
	device := target + "/" + hctl
	block := device + "/block/" + name
	t2.blockAttrs(block, devNo, 1953525168, false, false, false)
	t2.links["class/block/"+name] = "../../" + block
	t2.links[block+"/device"] = "../.."
	return device
}

// raidControllerHost is a worker with a disk behind each RAID driver the
// detection asks.
func raidControllerHost() tree {
	const (
		hpsa      = "devices/pci0000:00/0000:3b:00.0"
		smartpqi  = "devices/pci0000:00/0000:3c:00.0"
		aacraid   = "devices/pci0000:00/0000:3d:00.0"
		mpt3sas   = "devices/pci0000:00/0000:3e:00.0"
		megaraid  = "devices/pci0000:00/0000:3f:00.0"
		unknown   = "devices/pci0000:00/0000:40:00.0"
		ahci      = "devices/pci0000:00/0000:00:17.0/ata1"
		freeNVMe  = "devices/pci0000:00/0000:5e:00.0/nvme/nvme0/nvme0n1"
		sasDevice = "/port-3:0/end_device-3:0"
	)
	t2 := tree{files: map[string]string{}, links: map[string]string{}}

	// HPE Smart Array: a logical drive.
	dev := t2.scsiDisk("sda", "8:0", hpsa, "host0", "", "hpsa", "0:1:0:0")
	t2.files[dev+"/raid_level"] = "RAID 5"
	t2.files[dev+"/vendor"] = "HP      "
	t2.files[dev+"/model"] = "LOGICAL VOLUME  "

	// Microchip SmartRAID: a logical drive and a physical disk beside it.
	dev = t2.scsiDisk("sdb", "8:16", smartpqi, "host1", "", "smartpqi", "1:1:0:0")
	t2.files[dev+"/raid_level"] = "RAID-1(1+0)"
	dev = t2.scsiDisk("sdc", "8:32", smartpqi, "host1", "", "smartpqi", "1:0:1:0")
	t2.files[dev+"/raid_level"] = "N/A"

	// Adaptec: a container and a JBOD disk.
	dev = t2.scsiDisk("sdd", "8:48", aacraid, "host2", "", "aacraid", "2:0:0:0")
	t2.files[dev+"/level"] = "RAID5"
	dev = t2.scsiDisk("sde", "8:64", aacraid, "host2", "", "aacraid", "2:1:1:0")
	t2.files[dev+"/level"] = "JBOD"

	// An LSI SAS3008 in IR mode: a volume on the RAID channel, registered with
	// the raid_devices class, and a physical disk behind a SAS port.
	dev = t2.scsiDisk("sdf", "8:80", mpt3sas, "host3", "", "mpt3sas", "3:1:0:0")
	t2.files[dev+"/raid_devices/3:1:0:0/level"] = "raid1"
	t2.scsiDisk("sdg", "8:96", mpt3sas, "host3", sasDevice, "mpt3sas", "3:0:4:0")
	// An NVMe drive behind the same tri-mode controller, which mpt3sas puts on
	// the channel after its RAID channel: above it, and still not a volume.
	t2.scsiDisk("sdm", "8:192", mpt3sas, "host3", "", "mpt3sas", "3:2:0:0")

	// A MegaRAID controller: a logical drive on channel 2 and a JBOD disk on
	// channel 0, the two shapes QEMU's megasas device presents.
	t2.scsiDisk("sdh", "8:112", megaraid, "host4", "", "megaraid_sas", "4:2:0:0")
	t2.scsiDisk("sdi", "8:128", megaraid, "host4", "", "megaraid_sas", "4:0:3:0")

	// A driver this scan does not ask: one disk named as a controller's
	// volume, and one HP-branded physical disk, whose vendor alone says
	// nothing.
	dev = t2.scsiDisk("sdj", "8:144", unknown, "host5", "", "mpi3mr", "5:1:0:0")
	t2.files[dev+"/vendor"] = "DELL    "
	t2.files[dev+"/model"] = "PERC H755 Front "
	dev = t2.scsiDisk("sdk", "8:160", unknown, "host5", "", "mpi3mr", "5:0:2:0")
	t2.files[dev+"/vendor"] = "HP      "
	t2.files[dev+"/model"] = "EG0900FBVFQ     "

	// A SATA disk behind AHCI, and an NVMe namespace behind no SCSI host.
	t2.scsiDisk("sdl", "8:176", ahci, "host6", "", "ahci", "6:0:0:0")
	t2.blockAttrs(freeNVMe, "259:0", 6251233968, false, false, false)
	t2.links["class/block/nvme0n1"] = "../../" + freeNVMe
	t2.links[freeNVMe+"/device"] = ".."

	return t2
}

func TestScanReportsWhatARAIDControllerSaysAboutEachDisk(t *testing.T) {
	root := raidControllerHost().write(t)

	disks, err := Scan(ScanConfig{SysfsRoot: root})
	if err != nil {
		t.Fatalf("scan the block devices: %v", err)
	}

	for _, tc := range []struct {
		name    string
		driver  string
		finding HardwareRAIDFinding
		level   string
	}{
		{"sda", "hpsa", HardwareRAIDVolume, "RAID 5"},
		{"sdb", "smartpqi", HardwareRAIDVolume, "RAID-1(1+0)"},
		{"sdc", "smartpqi", HardwareRAIDPassthrough, ""},
		{"sdd", "aacraid", HardwareRAIDVolume, "RAID5"},
		{"sde", "aacraid", HardwareRAIDPassthrough, ""},
		{"sdf", "mpt3sas", HardwareRAIDVolume, "raid1"},
		{"sdg", "mpt3sas", HardwareRAIDPassthrough, ""},
		{"sdm", "mpt3sas", HardwareRAIDPassthrough, ""},
		{"sdh", "megaraid_sas", HardwareRAIDVolume, ""},
		{"sdi", "megaraid_sas", HardwareRAIDPassthrough, ""},
		{"sdj", "mpi3mr", HardwareRAIDSuspectedVolume, ""},
		{"sdk", "mpi3mr", HardwareRAIDNone, ""},
		{"sdl", "ahci", HardwareRAIDNone, ""},
		{"nvme0n1", "", HardwareRAIDNone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scanned(t, disks, tc.name)
			if got.HostDriver != tc.driver {
				t.Errorf("read the host driver %q, want %q", got.HostDriver, tc.driver)
			}
			if got.HardwareRAID.Finding != tc.finding {
				t.Errorf("read the finding %q, want %q (evidence %q)",
					got.HardwareRAID.Finding, tc.finding, got.HardwareRAID.Evidence)
			}
			if got.HardwareRAID.Level != tc.level {
				t.Errorf("read the level %q, want %q", got.HardwareRAID.Level, tc.level)
			}
			if tc.finding != HardwareRAIDNone && got.HardwareRAID.Evidence == "" {
				t.Error("reported a finding with no evidence for it")
			}
		})
	}
}

// Regression: review of #1363. A hypervisor names its guest disks "Virtual
// disk" (VMware, behind vmw_pvscsi) and "Virtual Disk" (Hyper-V and Azure,
// behind storvsc). Neither driver is one the scan asks, so the model string
// decided, and every disk of a VMware or Hyper-V worker read as a suspected
// RAID volume. Broadcom's own "Virtual Disk" volumes sit behind megaraid_sas,
// whose channel already says what they are.
func TestScanReportsNoRAIDForAHypervisorsVirtualDisk(t *testing.T) {
	const (
		pvscsi  = "devices/pci0000:00/0000:03:00.0"
		storvsc = "devices/LNXSYSTM:00/LNXSYBUS:00/ACPI0004:00/VMBUS:00/f8b3781b-1e82-4818-a1c3-63d806ec15bb"
	)
	t2 := tree{files: map[string]string{}, links: map[string]string{}}
	dev := t2.scsiDisk("sda", "8:0", pvscsi, "host0", "", "vmw_pvscsi", "0:0:0:0")
	t2.files[dev+"/vendor"] = "VMware  "
	t2.files[dev+"/model"] = "Virtual disk    "
	dev = t2.scsiDisk("sdb", "8:16", storvsc, "host1", "", "storvsc", "1:0:0:0")
	t2.files[dev+"/vendor"] = "Msft    "
	t2.files[dev+"/model"] = "Virtual Disk    "
	root := t2.write(t)

	disks, err := Scan(ScanConfig{SysfsRoot: root})
	if err != nil {
		t.Fatalf("scan the block devices: %v", err)
	}
	for _, name := range []string{"sda", "sdb"} {
		got := scanned(t, disks, name)
		if got.HardwareRAID.Finding != HardwareRAIDNone {
			t.Errorf("%s behind %s: read the finding %q, want none (evidence %q)",
				name, got.HostDriver, got.HardwareRAID.Finding, got.HardwareRAID.Evidence)
		}
	}
}

// Regression: review of #1363. A partition has no device link of its own, so
// the scan read the host driver for it and then stopped before asking the
// controller anything: a partition of a RAID volume, which a logical block
// device deployment can take, read as on no volume at all. It carries the
// finding of the disk it is on.
func TestAPartitionCarriesTheRAIDFindingOfItsDisk(t *testing.T) {
	h := raidControllerHost()
	for _, p := range []struct{ disk, device, part, devNo string }{
		{"sda", "devices/pci0000:00/0000:3b:00.0/host0/target0:1:0/0:1:0:0", "sda1", "8:1"},
		{"sdc", "devices/pci0000:00/0000:3c:00.0/host1/target1:0:1/1:0:1:0", "sdc1", "8:33"},
	} {
		block := p.device + "/block/" + p.disk + "/" + p.part
		h.blockAttrs(block, p.devNo, 1953523120, false, false, false)
		h.files[block+"/partition"] = "1"
		h.links["class/block/"+p.part] = "../../" + block
	}
	root := h.write(t)

	disks, err := Scan(ScanConfig{SysfsRoot: root})
	if err != nil {
		t.Fatalf("scan the block devices: %v", err)
	}
	for part, want := range map[string]HardwareRAIDFinding{
		"sda1": HardwareRAIDVolume,
		"sdc1": HardwareRAIDPassthrough,
	} {
		got := scanned(t, disks, part)
		if got.Kind != KindPartition {
			t.Fatalf("%s: read the kind %q, want a partition", part, got.Kind)
		}
		if got.HardwareRAID.Finding != want {
			t.Errorf("%s: read the finding %q, want %q (evidence %q)",
				part, got.HardwareRAID.Finding, want, got.HardwareRAID.Evidence)
		}
	}
}

// The scan reports a RAID volume and refuses nothing over it: whether a volume
// may back a cluster is a decision for the candidacy rules, and none of them
// has been made yet.
func TestCandidatesDoNotRefuseAHardwareRAIDVolume(t *testing.T) {
	h := raidControllerHost()
	h.files["self/mountinfo"] = ""
	h.files["swaps"] = ""
	root := h.write(t)

	in := Inspector{
		Config: ScanConfig{SysfsRoot: root, ProcRoot: root},
		Prober: NewProberWithOpener(contentOpener(map[string]sparse{
			"sda": blank(1953525168 * 512),
		}), WithRegionSize(MinRegionSize)),
		Exclusive: free,
		Openers:   heldByNobody,
	}
	cands, err := in.Candidates(t.Context())
	if err != nil {
		t.Fatalf("collect the candidates: %v", err)
	}

	volume := found(t, cands, "sda")
	if volume.HardwareRAID.Finding != HardwareRAIDVolume {
		t.Fatalf("the candidate lost the scan's finding: %+v", volume.HardwareRAID)
	}
	if !volume.Available() {
		t.Errorf("refused a blank RAID volume: %v", volume.Rejections)
	}
}
