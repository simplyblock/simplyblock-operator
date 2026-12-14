// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether a device may be handed to a storage cluster, and the reason for every
// device that may not.
//
// This is where the scan, the usage reading, and the content reading meet, and
// it is the only file that says no. The three of them separately answer what a
// device is, who is using it, and what it carries; a candidate is a device with
// all three answers attached and a list of the grounds on which it was refused.
//
// The reasons are a list rather than the first one found, because a disk that is
// mounted and also carries a partition table is refused on both grounds, and a
// reviewer told only about the partition table would reach for the flag that
// overrides it. That flag is the reason the reasons are named at all: a stale
// partition table is a condition an administrator can decide to ignore, and
// nothing else on the list is.
//
// A device already refused is not opened. The content reading is the one step
// that touches bytes, and a device something else is writing to is a device
// nothing here has any business reading.

package blockdev

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Reason is a ground on which a device was refused.
type Reason string

const (
	// ReasonNotAWholeDisk is a partition, a device-mapper node, a software-RAID
	// array, a loop device, or a RAM disk. A cluster is built out of whole
	// disks, and each of these is either a slice of one or not one at all.
	//
	// A logical block device run waives it for a partition, which the backend
	// takes through the kernel. A partition is therefore read like a disk when
	// nothing else refused it, so the waiver has its content to rest on.
	ReasonNotAWholeDisk Reason = "NotAWholeDisk"

	// ReasonFabricNamespace is an NVMe namespace reached over a fabric, which
	// on this product's hosts is a simplyblock volume that is attached to the
	// node. It looks exactly like an unclaimed local disk and it is the
	// opposite of one.
	ReasonFabricNamespace Reason = "FabricNamespace"

	// ReasonUnknownTransport is a whole disk on no bus the scan could name: a
	// virtual block device it does not recognize, or hardware behind a driver it
	// has not been taught. Either way nothing established where the device's
	// bytes come from, and a discovery run refuses what it cannot place.
	//
	// It is not a statement that the device is virtual. The head device of a multipath
	// namespace is virtual and is a disk in a slot in this machine, which is
	// why the transport and not the tree is what this rests on.
	ReasonUnknownTransport Reason = "UnknownTransport"

	// ReasonMounted is a device, or a partition of it, that carries a mounted
	// filesystem.
	ReasonMounted Reason = "Mounted"

	// ReasonSwapArea is a device, or a partition of it, that is active swap.
	ReasonSwapArea Reason = "SwapArea"

	// ReasonStacked is a device another device is built on: the device-mapper
	// node of a volume group that took it, an encrypted volume opened on it, a
	// multipath map over it. A software-RAID array is its own reason below.
	ReasonStacked Reason = "Stacked"

	// ReasonRAIDMember is a device a software-RAID array is built on. The
	// detail names the array and its level, because the array is the thing to
	// look at and who assembled it is the question: GKE builds a RAID-0 out of
	// a node pool's local SSDs when the pool attaches them as ephemeral
	// storage, so on such a node every disk is a member of md0 and none is
	// free, and a reader told only "held by md0" is left to work out what md0
	// is.
	ReasonRAIDMember Reason = "RAIDMember"

	// ReasonBusy is a device the kernel refused to hand over. The kernel gives
	// no reason, so the detail supplies one when a readable source found it:
	// the array or the device-mapper node that holds the device, the mount, or
	// the swap. A device refused on this ground alone is one to look at by
	// hand, and the detail says so.
	ReasonBusy Reason = "Busy"

	// ReasonHeldOpen is a device a running process holds open, or one of whose
	// partitions it does. The detail names the processes.
	//
	// It is the refusal the exclusive open cannot give: a process that opened
	// the device without excluding anyone leaves the kernel nothing to refuse.
	// SPDK opens a logical block device that way, so this is what keeps the
	// disk of a running storage node from reading as one a removed deployment
	// left (ContentSimplyblock), whoever runs that node.
	ReasonHeldOpen Reason = "HeldOpen"

	// ReasonUnreadable is a device whose usage or whose content could not be
	// established. It is not a device that was checked and found free, and the
	// difference is the whole reason this package exists.
	ReasonUnreadable Reason = "Unreadable"

	// ReasonRemovable is a device the kernel reports as removable: an optical
	// drive, a USB stick, a card reader. It is refused for what it is rather
	// than for what is currently in it, because backend storage that can be
	// taken out of the machine is storage the cluster loses without a fault to
	// diagnose, and an empty drive and a loaded one differ only in the size
	// they report.
	ReasonRemovable Reason = "Removable"

	// ReasonReadOnly is a device the kernel presents read-only, which a cluster
	// cannot write to.
	ReasonReadOnly Reason = "ReadOnly"

	// ReasonNoCapacity is a device reporting a size of zero: an unbacked loop
	// device, a card reader with no card in it.
	ReasonNoCapacity Reason = "NoCapacity"

	// ReasonPartitioned is a device carrying a partition table.
	//
	// It is the one reason an administrator can override, for the case where the
	// table is stale and the disk is meant to be handed over anyway, so it is
	// never folded into ReasonNotBlank: a caller allowing partitioned devices
	// needs to distinguish a disk whose only problem is its table from one that
	// also carries a filesystem.
	ReasonPartitioned Reason = "Partitioned"

	// ReasonNotBlank is a device carrying anything else: a filesystem, a RAID
	// superblock, or bytes matching no signature this package knows.
	// Candidate.Reading names what was found.
	ReasonNotBlank Reason = "NotBlank"

	// ReasonLVMPhysicalVolume is a device carrying an LVM physical-volume label
	// with no logical volume of it active. Nothing holds it and nothing is
	// mounted from it, so lsblk shows a bare disk while pvs lists it. A device
	// with an active logical volume is refused as ReasonStacked before its
	// bytes are read, and never reaches this reason.
	//
	// It is separate from ReasonNotBlank because the fix is different: the
	// label belongs to LVM, and pvremove, not wipefs on a filesystem, is what
	// hands the disk back.
	ReasonLVMPhysicalVolume Reason = "LVMPhysicalVolume"

	// ReasonForeignStorage is a device that belongs to another storage system:
	// a Ceph OSD (raw BlueStore, ceph-volume LVM, or a ceph-disk partition, so
	// also an ODF or Rook one), or a disk ESXi formatted for vSAN or as a VMFS
	// datastore. Candidate.Reading names which.
	//
	// It is separate from ReasonPartitioned and ReasonLVMPhysicalVolume because
	// the formats it covers look like a partition table or a physical volume,
	// and both of those reasons have a remedy that hands a disk over without
	// asking whose it was. The kernel lists the partitions of a vSAN disk or a
	// ceph-disk OSD, but nothing on a Linux host mounts or holds them, so the
	// table is the disk's only finding, and that is the stale table the
	// partition override accepts. This reason is never
	// accepted by an override: the disk is released in the system that owns
	// it, by removing the OSD or the vSAN disk group there, and then wiped.
	ReasonForeignStorage Reason = "ForeignStorage"
)

// Rejection is one ground with the evidence for it, so that an event or a log
// line can say what was found and not only that something was.
type Rejection struct {
	// Reason is the ground.
	Reason Reason

	// Detail is the finding in words: which mountpoint, which holder, which
	// signature at which offset.
	Detail string
}

// Candidate is one device with everything known about it, and the grounds on
// which it was refused.
type Candidate struct {
	Disk

	// Usage is what was found to be using the device.
	Usage Usage

	// Reading is what the device was found to carry. It is the zero Reading —
	// ContentUnknown — for a device that was refused before anything was
	// opened, which is deliberate: ContentUnknown authorizes nothing, so a
	// caller cannot mistake a device that was never read for an empty one.
	Reading Reading

	// Rejections is every ground the device was refused on, in the order they
	// were established, and is empty for a device that may be handed over.
	Rejections []Rejection

	// StablePath is the persistent /dev/disk name of this device, or empty when
	// udev published none. It is what a caller accepting the candidate records,
	// because Path is a position in this boot's enumeration order and names
	// another device after the next reboot. It is a by-path link only for a
	// device with no link that names the device itself. StableLinkSet documents
	// which link is chosen and why.
	//
	// It is on the candidate rather than on the embedded Disk because the two
	// come from different places: a Disk is what sysfs says, and is readable
	// from a captured tree, while these links exist only in a live /dev.
	StablePath string

	// Links is every /dev/disk link the device answers to, StablePath and its
	// by-path link included, or nil when udev published none. A filter entry
	// may name the device by any of them; only StablePath is recorded.
	Links []string
}

// Available reports whether the device may be handed to a storage cluster.
func (c Candidate) Available() bool { return len(c.Rejections) == 0 }

// RejectedFor reports whether reason is among the grounds.
func (c Candidate) RejectedFor(reason Reason) bool {
	return slices.ContainsFunc(c.Rejections, func(r Rejection) bool { return r.Reason == reason })
}

// OnlyRejectedFor reports whether the device was refused, and every ground it
// was refused on is among those given.
//
// This is how an override is applied. A caller that accepts a partitioned disk
// asks OnlyRejectedFor(ReasonPartitioned), and a disk that is also mounted
// answers false, so the override cannot widen into one that hands over a disk
// in use. It is false for a device with no rejections at all, because such a
// device needs no override.
func (c Candidate) OnlyRejectedFor(reasons ...Reason) bool {
	if c.Available() {
		return false
	}
	for _, rejection := range c.Rejections {
		if !slices.Contains(reasons, rejection.Reason) {
			return false
		}
	}
	return true
}

// Inspector collects the candidates of one host.
//
// The zero value works on a Linux host: it scans /sys, reads /proc, builds
// device paths under /dev, and reads content off the devices themselves. The
// fields are there to be replaced, which is how the package is tested and how a
// caller reading a host's tree from somewhere else points it at that tree.
type Inspector struct {
	// Config names the trees the scan and the usage reading are taken from.
	Config ScanConfig

	// Prober reads what each candidate device carries. A nil Prober is the
	// local one, reading devices on this host with the page cache bypassed.
	Prober *Prober

	// Exclusive asks the kernel whether it will hand a device over. A nil
	// Exclusive is OpenExclusive, the real question against the real kernel.
	Exclusive ExclusiveOpener

	// Openers answers which processes hold each device open. A nil Openers
	// reads the open files under Config's procfs (ReadOpeners).
	Openers ProcessReader
}

// Candidates reports every block device the host has, with the grounds on which
// each one was refused.
//
// Every device is returned, refused ones included. A discovery run has to be
// able to tell an administrator why the disk they expected is not on the list,
// and a filter that dropped it would leave them with nothing to read.
func (in Inspector) Candidates(ctx context.Context) ([]Candidate, error) {
	disks, err := Scan(in.Config)
	if err != nil {
		return nil, err
	}

	usage, err := ReadUsage(in.Config, disks, in.Exclusive, in.Openers)
	if err != nil {
		return nil, err
	}

	// The persistent names, read once for the whole host: every device's links
	// sit in the same two directories, so a reading per device would walk them
	// again for each disk.
	links, err := ReadStableLinks(in.Config)
	if err != nil {
		return nil, err
	}

	prober := in.Prober
	if prober == nil {
		prober = NewProber()
	}

	// The holders by name, so that a member can say what kind of device took
	// it: an array is reported as one, and the rest as a stack.
	byName := make(map[string]Disk, len(disks))
	for _, disk := range disks {
		byName[disk.Name] = disk
	}

	candidates := make([]Candidate, 0, len(disks))
	for _, disk := range disks {
		candidate := judge(ctx, prober, disk, usage[disk.Name], byName)
		candidate.StablePath = links.Preferred(disk.Path)
		candidate.Links = links.Links(disk.Path)
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// judge decides one device.
//
// The order is what makes it safe. Everything establishable without touching
// the device comes first, and the content reading runs only for a device that
// has survived all of it, so a mounted disk is never opened. Two structural
// findings do not stop the read. A partition table found in sysfs does not,
// because the override that accepts a stale table still wants to know what else
// is on the disk. Being a partition does not either, because a logical block
// device run may take one, and it needs the reading to know the partition is
// empty.
func judge(ctx context.Context, prober *Prober, disk Disk, usage Usage, byName map[string]Disk) Candidate {
	c := Candidate{Disk: disk, Usage: usage}

	if disk.Kind != KindDisk {
		c.reject(ReasonNotAWholeDisk, fmt.Sprintf("the device is a %s", disk.Kind))
	}
	if disk.Transport == TransportNVMeFabric {
		c.reject(ReasonFabricNamespace,
			"the namespace is reached over a fabric, so its bytes belong to whatever exported it")
	} else if (disk.Kind == KindDisk || disk.Kind == KindPartition) && disk.Transport == TransportUnknown {
		c.reject(ReasonUnknownTransport, "the device sits on no bus this scan could name")
	}
	if disk.SizeBytes == 0 {
		c.reject(ReasonNoCapacity, "the device reports a size of zero")
	}
	if disk.Removable {
		c.reject(ReasonRemovable,
			"the kernel reports the device as removable, so it can leave the machine")
	}
	if disk.ReadOnly {
		c.reject(ReasonReadOnly, "the kernel presents the device read-only")
	}
	if len(usage.Mountpoints) > 0 {
		c.reject(ReasonMounted, fmt.Sprintf("mounted at %v", usage.Mountpoints))
	}
	if usage.Swap {
		c.reject(ReasonSwapArea, "the device is an active swap area")
	}
	arrays, stacked := splitHolders(usage.Holders, byName)
	for _, array := range arrays {
		c.reject(ReasonRAIDMember, "a member of the MD RAID array "+describeArray(array))
	}
	if len(stacked) > 0 {
		c.reject(ReasonStacked, fmt.Sprintf("held by %v", stacked))
	}
	if usage.Busy {
		c.reject(ReasonBusy, busyDetail(usage))
	}
	if usage.ProbeErr != nil {
		c.reject(ReasonUnreadable, fmt.Sprintf("the kernel could not be asked: %v", usage.ProbeErr))
	}
	if len(usage.OpenBy) > 0 {
		c.reject(ReasonHeldOpen, heldOpenDetail(usage.OpenBy))
	}
	if usage.OpenersErr != nil {
		c.reject(ReasonUnreadable,
			fmt.Sprintf("which processes hold it open could not be read: %v", usage.OpenersErr))
	}
	if len(disk.Partitions) > 0 {
		c.reject(ReasonPartitioned, fmt.Sprintf("the device carries the partitions %v", disk.Partitions))
	}

	// Everything above was established without opening anything. A device
	// already refused on any of those grounds is one this must not read.
	if c.refusedBeyondReading(disk.Kind) {
		return c
	}

	reading, err := prober.Read(ctx, disk.Device)
	if err != nil {
		c.reject(ReasonUnreadable, fmt.Sprintf("the device could not be read: %v", err))
		return c
	}
	c.Reading = reading

	if foreignStorage(reading.Type) {
		// Before the partition table and the physical-volume label, both of
		// which these formats look like and both of which have a remedy that
		// does not ask whose the disk was.
		c.reject(ReasonForeignStorage, reading.Detail)
		return c
	}

	switch reading.Content {
	case ContentBlank:
	case ContentForeign:
		if reading.Type == "gpt" || reading.Type == "dos" {
			// A partition table found in the bytes and no partition children in
			// sysfs is a table the kernel has not acted on, which is exactly
			// the stale table the override exists for.
			if !c.RejectedFor(ReasonPartitioned) {
				c.reject(ReasonPartitioned, reading.Detail)
			}
			break
		}
		c.reject(ReasonNotBlank, reading.Detail)
	case ContentStackLayer:
		// An LVM label is the only stack layer the signatures name today. One
		// added later is refused as NotBlank until it is given its own reason,
		// rather than being reported as LVM.
		if reading.Type == "LVM2_member" {
			c.reject(ReasonLVMPhysicalVolume, reading.Detail)
			break
		}
		c.reject(ReasonNotBlank, reading.Detail)
	case ContentFilesystem:
		c.reject(ReasonNotBlank, reading.Detail)
	case ContentReleased:
		// Not a rejection. The signature was erased where the format keeps it,
		// which is what wipefs does and what an administrator runs it for, so
		// the device was handed over on purpose. The reading carries which
		// format it was and where the name went, so a caller taking it can say
		// what it is taking.
		//
		// It is written out rather than left to fall through, for the reason
		// below: a content this package adds later must not become available by
		// default the way this one would have.
	case ContentSimplyblock:
		// Not a rejection. For an NVMe device the reading is what says so: a
		// device a storage node is driving is bound to a userspace driver,
		// which takes the block device away, so a device whose superblock can
		// be read here is one no node currently holds.
		//
		// For a logical block device the reading says no such thing. SPDK
		// opens one without O_EXCL (bdev_aio, bdev_uring), so the device of a
		// running node passes the busy check and reads as simplyblock's like
		// one a removed deployment left. What tells the two apart is that the
		// running node holds the device open, which is refused above as
		// ReasonHeldOpen before the device is read.
		//
		// What is left on it is taken to be a previous deployment's,
		// and the reading carries that to the caller, which decides whether to
		// take it back.
		//
		// It is written out rather than left to fall through the switch, because
		// a content this package adds later must not become available by
		// default the way this one would have.
	case ContentUnknown:
		// Read never returns it, and a reading that carries it anyway is one
		// nothing established. Refusing is the only safe reading of that.
		c.reject(ReasonUnreadable, "the reading came back unpopulated")
	}
	return c
}

// splitHolders sorts a device's holders into the software-RAID arrays among
// them and everything else, so that each gets the reason that names it. A
// holder the scan did not list is reported as a stack, which is what it is:
// something is built on the device, and nothing more is known about it.
func splitHolders(holders []string, byName map[string]Disk) (arrays []Disk, stacked []string) {
	for _, name := range holders {
		if holder, ok := byName[name]; ok && holder.Kind == KindMDRaid {
			arrays = append(arrays, holder)
			continue
		}
		stacked = append(stacked, name)
	}
	return arrays, stacked
}

// describeArray names an array with its level, when the md driver reported
// one: "md0 (raid0)," or "md0" for an array whose level could not be read.
func describeArray(array Disk) string {
	if array.RAIDLevel == "" {
		return array.Name
	}
	return fmt.Sprintf("%s (%s)", array.Name, array.RAIDLevel)
}

// busyDetail explains the kernel's refusal by whatever readable source already
// accounts for it. The kernel itself gives no reason, and a detail that said so
// beside a holder the reading found would send the reader looking for a reason
// that is already on the list.
func busyDetail(usage Usage) string {
	const refused = "the kernel refused an exclusive open"
	switch {
	case len(usage.Holders) > 0:
		return fmt.Sprintf("%s: %s holds it", refused, strings.Join(usage.Holders, " and "))
	case len(usage.Mountpoints) > 0:
		return refused + ": it is mounted"
	case usage.Swap:
		return refused + ": it is an active swap area"
	}
	return refused + ", and gives no reason"
}

// heldOpenDetailLimit is how many processes a HeldOpen detail names before it
// counts the rest: a device that many processes hold is one to look at by
// hand, and the first few say what kind of thing holds it.
const heldOpenDetailLimit = 3

// heldOpenDetail names the processes holding a device open.
func heldOpenDetail(openers []Process) string {
	named := make([]string, 0, heldOpenDetailLimit)
	for _, opener := range openers[:min(len(openers), heldOpenDetailLimit)] {
		named = append(named, opener.String())
	}
	detail := "held open by " + strings.Join(named, ", ")
	if rest := len(openers) - len(named); rest > 0 {
		detail += fmt.Sprintf(" and %d more", rest)
	}
	return detail
}

// reject records a ground.
func (c *Candidate) reject(reason Reason, detail string) {
	c.Rejections = append(c.Rejections, Rejection{Reason: reason, Detail: detail})
}

// refusedBeyondReading reports whether the device was refused on a ground that
// rules out reading its bytes: anything other than carrying a partition table,
// or, for a partition, being one. It is the test for whether the content
// reading still runs.
func (c Candidate) refusedBeyondReading(kind Kind) bool {
	for _, rejection := range c.Rejections {
		switch {
		case rejection.Reason == ReasonPartitioned:
		case rejection.Reason == ReasonNotAWholeDisk && kind == KindPartition:
		default:
			return true
		}
	}
	return false
}
