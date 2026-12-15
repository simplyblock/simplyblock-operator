// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The two rule seams: which devices may reach a draft, and which workers take
// part.
//
// A rule refuses with a reason rather than returning a boolean, because every
// refusal here is something an administrator may disagree with. The disk they
// expected is missing from the draft, and the run has to be able to say it was
// the size range, or the deny list, or that the kernel would not hand it over.
//
// The rules are separate from the probe's own rejections and sit after them. A
// probe decides whether a device is free at all, which is a fact about the
// machine; a rule decides whether a free device is one this deployment wants,
// which is the run's own configuration.

package discovery

import (
	"fmt"
	"slices"
	"strings"

	"github.com/simplyblock/atlas/blockdev"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

// DeviceRule decides whether one reported device may go into a draft.
//
// It is given the whole report as well as the device, because a rule may need
// to know something about the machine the device is in: today none does, and
// the first one that needs the worker's other disks or its NUMA layout should
// not have to change the interface to get them.
type DeviceRule interface {
	// Name identifies the rule in a refusal, so a reader knows which rule
	// declined a device.
	Name() string

	// Admit reports whether the device may be used, and why not when it may
	// not. The reason is a sentence fragment completing a declined-because
	// sentence.
	Admit(report nodeprobe.Report, device nodeprobe.Device) (bool, string)
}

// PreFilter marks a device rule that decides whether a device was ever a
// candidate. Refusing a loopback device for not being a whole disk is true and
// says nothing about why a run found no storage; refusing a disk because
// something else is using it is the answer.
//
// It is an optional interface rather than a method on DeviceRule because a rule
// that does not say is the common case and should not have to.
type PreFilter interface {
	PreFilter() bool
}

// WorkerRule decides whether a worker takes part in the deployment.
type WorkerRule interface {
	Name() string

	// Admit is given the worker's report and the devices that survived the
	// device rules, because whether a worker is worth including is mostly a
	// question about what is left of it.
	Admit(report nodeprobe.Report, admitted []nodeprobe.Device) (bool, string)
}

// Refusal is one rule declining one thing, kept so that the run can report it.
type Refusal struct {
	// Worker is the node the refusal is about.
	Worker string

	// Device is the device declined, empty when a whole worker was.
	Device string

	// Rule is the rule that declined it, and Reason is why.
	Rule   string
	Reason string

	// PreFilter says the rule answers whether the thing was ever a candidate,
	// rather than why a candidate was not taken. A machine presents dozens of
	// loopback and network block devices and one disk somebody cares about, and
	// a report that treats the two alike buries the second under the first.
	PreFilter bool
}

// String renders a refusal for an event or a status message.
func (r Refusal) String() string {
	if r.Device == "" {
		return fmt.Sprintf("%s: declined by %s because %s", r.Worker, r.Rule, r.Reason)
	}
	return fmt.Sprintf("%s/%s: declined by %s because %s", r.Worker, r.Device, r.Rule, r.Reason)
}

// DeviceClass is which of the two classes of backend storage a run is scanning.
//
// A cluster is built out of one class, so this selects rather than filters: a
// run scans NVMe or it scans logical block devices, and the draft it writes
// names devices in that class's own vocabulary.
type DeviceClass string

const (
	// ClassNVMe names devices by PCI address, which is what a NodeGroup's NVMe
	// device selection carries.
	ClassNVMe DeviceClass = "nvme"

	// ClassBlock names devices by path, which is what a NodeGroup's block
	// selection carries.
	ClassBlock DeviceClass = "block"
)

// ClassOf reads which class a run is scanning. Absent, or a run that does not
// ask for block devices, is NVMe: that is what every deployment before the
// logical block-device class existed was built out of, so it is what a run that
// says nothing keeps reporting.
func ClassOf(run *simplyblockv1alpha2.DiscoverSpec) DeviceClass {
	if run != nil && run.EnableLogicalBlockDevices != nil && *run.EnableLogicalBlockDevices {
		return ClassBlock
	}
	return ClassNVMe
}

// Address is how the draft names a device of this class: its PCI address for
// NVMe, and for a logical block device the persistent name udev published for
// it. It is empty when the device cannot be named in the class at all, which is
// what AdmitClass refuses on.
//
// The persistent name rather than the kernel path, because a draft is written
// once and read back on every configure the deployment performs, the first of
// them possibly after a reboot. The kernel path states a position in one boot's
// enumeration order: on the lab worker this was developed against the disk the
// kernel calls sdb is the one the hypervisor calls drive-scsi0, and sda is
// drive-scsi2, so a machine that probes its controllers in another order hands
// each name to another disk. Both names exist and both resolve, so a deployment
// naming the first would be handed a different disk and nothing would say so.
//
// A device with no link but its slot's is named by its by-path link (see
// nodeprobe.Device.StablePath). A device udev published nothing for has no
// name here, and PersistentNameRule refuses it. Its kernel path is no fallback:
// sbcli refuses a kernel path in --blk-names for the reason above, so a draft
// carrying one fails at the node's configure instead of at the review. A filter
// may still name the device by its kernel path (see Names), because selecting a
// device is a question about this boot and recording it is not.
func (c DeviceClass) Address(device nodeprobe.Device) string {
	if c == ClassBlock {
		return device.StablePath
	}
	return device.PCIAddress
}

// AvailableRule admits a device the probe found free.
//
// There are three waivers, each narrow on purpose, and BasicDeviceRules says
// which a run gets. EnablePartitionedDevices admits a device whose only
// refusals are what a previous use left on it, a partition table, a format, or
// an LVM physical volume, and a device that is also mounted, held, or
// unreadable is not admitted. That is what blockdev.Candidate.OnlyRejectedFor
// guarantees on the probe's side and what this rule spends here. A logical
// block device run of partitions (BlockDeviceUnit) admits a partition whose
// only refusal is being one, and only when the probe read it and found nothing
// anybody else put there; it takes no disk whole for its table. A logical block
// device run of whole disks admits a disk whose partitions are all simplyblock's
// own.
type AvailableRule struct {
	// AllowUsed waives what a previous use left on a disk: a partition table,
	// a format (NotBlank), or an LVM physical volume. A Ceph OSD, raw or made by
	// ceph-volume, and a vSAN or ESXi disk are such disks. It is for the
	// administrator who knows the disk is no longer used and intends to hand it
	// over. It is for a run that takes whole disks.
	AllowUsed bool

	// AllowPartitions waives NotAWholeDisk for a partition, for a logical
	// block device run that proposes partitions; the backend reaches that
	// class through the kernel.
	AllowPartitions bool

	// AllowOwnPartitioned takes a disk whole although it is partitioned, when
	// every partition on it is what a previous simplyblock deployment left
	// (ownPartitionedDisk). It is for a logical block device run that proposes
	// whole disks: such a deployment cuts each disk into a journal and a data
	// partition, and a fleet that was deployed, removed and is discovered
	// again must not come back as a fleet with no disk.
	AllowOwnPartitioned bool
}

// previousUse are the refusals AllowUsed waives: each names what a previous
// owner left on a disk, and none says that anything uses it now.
var previousUse = []string{
	string(blockdev.ReasonPartitioned),
	string(blockdev.ReasonNotBlank),
	string(blockdev.ReasonLVMPhysicalVolume),
}

func (AvailableRule) Name() string { return "available" }

func (r AvailableRule) Admit(report nodeprobe.Report, device nodeprobe.Device) (bool, string) {
	if device.Available {
		return true, ""
	}
	if r.AllowUsed && device.OnlyRejectedFor(previousUse...) {
		return true, ""
	}
	if r.AllowPartitions && offeredPartition(device) {
		return true, ""
	}
	if r.AllowOwnPartitioned && ownPartitionedDisk(report, device) {
		return true, ""
	}

	reasons := make([]string, 0, len(device.Rejections))
	for _, rejection := range device.Rejections {
		if detailNamesAThing[blockdev.Reason(rejection.Reason)] && rejection.Detail != "" {
			reasons = append(reasons, fmt.Sprintf("%s (%s)", rejection.Reason, rejection.Detail))
			continue
		}
		reasons = append(reasons, rejection.Reason)
	}
	if len(reasons) == 0 {
		return false, "the probe did not report it as available and gave no reason"
	}
	return false, "the probe refused it: " + strings.Join(reasons, ", ")
}

// detailNamesAThing lists the grounds whose name alone leaves the reader
// without the thing to look at, so the probe's detail travels with them: which
// array or which device-mapper node holds the disk, and why the kernel refused
// it. The others either say it all in their name, or carry a detail that is a
// list of paths, which a one-line count has no room for and the report keeps.
// HeldOpen's detail is the processes holding the device, which is the thing to
// look at: reactor_0 is a running storage node.
var detailNamesAThing = map[blockdev.Reason]bool{
	blockdev.ReasonRAIDMember: true,
	blockdev.ReasonStacked:    true,
	blockdev.ReasonBusy:       true,
	blockdev.ReasonHeldOpen:   true,
}

// offeredPartition reports whether device is a partition a run may propose:
// refused only for being a partition, and read as holding nothing, as given up
// (its signature erased), or as holding what a previous simplyblock deployment
// left. A probe that refused the partition without reading it leaves Content
// empty, and that is not evidence of any of these.
//
// simplyblock's own content is taken for the reason a whole disk carrying it
// is (blockdev.ContentSimplyblock): a deployment that was removed leaves its
// journal and data partitions behind, and the next discovery has to find them.
//
// The content alone does not say the deployment was removed. A running node
// holds its logical block devices open without excluding anyone, so its
// partitions read the same. What tells them apart is that the node holds them
// open: the probe refuses such a device as HeldOpen, whichever namespace,
// control plane or no operator at all runs the node, so a partition a running
// node uses is never refused for being a partition only. A worker with a
// StorageNode in this namespace is not part of a run in the first place
// (workersAlreadyTaken). The same holds for ownPartitionedDisk below, where a
// held partition is also a held disk.
//
// A partition the report names no disk for (nodeprobe.Device.Parent) is not
// offered, whatever it carries: nothing says which disk is lost with it, and
// the name is not parsed to find out.
func offeredPartition(device nodeprobe.Device) bool {
	if device.Kind != string(blockdev.KindPartition) || device.Parent == "" ||
		!device.OnlyRejectedFor(string(blockdev.ReasonNotAWholeDisk)) {
		return false
	}
	return device.Content == blockdev.ContentBlank.String() ||
		device.Content == blockdev.ContentReleased.String() ||
		device.Content == blockdev.ContentSimplyblock.String()
}

// ownPartitionedDisk reports whether device is a disk refused only for its
// partition table, whose partitions are all what a previous simplyblock
// deployment left: each refused only for being a partition, at least one of
// them carrying simplyblock's own content, and none carrying anything else
// than that, nothing, or a released format. A partition somebody else uses,
// mounts or filled makes the disk theirs, and it stays refused.
//
// The partitions of the disk are the ones the report names it as the parent of
// (nodeprobe.Device.Parent), which the probe read from sysfs. A report holding
// a partition with no parent leaves every partitioned disk of its worker
// refused: that partition may be on this disk and be somebody else's.
func ownPartitionedDisk(report nodeprobe.Report, device nodeprobe.Device) bool {
	if device.Kind != string(blockdev.KindDisk) ||
		!device.OnlyRejectedFor(string(blockdev.ReasonPartitioned)) {
		return false
	}
	own := false
	for _, other := range report.Devices {
		if other.Kind != string(blockdev.KindPartition) {
			continue
		}
		if other.Parent == "" {
			return false
		}
		if other.Parent != device.Name {
			continue
		}
		if !offeredPartition(other) {
			return false
		}
		if other.Content == blockdev.ContentSimplyblock.String() {
			own = true
		}
	}
	return own
}

// ClassRule admits a device that can be named in the class the run is scanning,
// and refuses one the class cannot take.
//
// It is a rule rather than a precondition because the failure is worth
// reporting: an NVMe run against a worker whose disks are virtio finds devices
// it cannot name, and "no NVMe devices" is a more useful answer than an empty
// draft.
//
// The two sides are not symmetric, because the classes are not two disjoint
// sets of hardware. The NVMe class is the narrow one: SPDK binds a controller
// through vfio-pci, so only a device on the NVMe bus and carrying a PCI address
// qualifies, and a virtio disk is refused. The block class is the wide one: it
// reaches a device through the kernel, where a local NVMe namespace at
// /dev/nvme0n1 is a block device like any other, so it is admitted. One machine
// can therefore be deployed either way, and which way is the administrator's
// statement through spec.discover.enableLogicalBlockDevices rather than
// something the bus decides for them.
//
// A fabric namespace is the one bus the block class still refuses. It is a
// volume something else exported rather than a disk the machine has, so it
// belongs to neither class, and refusing it here keeps a block run's answer
// about what the device is rather than about what is holding it.
type ClassRule struct {
	Class DeviceClass
}

func (ClassRule) Name() string { return "device class" }

// PreFilter: a device of another class is not one this run was scanning for, so
// saying so explains nothing about the storage the fleet has.
func (ClassRule) PreFilter() bool { return true }

func (r ClassRule) Admit(_ nodeprobe.Report, device nodeprobe.Device) (bool, string) {
	if r.Class == ClassNVMe && device.Transport != string(blockdev.TransportNVMe) {
		return false, fmt.Sprintf("this run scans NVMe devices and the device is on %s",
			transportOrNone(device.Transport))
	}
	if r.Class == ClassBlock && device.Transport == string(blockdev.TransportNVMeFabric) {
		return false, fmt.Sprintf("this run scans logical block devices and the device is on %s, "+
			"which is a volume something else exported rather than a disk this machine has",
			transportOrNone(device.Transport))
	}
	// A logical block device with no persistent name is a disk this machine
	// has, so it is refused by PersistentNameRule, which reaches the
	// explanation, rather than here.
	if r.Class == ClassNVMe && device.PCIAddress == "" {
		return false, "it has no PCI address to name it by"
	}
	return true, ""
}

// transportOrNone names a transport for a message, including the empty one.
func transportOrNone(transport string) string {
	if transport == "" {
		return "no bus this scan could name"
	}
	return transport
}

// PersistentNameRule refuses a logical block device that has no persistent
// /dev/disk name: no by-id, by-partuuid, or by-path link.
//
// A draft records a device by that name (see DeviceClass.Address), and the
// kernel path the device does have is refused by sbcli, so admitting the device
// would put into the document a name that cannot be deployed. The refusal says
// how to give the disk a name, because the usual cause is a virtual machine
// whose disk was defined without a serial: on most hypervisors a virtio-blk disk
// with a serial is published as /dev/disk/by-id/virtio-<serial>.
//
// It applies to the block class only. An NVMe device is named by its PCI
// address, which ClassRule checks.
type PersistentNameRule struct {
	Class DeviceClass
}

func (PersistentNameRule) Name() string { return "persistent name" }

func (r PersistentNameRule) Admit(_ nodeprobe.Report, device nodeprobe.Device) (bool, string) {
	if r.Class != ClassBlock || device.StablePath != "" {
		return true, ""
	}
	return false, "it has no persistent /dev/disk name (no by-id, by-partuuid, or by-path " +
		"link), and a kernel path names another disk after a reboot that enumerates the " +
		"disks in another order; give the disk a serial in the machine's definition, " +
		"which udev publishes as a by-id link"
}

// WholeDiskRule admits a whole disk, and a partition where the class can take
// one.
//
// Which class can take one follows from how the device is reached. SPDK binds an
// NVMe controller through vfio-pci and is handed the whole device, so a
// partition of one was never something a run could propose: admitting it would
// hand a cluster a partition as though it were a disk, which is the silent
// failure this rule exists for. A logical block device is reached through the
// kernel, where a partition is an ordinary block device and the backend takes
// one — the journal share is documented for the case where the smallest device
// selected is a partition.
//
// Nothing else is admitted in either class. A loopback device and a
// device-mapper node are no more candidates for the block class than for NVMe,
// so the relaxation is the partition and not the rule.
type WholeDiskRule struct {
	// Class is what the run is scanning, which decides whether a partition is a
	// device this deployment could be handed at all.
	Class DeviceClass
}

func (WholeDiskRule) Name() string { return "whole disk" }

// PreFilter: a device this class could never have taken is not an answer to
// why a fleet proposed no storage, so refusing it explains nothing.
func (WholeDiskRule) PreFilter() bool { return true }

func (r WholeDiskRule) Admit(_ nodeprobe.Report, device nodeprobe.Device) (bool, string) {
	if device.Kind == string(blockdev.KindDisk) {
		return true, ""
	}
	if r.Class == ClassBlock && device.Kind == string(blockdev.KindPartition) {
		return true, ""
	}
	return false, fmt.Sprintf("it is a %s rather than a whole disk", device.Kind)
}

// AllowDenyRule admits a device whose address is in the allow list, when there
// is one, and not in the deny list.
//
// One rule covers both classes because the shape is identical and only the
// address differs; which lists it was given is the caller's business.
type AllowDenyRule struct {
	Class DeviceClass
	Allow []string
	Deny  []string
}

func (AllowDenyRule) Name() string { return "allow and deny lists" }

// The reason names the list and not the address. Which device was refused is
// already on the refusal, and putting it in the sentence too made every such
// refusal a different sentence, so a hundred disks declined by one list read as
// a hundred separate findings rather than one list and a number.

func (r AllowDenyRule) Admit(_ nodeprobe.Report, device nodeprobe.Device) (bool, string) {
	for _, denied := range r.Deny {
		if r.Class.Names(device, denied) {
			return false, "it is in the deny list"
		}
	}
	if len(r.Allow) == 0 {
		return true, ""
	}
	for _, allowed := range r.Allow {
		if r.Class.Names(device, allowed) {
			return true, ""
		}
	}
	return false, "it is not in the allow list"
}

// Names reports whether an entry of a filter list refers to this device.
//
// It is every spelling the device answers to rather than the one the draft
// writes, and the difference is the whole of this method. A block draft names a
// device by the persistent /dev/disk path udev published, and a filter is
// written by somebody reading `lsblk`, or copied from a document written before
// the persistent names existed: matching only the drafted name breaks such a
// list, and breaks it in opposite directions on the two lists. An allow list
// stops admitting the disk it names; a deny list stops denying it, which puts a
// mounted boot disk into a document whose whole purpose is to list free ones.
//
// The spellings are the kernel path and every /dev/disk link the probe
// reported, by-path included. A virtio disk without a serial has no by-id link,
// so its by-path link is the only persistent name an administrator can write,
// and it is the name the draft records.
//
// The NVMe class has one spelling and keeps it. A controller is named by its
// slot, a filter names the slot, and a udev link on one of its namespaces is not
// another name for the controller.
func (c DeviceClass) Names(device nodeprobe.Device, entry string) bool {
	if c != ClassBlock {
		return strings.EqualFold(device.PCIAddress, entry)
	}
	if (device.Path != "" && strings.EqualFold(device.Path, entry)) ||
		(device.StablePath != "" && strings.EqualFold(device.StablePath, entry)) {
		return true
	}
	return slices.ContainsFunc(device.Links, func(link string) bool {
		return strings.EqualFold(link, entry)
	})
}

// ModelRule admits a device whose model string contains the wanted text.
//
// A substring and not an exact match, because a model string is padded,
// versioned, and vendor-formatted: "SAMSUNG MZQL23T8HCLS-00A07" is what sysfs
// reports and "MZQL2" is what an administrator would write.
type ModelRule struct {
	Model string
}

func (ModelRule) Name() string { return "model" }

func (r ModelRule) Admit(_ nodeprobe.Report, device nodeprobe.Device) (bool, string) {
	if r.Model == "" {
		return true, ""
	}
	if strings.Contains(strings.ToLower(device.Model), strings.ToLower(r.Model)) {
		return true, ""
	}
	return false, fmt.Sprintf("its model %q does not contain %q", device.Model, r.Model)
}

// SizeRule admits a device whose size falls inside a range.
type SizeRule struct {
	// Min and Max are inclusive bounds in bytes. A zero Max is no upper bound.
	Min, Max uint64

	// Spec is the range as the filter wrote it, which is what a refusal quotes.
	//
	// The bound is not re-rendered from the parsed number, because that is a
	// different string: a filter naming 1920G would be quoted back as 1.875T,
	// and a reviewer comparing the refusal against what they wrote would be
	// comparing two spellings of one number. What they can act on is what they
	// typed.
	Spec string
}

func (SizeRule) Name() string { return "size range" }

func (r SizeRule) Admit(_ nodeprobe.Report, device nodeprobe.Device) (bool, string) {
	if device.SizeBytes < r.Min {
		return false, fmt.Sprintf("it is %s and the range %s starts above it",
			humanBytes(device.SizeBytes), r.describeRange(r.Min))
	}
	if r.Max > 0 && device.SizeBytes > r.Max {
		return false, fmt.Sprintf("it is %s and the range %s ends below it",
			humanBytes(device.SizeBytes), r.describeRange(r.Max))
	}
	return true, ""
}

// describeRange is the range as the filter wrote it, and the bound rendered
// when the rule was built by hand rather than from a filter.
func (r SizeRule) describeRange(bound uint64) string {
	if r.Spec != "" {
		return r.Spec
	}
	return humanBytes(bound)
}

// WorkerHasDevices admits a worker that has at least one device left.
//
// It is the only worker rule, and it is the one that cannot be omitted: a
// worker in a draft with no devices expands into a storage node with nothing to
// store on.
type WorkerHasDevices struct{}

func (WorkerHasDevices) Name() string { return "has devices" }

func (WorkerHasDevices) Admit(report nodeprobe.Report, admitted []nodeprobe.Device) (bool, string) {
	if len(admitted) > 0 {
		return true, ""
	}

	// A worker whose disks are on a userspace driver has no block devices at
	// all, so "no device survived the rules" is true and useless: the machine
	// is full of disks that something else has. Saying which controllers and
	// which driver is the difference between a reviewer concluding the machine
	// has no storage and knowing what is on it.
	if bound := report.ControllersBoundToUserspace(); len(bound) > 0 {
		// Whether anything is driving them is the half that decides what to do
		// next, and the two answers ask for opposite things. Nothing holding
		// them means the binding is a leftover and the disks can be taken back.
		// Something holding them means the machine is serving whatever that is,
		// which need not be this product: a userspace binding is also how a
		// disk is passed through to a guest.
		var busy, unchecked []nodeprobe.Controller
		for _, controller := range bound {
			switch {
			case controller.Held():
				busy = append(busy, controller)
			case !controller.Free():
				unchecked = append(unchecked, controller)
			}
		}
		if len(busy) == 0 && len(unchecked) > 0 {
			return false, fmt.Sprintf(
				"it presents no usable block device, and whether anything is driving %d of its "+
					"NVMe controllers (%s) could not be established, so they are not offered",
				len(unchecked), describeControllers(unchecked))
		}
		if len(busy) > 0 {
			return false, fmt.Sprintf(
				"it presents no usable block device, and %d of its NVMe controllers (%s) are "+
					"bound to a userspace driver and in use, so something is driving its disks",
				len(busy), describeControllers(busy))
		}
		return false, fmt.Sprintf(
			"it presents no usable block device, and %d of its NVMe controllers (%s) are "+
				"bound to a userspace driver and nothing is using them, so the disks are "+
				"there to be reclaimed",
			len(bound), describeControllers(bound))
	}
	return false, "no device of it survived the device rules"
}

// describeControllers names the controllers and the driver holding them, which
// is what a reviewer needs to decide whether to reclaim them.
func describeControllers(controllers []nodeprobe.Controller) string {
	parts := make([]string, 0, len(controllers))
	for _, controller := range controllers {
		parts = append(parts, fmt.Sprintf("%s on %s", controller.Address, controller.Driver))
	}
	return strings.Join(parts, ", ")
}

// WorkerWasReadable admits a worker whose probe read everything it went for.
//
// It is off by default. A worker whose CPU tree could not be read still has
// disks worth reviewing, so refusing it would lose more than it protects — but
// a fleet that wants only fully readable machines in its draft can say so.
type WorkerWasReadable struct{}

func (WorkerWasReadable) Name() string { return "fully readable" }

func (WorkerWasReadable) Admit(report nodeprobe.Report, _ []nodeprobe.Device) (bool, string) {
	if len(report.Unreadable) == 0 {
		return true, ""
	}
	return false, fmt.Sprintf("the probe could not read %d of its readings: %s",
		len(report.Unreadable), strings.Join(report.Unreadable, "; "))
}

// humanBytes renders a size the way an administrator writes one.
//
// Two properties, and the old rendering had neither. A whole number of units is
// written as that whole number, so the sizes a fleet is actually built out of
// read as 3T rather than as 3.001T and parse back to the byte they came from.
// Anything else is truncated rather than rounded, because a size that reads as
// more than the device holds is one that says the disk is bigger than it is:
// the old rendering printed a byte under a tebibyte as 1024G, which is not a
// approximation of the value, it is above it.
func humanBytes(bytes uint64) string {
	for _, unit := range []struct {
		size   uint64
		suffix string
	}{
		{uint64(1) << 40, "T"},
		{uint64(1) << 30, "G"},
		{uint64(1) << 20, "M"},
	} {
		if bytes < unit.size {
			continue
		}
		if bytes%unit.size == 0 {
			return fmt.Sprintf("%d%s", bytes/unit.size, unit.suffix)
		}
		// Truncated to two decimals, which is the precision a disk is sold in
		// and never more than the device holds. A trailing zero is dropped, so
		// a size and a half reads as 1.5T rather than 1.50T.
		hundredths := (bytes % unit.size) * 100 / unit.size
		decimals := fmt.Sprintf("%02d", hundredths)
		decimals = strings.TrimRight(decimals, "0")
		if decimals == "" {
			return fmt.Sprintf("%d%s", bytes/unit.size, unit.suffix)
		}
		return fmt.Sprintf("%d.%s%s", bytes/unit.size, decimals, unit.suffix)
	}
	return fmt.Sprintf("%dB", bytes)
}
