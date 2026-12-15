// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The pipeline end to end: reports in, node sets out, and everything declined
// accounted for.
//
// Two properties get the most attention here. The first is that grouping is by
// what the workers actually have, because a NodeGroup's device selection is
// shared by its workers and a group spanning two hardware layouts claims each
// worker has the other's disks. The second is determinism: a discovery run is
// re-run against a growing fleet, and two runs that produced different drafts
// from the same hardware would make the second one unreviewable.

package discovery

import (
	"slices"
	"strings"
	"testing"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

// firstWorker is the name uniformFleet gives its first machine, which several
// cases below attribute a refusal to.
const firstWorker = "worker-1"

func TestPlanPutsAUniformFleetInOneGroupOfOneNodeSet(t *testing.T) {
	plan := Planner{}.Plan(uniformFleet(4), nil)

	if len(plan.NodeSets) != 1 {
		t.Fatalf("built %d node sets, want 1: nothing a probe reports says which rack "+
			"a worker is in", len(plan.NodeSets))
	}
	set := plan.NodeSets[0]
	if set.Name != DefaultNodeSetName {
		t.Errorf("the node set is called %q, want %q", set.Name, DefaultNodeSetName)
	}
	if len(set.Groups) != 1 {
		t.Fatalf("built %d groups from an identical fleet, want 1: %+v", len(set.Groups), set.Groups)
	}

	group := set.Groups[0]
	if !slices.Equal(group.Workers, []string{"worker-1", "worker-2", "worker-3", "worker-4"}) {
		t.Errorf("the group holds %v", group.Workers)
	}
	if group.Devices == nil || len(group.Devices.NVMe) != 2 {
		t.Fatalf("the group's devices are %+v, want the two on the chosen memory node", group.Devices)
	}
	if len(group.Devices.Block) != 0 {
		t.Error("an NVMe run named block devices")
	}
}

func TestPlanSplitsWorkersWhoseHardwareDiffers(t *testing.T) {
	// One worker has a disk in a different slot, and it is a slot the placement
	// actually chooses: grouping is by the devices a group hands over, so a
	// difference among the disks nobody takes is not a difference. A single
	// group here would tell the expansion that worker-4 has a disk at a slot it
	// does not.
	fleet := uniformFleet(4)
	fleet[3].Devices[0].PCIAddress = "0000:c0:00.0"

	plan := Planner{}.Plan(fleet, nil)

	if len(plan.NodeSets) != 1 {
		t.Fatalf("built %d node sets, want 1", len(plan.NodeSets))
	}
	groups := plan.NodeSets[0].Groups
	if len(groups) != 2 {
		t.Fatalf("built %d groups, want 2: one worker's slots differ: %+v", len(groups), groups)
	}

	byWorker := map[string][]string{}
	for _, group := range groups {
		for _, worker := range group.Workers {
			byWorker[worker] = group.Devices.NVMe
		}
	}
	if slices.Equal(byWorker[firstWorker], byWorker["worker-4"]) {
		t.Errorf("worker-1 and worker-4 were given the same devices %v despite differing slots",
			byWorker[firstWorker])
	}
	if !slices.Contains(byWorker["worker-4"], "0000:c0:00.0") {
		t.Errorf("worker-4's group names %v, and its own slot is missing", byWorker["worker-4"])
	}
}

func TestPlanIsTheSameWhateverOrderTheReportsArriveIn(t *testing.T) {
	// The reports arrive as the probe Jobs finish, which is not an order.
	fleet := uniformFleet(5)
	reversed := slices.Clone(fleet)
	slices.Reverse(reversed)

	first := Planner{}.Plan(fleet, nil)
	second := Planner{}.Plan(reversed, nil)

	if len(first.NodeSets) != len(second.NodeSets) {
		t.Fatalf("built %d and %d node sets", len(first.NodeSets), len(second.NodeSets))
	}
	for i := range first.NodeSets {
		a, b := first.NodeSets[i], second.NodeSets[i]
		if a.Name != b.Name || len(a.Groups) != len(b.Groups) {
			t.Fatalf("node set %d differs: %+v against %+v", i, a, b)
		}
		for j := range a.Groups {
			if a.Groups[j].Name != b.Groups[j].Name {
				t.Errorf("group %d is called %q and %q", j, a.Groups[j].Name, b.Groups[j].Name)
			}
			if !slices.Equal(a.Groups[j].Workers, b.Groups[j].Workers) {
				t.Errorf("group %d holds %v and %v", j, a.Groups[j].Workers, b.Groups[j].Workers)
			}
			if !slices.Equal(a.Groups[j].Devices.NVMe, b.Groups[j].Devices.NVMe) {
				t.Errorf("group %d names %v and %v", j, a.Groups[j].Devices.NVMe, b.Groups[j].Devices.NVMe)
			}
		}
	}
}

func TestPlanRecordsWhatItDeclinedAndWhy(t *testing.T) {
	// The boot disk, a partition of it, and a disk an LVM group holds. None
	// reaches the draft, and each is accounted for: an administrator whose disk
	// is missing has to be able to find out which rule took it.
	boot := refused(disk("nvme4n1", "0000:d0:00.0", 0, tb), blockdev.ReasonMounted)
	part := disk("nvme4n1p1", "0000:d0:00.0", 0, tb)
	part.Kind = string(blockdev.KindPartition)
	part.Parent = "nvme4n1"
	held := refused(disk("nvme5n1", "0000:d1:00.0", 0, tb), blockdev.ReasonStacked)

	fleet := uniformFleet(1)
	fleet[0].Devices = append(fleet[0].Devices, boot, part, held)

	plan := Planner{}.Plan(fleet, nil)

	byDevice := map[string]Refusal{}
	for _, refusal := range plan.Refusals {
		byDevice[refusal.Device] = refusal
	}

	for device, wantRule := range map[string]string{
		"nvme4n1":   "available",
		"nvme4n1p1": "whole disk",
		"nvme5n1":   "available",
	} {
		refusal, recorded := byDevice[device]
		if !recorded {
			t.Errorf("%s is missing from the draft and from the refusals", device)
			continue
		}
		if refusal.Rule != wantRule {
			t.Errorf("%s was declined by %q, want %q", device, refusal.Rule, wantRule)
		}
		if refusal.Reason == "" {
			t.Errorf("%s was declined with no reason", device)
		}
		if refusal.Worker != firstWorker {
			t.Errorf("%s was attributed to %q, want %q", device, refusal.Worker, firstWorker)
		}
	}

	// The disks the placement did not take are recorded too, with the placement
	// as the reason rather than a rule. Node 0 is chosen here, so these are
	// node 1's, and they are as absent from the draft as a refused disk is.
	for _, left := range []string{"nvme2n1", "nvme3n1"} {
		refusal, recorded := byDevice[left]
		if !recorded {
			t.Errorf("%s was left on the other memory node and is unaccounted for", left)
			continue
		}
		if !strings.Contains(refusal.Rule, "NUMA") {
			t.Errorf("%s was recorded against %q, want the placement", left, refusal.Rule)
		}
	}
}

func TestPlanRefusesAWorkerWithNothingUsableAndSaysSo(t *testing.T) {
	// A worker whose every disk is taken. It must not appear in the draft, and
	// it must appear in the refusals: silently dropping it would leave a
	// four-worker fleet producing a three-worker draft with no explanation.
	fleet := uniformFleet(2)
	for i := range fleet[1].Devices {
		fleet[1].Devices[i] = refused(fleet[1].Devices[i], blockdev.ReasonMounted)
	}

	plan := Planner{}.Plan(fleet, nil)

	if len(plan.Workers) != 1 || plan.Workers[0].Name != firstWorker {
		t.Fatalf("the draft holds %d workers: %+v", len(plan.Workers), plan.Workers)
	}
	wholeWorker := false
	for _, refusal := range plan.Refusals {
		if refusal.Worker == "worker-2" && refusal.Device == "" {
			wholeWorker = true
			if refusal.Rule != "has devices" {
				t.Errorf("worker-2 was declined by %q", refusal.Rule)
			}
		}
	}
	if !wholeWorker {
		t.Error("worker-2 is absent from the draft and no refusal says the worker itself was declined")
	}
}

func TestPlanAppliesTheFiltersItWasGiven(t *testing.T) {
	fleet := uniformFleet(2)

	// A deny list on the slot every worker boots from, and a size range that
	// admits the rest.
	filter := &simplyblockv1alpha2.DeviceFilter{
		PcieDenyList:   []string{"0000:af:00.0"},
		DriveSizeRange: "1T-4T",
	}

	plan := Planner{}.Plan(fleet, &simplyblockv1alpha2.DiscoverSpec{DeviceFilter: filter})

	for _, worker := range plan.Workers {
		if slices.Contains(worker.Addresses(), "0000:af:00.0") {
			t.Errorf("%s kept the denied slot: %v", worker.Name, worker.Addresses())
		}
	}
	denied := false
	for _, refusal := range plan.Refusals {
		if strings.Contains(refusal.Reason, "deny list") {
			denied = true
		}
	}
	if !denied {
		t.Error("the deny list took a disk and no refusal says so")
	}
}

func TestPlanScansTheBlockClassWhenAskedTo(t *testing.T) {
	// The block class names devices by path, and a virtio disk has no PCI
	// address at all, so the same fleet yields a block draft or nothing.
	fleet := []nodeprobe.Report{report("worker-1",
		blockDisk("vdb", 2*tb),
		blockDisk("vdc", 2*tb),
	)}

	run := &simplyblockv1alpha2.DiscoverSpec{EnableLogicalBlockDevices: ptr.To(true)}
	plan := Planner{}.Plan(fleet, run)

	if plan.Class != ClassBlock {
		t.Fatalf("the plan is for class %q, want %q", plan.Class, ClassBlock)
	}
	if len(plan.NodeSets) != 1 || len(plan.NodeSets[0].Groups) != 1 {
		t.Fatalf("built %+v", plan.NodeSets)
	}
	group := plan.NodeSets[0].Groups[0]
	if !slices.Equal(group.Devices.Block, byIDs("vdb", "vdc")) {
		t.Errorf("the group names %v, want the two persistent names", group.Devices.Block)
	}
	if len(group.Devices.NVMe) != 0 {
		t.Error("a block run named NVMe addresses")
	}

	// The same fleet under an NVMe run yields nothing, with a reason.
	nvme := Planner{}.Plan(fleet, nil)
	if len(nvme.NodeSets) != 0 {
		t.Errorf("an NVMe run built %+v from virtio disks", nvme.NodeSets)
	}
	if len(nvme.Refusals) == 0 {
		t.Error("an NVMe run declined every disk and recorded nothing")
	}
}

func TestPlanNamesADeviceOnceWhenAControllerHasTwoNamespaces(t *testing.T) {
	// Two namespaces of one controller report the same PCI address. The draft
	// names the controller, so a repeat is not a second device.
	fleet := []nodeprobe.Report{report("worker-1",
		disk("nvme0n1", "0000:5e:00.0", 0, tb),
		disk("nvme0n2", "0000:5e:00.0", 0, tb),
		disk("nvme1n1", "0000:5f:00.0", 0, tb),
	)}

	plan := Planner{}.Plan(fleet, nil)

	if len(plan.Workers) != 1 {
		t.Fatalf("the draft holds %d workers", len(plan.Workers))
	}
	if got := plan.Workers[0].Addresses(); !slices.Equal(got, []string{"0000:5e:00.0", "0000:5f:00.0"}) {
		t.Errorf("the worker names %v, want each controller once", got)
	}
}

func TestPlanSummaryCountsWhatItBuilt(t *testing.T) {
	plan := Planner{}.Plan(uniformFleet(3), nil)

	summary := plan.Summary()
	for _, fragment := range []string{"3 workers", "nvme", "1 group", "1 node set"} {
		if !strings.Contains(summary, fragment) {
			t.Errorf("the summary %q does not mention %q", summary, fragment)
		}
	}
}

func TestPlanBuildsNothingFromNothing(t *testing.T) {
	// A run against a fleet with no free storage produces no node sets rather
	// than a node set with no groups, which the API would refuse anyway.
	plan := Planner{}.Plan(nil, nil)

	if len(plan.NodeSets) != 0 || len(plan.Workers) != 0 {
		t.Errorf("built %+v from no reports", plan.NodeSets)
	}
	if plan.Summary() == "" {
		t.Error("an empty plan has nothing to say for itself")
	}
}

func TestPlanHonorsTheSeamsItWasGiven(t *testing.T) {
	// The point of the five seams is that one can be replaced without touching
	// the others, so a planner with a different placement and node set name
	// produces a different draft from the same reports.
	plan := Planner{
		Placement:      AllDevices{},
		NodeSetBuilder: SingleNodeSet{SetName: "rack-b"},
	}.Plan(uniformFleet(2), nil)

	if len(plan.NodeSets) != 1 || plan.NodeSets[0].Name != "rack-b" {
		t.Fatalf("built %+v, want one set called rack-b", plan.NodeSets)
	}
	group := plan.NodeSets[0].Groups[0]
	if len(group.Devices.NVMe) != 4 {
		t.Errorf("the group names %v, want all four disks: AllDevices ignores the memory node",
			group.Devices.NVMe)
	}
}

// A controller bound to a userspace driver with nothing using it is a disk this
// fleet owns and nothing is driving, so the draft proposes it.
//
// The kernel presents no block device for it, which is why it cannot come
// through the device reading: the whole of what is known about it is its PCI
// address, and a PCI address is exactly what a NodeGroup names an NVMe device
// by. Refusing it would be refusing the storage the machine has on the grounds
// that the machine is not currently presenting it.
func TestAnIdleUserspaceControllerIsPlannedOn(t *testing.T) {
	worker := report("worker-1")
	worker.NVMeControllers = []nodeprobe.Controller{
		{Address: "0000:00:02.0", Driver: "uio_pci_generic", NUMANode: 0, InUse: ptr.To(false)},
		{Address: "0000:00:03.0", Driver: "uio_pci_generic", NUMANode: 0, InUse: ptr.To(false)},
	}

	plan := Planner{}.Plan([]nodeprobe.Report{worker}, nil)

	if len(plan.Workers) != 1 {
		t.Fatalf("planned %d workers, want the one: %s", len(plan.Workers), plan.Summary())
	}
	named := map[string]bool{}
	for _, set := range plan.NodeSets {
		for _, group := range set.Groups {
			for _, address := range group.Devices.NVMe {
				named[address] = true
			}
		}
	}
	for _, want := range []string{"0000:00:02.0", "0000:00:03.0"} {
		if !named[want] {
			t.Errorf("the draft does not name %s: %+v", want, plan.NodeSets)
		}
	}
}

// A controller something is driving is not free, whoever is driving it, so it
// stays out of the draft.
func TestAHeldUserspaceControllerIsNotPlannedOn(t *testing.T) {
	worker := report("worker-1")
	worker.NVMeControllers = []nodeprobe.Controller{
		{Address: "0000:00:02.0", Driver: "uio_pci_generic", NUMANode: 0, InUse: ptr.To(true)},
	}

	plan := Planner{}.Plan([]nodeprobe.Report{worker}, nil)

	if len(plan.Workers) != 0 {
		t.Errorf("a worker whose only controller is in use was planned on: %s", plan.Summary())
	}
}

// A kernel-bound controller already reaches the draft as a block device, and
// counting it twice would propose the same disk under two names.
func TestAKernelBoundControllerIsNotCountedTwice(t *testing.T) {
	disk := disk("nvme0n1", "0000:00:02.0", 0, 3<<40)
	worker := report("worker-1", disk)
	worker.NVMeControllers = []nodeprobe.Controller{
		{Address: "0000:00:02.0", Driver: "nvme", NUMANode: 0},
	}

	plan := Planner{}.Plan([]nodeprobe.Report{worker}, nil)

	var addresses []string
	for _, set := range plan.NodeSets {
		for _, group := range set.Groups {
			addresses = append(addresses, group.Devices.NVMe...)
		}
	}
	if len(addresses) != 1 {
		t.Errorf("the draft names %v, want the one disk once", addresses)
	}
}

// The class a run scans is the run's to state, and the planner has no second
// opinion about it.
//
// Two statements of one fact can disagree, and this one disagreed silently: a
// planner told nothing scanned NVMe, so a run asking for logical block
// devices had its allow and deny lists read on the branch that never runs and
// dropped without a word. There is nothing for a caller to keep in step now,
// because there is only one place the class is written down.
func TestTheRunDecidesTheClassWithoutBeingToldTwice(t *testing.T) {
	fleet := []nodeprobe.Report{report("worker-1",
		blockDisk("vdb", 2*tb),
		blockDisk("vdc", 2*tb),
	)}
	run := &simplyblockv1alpha2.DiscoverSpec{
		EnableLogicalBlockDevices: ptr.To(true),
		DeviceFilter:              &simplyblockv1alpha2.DeviceFilter{BlockDenyList: []string{"/dev/vdc"}},
	}

	plan := Planner{}.Plan(fleet, run)

	if plan.Class != ClassBlock {
		t.Fatalf("the plan is for class %q, want %q", plan.Class, ClassBlock)
	}
	if len(plan.NodeSets) != 1 || len(plan.NodeSets[0].Groups) != 1 {
		t.Fatalf("built %+v", plan.NodeSets)
	}
	if got := plan.NodeSets[0].Groups[0].Devices.Block; !slices.Equal(got, byIDs("vdb")) {
		t.Errorf("the group names %v, want the deny list to have been applied", got)
	}
}

// The explanation groups refusals by the rule that made them, not by the words
// they came out as.
//
// Every refusal carries the rule that produced it, so the count is a fact the
// data already holds. Grouping on the rendered sentence instead meant a rule
// whose sentence names the device never grouped at all: forty disks declined by
// one allow list produced forty clauses, each a sentence long, where the reader
// wanted one line and a number.
func TestTheExplanationCountsByRuleRatherThanByWording(t *testing.T) {
	filter := &simplyblockv1alpha2.DeviceFilter{PcieAllowList: []string{"0000:ff:00.0"}}
	fleet := []nodeprobe.Report{report("worker-1",
		disk("nvme0n1", "0000:5e:00.0", 0, tb),
		disk("nvme1n1", "0000:5f:00.0", 0, tb),
		disk("nvme2n1", "0000:af:00.0", 0, tb),
		disk("nvme3n1", "0000:b0:00.0", 0, tb),
	)}

	plan := Planner{}.Plan(fleet, &simplyblockv1alpha2.DiscoverSpec{DeviceFilter: filter})

	explained := plan.Explain()
	if len(explained) != 1 {
		t.Fatalf("explained %d workers, want 1: %v", len(explained), explained)
	}
	line := explained[0]

	if !strings.Contains(line, "4 devices") {
		t.Errorf("the line %q does not count the four disks together", line)
	}
	// One clause, not four: the addresses are what the refusals differ in, and
	// they are not what the reader is counting.
	if strings.Count(line, "allow list") > 1 {
		t.Errorf("the line %q repeats the rule once per device", line)
	}
}

// Two rules refusing a worker's disks are two clauses, because the reason a
// disk was left out is the rule that left it out.
func TestTheExplanationKeepsTheRulesApart(t *testing.T) {
	filter := &simplyblockv1alpha2.DeviceFilter{
		PcieDenyList:   []string{"0000:5e:00.0"},
		DriveSizeRange: "2T-4T",
	}
	fleet := []nodeprobe.Report{report("worker-1",
		disk("nvme0n1", "0000:5e:00.0", 0, 3*tb),
		disk("nvme1n1", "0000:5f:00.0", 0, tb),
	)}

	plan := Planner{}.Plan(fleet, &simplyblockv1alpha2.DiscoverSpec{DeviceFilter: filter})

	line := strings.Join(plan.Explain(), " ")
	for _, rule := range []string{"allow and deny lists", "size range"} {
		if !strings.Contains(line, rule) {
			t.Errorf("the explanation %q does not name the %s rule", line, rule)
		}
	}
}

// blockPartition is a partition as the probe reports it to a logical block
// device run: on the disk named, refused for being one, and for whatever else
// is given.
func blockPartition(parent, name string, size uint64, content blockdev.Content, reasons ...blockdev.Reason) nodeprobe.Device {
	d := refused(blockDisk(name, size), append([]blockdev.Reason{blockdev.ReasonNotAWholeDisk}, reasons...)...)
	d.Kind = string(blockdev.KindPartition)
	d.Parent = parent
	if content != blockdev.ContentUnknown {
		d.Content = content.String()
	}
	return d
}

// blockRun is a logical block device run: of partitions (blockDeviceUnit
// Partitions) or of whole disks (the unit left unset), with enableJournalDevice
// as given.
func blockRun(partitions, journal bool, deny ...string) *simplyblockv1alpha2.DiscoverSpec {
	spec := &simplyblockv1alpha2.DiscoverSpec{EnableLogicalBlockDevices: ptr.To(true)}
	if partitions {
		spec.BlockDeviceUnit = simplyblockv1alpha2.BlockDeviceUnitPartitions
	}
	if journal {
		spec.EnableJournalDevice = ptr.To(true)
	}
	if len(deny) > 0 {
		spec.DeviceFilter = &simplyblockv1alpha2.DeviceFilter{BlockDenyList: deny}
	}
	return spec
}

// draftedBlock is every block device a plan names, sorted.
func draftedBlock(plan Plan) []string {
	var out []string
	for _, set := range plan.NodeSets {
		for _, group := range set.Groups {
			out = append(out, group.Devices.Block...)
		}
	}
	slices.Sort(out)
	return out
}

// refusedBy is the devices a plan declined under one rule, sorted.
func refusedBy(plan Plan, rule string) []string {
	var out []string
	for _, refusal := range plan.Refusals {
		if refusal.Rule == rule && refusal.Device != "" {
			out = append(out, refusal.Device)
		}
	}
	slices.Sort(out)
	return out
}

// blockDeviceUnit is, for a logical block device run, the choice between
// partitions and whole disks: Partitions proposes partitions and no whole disk;
// Disks, which is also what unset means, whole disks and no partition.
//
// It also covers the regression 2026-10-22-block-mode-partitions-never-proposed
// (no partition was ever proposed), and the one of 2026-11-25 on the lab, where
// a disk carrying a blank partition passed the rules twice and four drives were
// drafted as eight devices.
func TestBlockRunProposesPartitionsOrWholeDisksByTheUnit(t *testing.T) {
	fleet := func() []nodeprobe.Report {
		return []nodeprobe.Report{report("worker-1",
			refused(blockDisk("vdb", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("vdb", "vdb1", tb, blockdev.ContentBlank),
			blockPartition("vdb", "vdb2", tb, blockdev.ContentFilesystem, blockdev.ReasonNotBlank),
			// A probe that refused the partition without reading it: nothing says
			// it is empty, so nothing may hand it over.
			blockPartition("vdb", "vdb3", tb, blockdev.ContentUnknown),
			refused(blockDisk("nvme0n1", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("nvme0n1", "nvme0n1p1", tb, blockdev.ContentBlank),
			blockDisk("vdc", 2*tb),
			// Not a partition of vdb, whatever its name starts with.
			blockDisk("vdb10x", 2*tb),
		)}
	}

	partitions := Planner{}.Plan(fleet(), blockRun(true, false))
	if got, want := draftedBlock(partitions), byIDs("nvme0n1p1", "vdb1"); !slices.Equal(got, want) {
		t.Errorf("with blockDeviceUnit Partitions the draft names %v, want the partitions %v", got, want)
	}
	if got, want := refusedBy(partitions, OverlapRule), []string{"vdb10x", "vdc"}; !slices.Equal(got, want) {
		t.Errorf("the whole disks declined beside partitions are %v, want %v", got, want)
	}
	// A disk is not taken whole for its table by a run of this class.
	for _, device := range []string{"vdb", "nvme0n1"} {
		if !slices.Contains(refusedBy(partitions, AvailableRule{}.Name()), device) {
			t.Errorf("%s, a partitioned disk, is not declined as unavailable", device)
		}
	}

	disks := Planner{}.Plan(fleet(), blockRun(false, false))
	if got, want := draftedBlock(disks), byIDs("vdb10x", "vdc"); !slices.Equal(got, want) {
		t.Errorf("with blockDeviceUnit unset the draft names %v, want the whole disks %v", got, want)
	}
	if got := refusedBy(disks, OverlapRule); len(got) != 0 {
		t.Errorf("a run of whole disks declined %v for a partition", got)
	}

	// With every partition denied, a run of partitions has nothing to propose:
	// it does not fall back to whole disks.
	denied := Planner{}.Plan(fleet(), blockRun(true, false, "/dev/vdb1", "/dev/nvme0n1p1"))
	if got := draftedBlock(denied); len(got) != 0 {
		t.Errorf("with its partitions denied the run drafts %v, want nothing", got)
	}

	// An NVMe run never takes a partition, read or not.
	nvmeFleet := []nodeprobe.Report{report("worker-1", blockPartition("nvme0n1", "nvme0n1p1", tb, blockdev.ContentBlank))}
	nvmeFleet[0].Devices[0].PCIAddress = "0000:5e:00.0"
	if nvme := (Planner{}).Plan(nvmeFleet, nil); len(nvme.NodeSets) != 0 {
		t.Errorf("an NVMe run built %+v from a partition", nvme.NodeSets)
	}
}

// enablePartitionedDevices waives what a previous use left, a partition table,
// a format, or a physical volume, and the disk is taken whole, on a logical
// block device run of whole disks as on an NVMe run. It proposes no partition,
// and a run of partitions does not read it.
func TestEnablePartitionedDevicesWaivesAPreviousUseAndNothingElse(t *testing.T) {
	fleet := func() []nodeprobe.Report {
		return []nodeprobe.Report{report("worker-1",
			// A stale table over blank partitions.
			refused(blockDisk("vdb", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("vdb", "vdb1", tb, blockdev.ContentBlank),
			blockPartition("vdb", "vdb2", 2*tb, blockdev.ContentBlank),
			// A table on a disk that is also mounted, which nothing waives.
			refused(blockDisk("vdc", 4*tb), blockdev.ReasonPartitioned, blockdev.ReasonMounted),
			blockPartition("vdc", "vdc1", tb, blockdev.ContentFilesystem, blockdev.ReasonNotBlank, blockdev.ReasonMounted),
			blockDisk("vdd", 2*tb),
			// A raw BlueStore OSD and a ceph-volume OSD that Ceph no longer uses.
			refused(blockDisk("vde", 4*tb), blockdev.ReasonNotBlank),
			refused(blockDisk("vdf", 4*tb), blockdev.ReasonLVMPhysicalVolume),
		)}
	}
	run := func(unit simplyblockv1alpha2.BlockDeviceUnit, waive bool) *simplyblockv1alpha2.DiscoverSpec {
		spec := &simplyblockv1alpha2.DiscoverSpec{
			EnableLogicalBlockDevices: ptr.To(true),
			BlockDeviceUnit:           unit,
		}
		if waive {
			spec.EnablePartitionedDevices = ptr.To(true)
		}
		return spec
	}
	const unset = simplyblockv1alpha2.BlockDeviceUnit("")

	for _, c := range []struct {
		name  string
		unit  simplyblockv1alpha2.BlockDeviceUnit
		waive bool
		want  []string
	}{
		{"unit unset", unset, false, byIDs("vdd")},
		{"Disks", simplyblockv1alpha2.BlockDeviceUnitDisks, false, byIDs("vdd")},
		{"unit unset, table waived", unset, true, byIDs("vdb", "vdd", "vde", "vdf")},
		{"Disks, table waived", simplyblockv1alpha2.BlockDeviceUnitDisks, true, byIDs("vdb", "vdd", "vde", "vdf")},
		{"Partitions", simplyblockv1alpha2.BlockDeviceUnitPartitions, false, byIDs("vdb2")},
		{"Partitions, table waived", simplyblockv1alpha2.BlockDeviceUnitPartitions, true, byIDs("vdb2")},
	} {
		plan := Planner{}.Plan(fleet(), run(c.unit, c.waive))
		if got := draftedBlock(plan); !slices.Equal(got, c.want) {
			t.Errorf("%s: the draft names %v, want %v; refusals %+v", c.name, got, c.want, plan.Refusals)
		}
	}

	// A run of partitions declines the whole disks for being whole, and says
	// which setting has them proposed.
	partitions := Planner{}.Plan(fleet(), run(simplyblockv1alpha2.BlockDeviceUnitPartitions, true))
	for _, refusal := range partitions.Refusals {
		if refusal.Rule != OverlapRule {
			continue
		}
		if !strings.Contains(refusal.Reason, "blockDeviceUnit") || strings.Contains(refusal.Reason, "enablePartitionedDevices") {
			t.Errorf("the refusal of %s reads %q, want it to name blockDeviceUnit alone", refusal.Device, refusal.Reason)
		}
	}
	if got, want := refusedBy(partitions, OverlapRule), []string{"vdd"}; !slices.Equal(got, want) {
		t.Errorf("the whole disks declined beside partitions are %v, want %v", got, want)
	}
}

// An NVMe run takes every device whole, and the unit is not read for it:
// admission refuses the combination, and a spec that reached the planner
// another way must not turn an NVMe run into one of partitions.
func TestAnNVMeRunDoesNotReadTheBlockDeviceUnit(t *testing.T) {
	spec := &simplyblockv1alpha2.DiscoverSpec{BlockDeviceUnit: simplyblockv1alpha2.BlockDeviceUnitPartitions}
	if partitionsOnly(spec, ClassOf(spec)) {
		t.Error("an NVMe run naming blockDeviceUnit Partitions is planned as a run of partitions")
	}

	plain := Planner{}.Plan(uniformFleet(3), nil)
	withUnit := Planner{}.Plan(uniformFleet(3), spec)
	if len(plain.NodeSets) == 0 || len(withUnit.NodeSets) != len(plain.NodeSets) || len(withUnit.Refusals) != len(plain.Refusals) {
		t.Errorf("the unit changed an NVMe plan: %d node sets and %d refusals, against %d and %d without it",
			len(withUnit.NodeSets), len(withUnit.Refusals), len(plain.NodeSets), len(plain.Refusals))
	}
}

// The partitions of a disk are lost together, so a draft names one of them:
// the largest, and the first by name among equals.
func TestPlanProposesOnePartitionOfADisk(t *testing.T) {
	fleet := func() []nodeprobe.Report {
		return []nodeprobe.Report{report("worker-1",
			refused(blockDisk("nvme0n1", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("nvme0n1", "nvme0n1p1", tb, blockdev.ContentBlank),
			blockPartition("nvme0n1", "nvme0n1p2", 2*tb, blockdev.ContentBlank),
			blockPartition("nvme0n1", "nvme0n1p3", tb, blockdev.ContentBlank),
			refused(blockDisk("sdb", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("sdb", "sdb2", tb, blockdev.ContentBlank),
			blockPartition("sdb", "sdb1", tb, blockdev.ContentBlank),
			blockPartition("sdb", "sdb11", tb, blockdev.ContentBlank),
		)}
	}

	plan := Planner{}.Plan(fleet(), blockRun(true, false))
	if got, want := draftedBlock(plan), byIDs("nvme0n1p2", "sdb1"); !slices.Equal(got, want) {
		t.Fatalf("the draft names %v, want %v; refusals %+v", got, want, plan.Refusals)
	}
	if got, want := refusedBy(plan, OnePartitionRule), []string{"nvme0n1p1", "nvme0n1p3", "sdb11", "sdb2"}; !slices.Equal(got, want) {
		t.Errorf("the partitions declined for a larger one of their disk are %v, want %v", got, want)
	}

	// Denying the kept partition is how another one of the disk is proposed.
	denied := Planner{}.Plan(fleet(), blockRun(true, false, "/dev/nvme0n1p2"))
	if got, want := draftedBlock(denied), byIDs("nvme0n1p1", "sdb1"); !slices.Equal(got, want) {
		t.Errorf("with the largest partition denied the draft names %v, want %v", got, want)
	}
}

// A dedicated journal device is a whole disk, also in a run of partitions: a
// run that asks for one keeps the smallest whole disk beside them.
func TestPlanKeepsOneJournalDiskBesidePartitions(t *testing.T) {
	worker := func(name string, extra ...nodeprobe.Device) nodeprobe.Report {
		devices := append([]nodeprobe.Device{
			refused(blockDisk("sdb", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("sdb", "sdb1", 2*tb, blockdev.ContentBlank),
			refused(blockDisk("sdc", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("sdc", "sdc1", 2*tb, blockdev.ContentBlank),
		}, extra...)
		return report(name, devices...)
	}
	// sdd is as large as the partitions, sde and sdf smaller and equal, and sdg
	// larger than a partition.
	disks := []nodeprobe.Device{
		blockDisk("sdd", 2*tb), blockDisk("sdf", tb), blockDisk("sde", tb), blockDisk("sdg", 3*tb),
	}

	asked := Planner{}.Plan([]nodeprobe.Report{worker("worker-1", disks...)}, blockRun(true, true))
	if got, want := draftedBlock(asked), byIDs("sdb1", "sdc1", "sde"); !slices.Equal(got, want) {
		t.Errorf("a run asking for a journal device drafts %v, want %v; refusals %+v", got, want, asked.Refusals)
	}
	if propose, note, err := journalDeviceFor(asked, true); err != nil || !propose {
		t.Errorf("journalDeviceFor = %v, %q, %v; want the kept disk dedicated", propose, note, err)
	}

	notAsked := Planner{}.Plan([]nodeprobe.Report{worker("worker-1", disks...)}, blockRun(true, false))
	if got, want := draftedBlock(notAsked), byIDs("sdb1", "sdc1"); !slices.Equal(got, want) {
		t.Errorf("a run not asking for a journal device drafts %v, want %v", got, want)
	}

	// No whole disk small enough: the partitions alone, and the template says
	// why it sets no journal device.
	tooLarge := Planner{}.Plan([]nodeprobe.Report{worker("worker-1", blockDisk("sdg", 3*tb))}, blockRun(true, true))
	if got, want := draftedBlock(tooLarge), byIDs("sdb1", "sdc1"); !slices.Equal(got, want) {
		t.Errorf("with no disk small enough the draft names %v, want %v", got, want)
	}
	propose, note, err := journalDeviceFor(tooLarge, true)
	if err != nil || propose || !strings.Contains(note, "partition is never the dedicated journal device") {
		t.Errorf("journalDeviceFor = %v, %q, %v; want it left unset for the missing whole disk", propose, note, err)
	}

	// Regression: lab, 2026-11-30. A second worker that cannot give a journal
	// disk leaves the journal device unset for the fleet, and the first
	// worker's draft then names no whole disk beside its partitions. The note
	// names the worker that could not, not the one whose disk was dropped.
	unset := Planner{}.Plan([]nodeprobe.Report{worker("worker-1", disks...), worker("worker-2")}, blockRun(true, true))
	if got := draftedBlock(unset); slices.ContainsFunc(got, func(d string) bool { return !strings.HasSuffix(d, "1") }) {
		t.Errorf("with the journal device left unset the draft names %v, want partitions alone", got)
	}
	if propose, note, _ := journalDeviceFor(unset, true); propose || !strings.Contains(note, "worker-2 hands over partitions and no whole disk") {
		t.Errorf("journalDeviceFor = %v, %q; want it left unset for worker-2", propose, note)
	}
}

// A deployment that was removed leaves simplyblock's own partitions on its
// devices, and the next discovery has to find the same storage again.
func TestPlanTakesBackWhatAPreviousDeploymentLeft(t *testing.T) {
	fleet := func() []nodeprobe.Report {
		return []nodeprobe.Report{report("worker-1",
			// A disk of a whole-disk deployment: its journal and data partition.
			refused(blockDisk("vdb", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("vdb", "vdb1", tb/10, blockdev.ContentSimplyblock),
			blockPartition("vdb", "vdb2", 3*tb, blockdev.ContentSimplyblock),
			// The same beside a partition somebody else filled.
			refused(blockDisk("vdc", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("vdc", "vdc1", tb, blockdev.ContentSimplyblock),
			blockPartition("vdc", "vdc2", tb, blockdev.ContentFilesystem, blockdev.ReasonNotBlank),
			// A table with a blank partition alone is nobody's leftover.
			refused(blockDisk("vdd", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("vdd", "vdd1", tb, blockdev.ContentBlank),
			// A disk that is also mounted stays out whatever its partitions carry.
			refused(blockDisk("vde", 4*tb), blockdev.ReasonPartitioned, blockdev.ReasonMounted),
			blockPartition("vde", "vde1", tb, blockdev.ContentSimplyblock),
		)}
	}

	// A run of whole disks takes the disk whole again.
	disks := Planner{}.Plan(fleet(), blockRun(false, false))
	if got, want := draftedBlock(disks), byIDs("vdb"); !slices.Equal(got, want) {
		t.Errorf("a run of whole disks drafts %v, want %v; refusals %+v", got, want, disks.Refusals)
	}

	// A run of partitions takes the partitions, one of each disk.
	partitions := Planner{}.Plan(fleet(), blockRun(true, false))
	if got, want := draftedBlock(partitions), byIDs("vdb2", "vdc1", "vdd1", "vde1"); !slices.Equal(got, want) {
		t.Errorf("a run of partitions drafts %v, want %v", got, want)
	}
}

// The disk a partition is on is the one the report names, and the kernel name
// is not read for it. The names here are chosen to disagree with the report,
// which no kernel does, so that a reader parsing them gives the other answer.
func TestPlanGroupsPartitionsByTheDiskTheReportNames(t *testing.T) {
	fleet := []nodeprobe.Report{report("worker-1",
		// Two names of one disk, reported on two.
		blockPartition("sdb", "sdb1", tb, blockdev.ContentBlank),
		blockPartition("sdc", "sdb2", tb, blockdev.ContentBlank),
		// Two names of two disks, reported on one.
		blockPartition("sdd", "sdd1", 2*tb, blockdev.ContentBlank),
		blockPartition("sdd", "sde1", tb, blockdev.ContentBlank),
	)}

	plan := Planner{}.Plan(fleet, blockRun(true, false))
	if got, want := draftedBlock(plan), byIDs("sdb1", "sdb2", "sdd1"); !slices.Equal(got, want) {
		t.Errorf("the draft names %v, want %v; refusals %+v", got, want, plan.Refusals)
	}
	if got, want := refusedBy(plan, OnePartitionRule), []string{"sde1"}; !slices.Equal(got, want) {
		t.Errorf("the partitions declined for a larger one of their disk are %v, want %v", got, want)
	}
}

// A partition the report names no disk for is one nothing can place: it is
// not proposed, and no partitioned disk of its worker is taken whole as a
// previous deployment's, because the partition may be on that disk.
func TestAPartitionWithNoReportedDiskIsNeverProposed(t *testing.T) {
	fleet := func() []nodeprobe.Report {
		return []nodeprobe.Report{report("worker-1",
			refused(blockDisk("vdb", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("", "vdb1", tb/10, blockdev.ContentSimplyblock),
			blockPartition("vdb", "vdb2", 3*tb, blockdev.ContentSimplyblock),
			// A disk whose every partition is placed and simplyblock's own.
			refused(blockDisk("vdc", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("vdc", "vdc1", tb/10, blockdev.ContentSimplyblock),
			blockPartition("vdc", "vdc2", 3*tb, blockdev.ContentSimplyblock),
		)}
	}

	partitions := Planner{}.Plan(fleet(), blockRun(true, false))
	if got, want := draftedBlock(partitions), byIDs("vdb2", "vdc2"); !slices.Equal(got, want) {
		t.Errorf("a run of partitions drafts %v, want %v; refusals %+v", got, want, partitions.Refusals)
	}
	if !slices.Contains(refusedBy(partitions, AvailableRule{}.Name()), "vdb1") {
		t.Errorf("vdb1, a partition of no reported disk, is not declined as unavailable: %+v", partitions.Refusals)
	}

	disks := Planner{}.Plan(fleet(), blockRun(false, false))
	if got := draftedBlock(disks); len(got) != 0 {
		t.Errorf("a run of whole disks drafts %v beside a partition of no reported disk, want nothing", got)
	}

	// A partition that reaches the selection without a disk, which the probe
	// does not write (it refuses every partition for being one), is declined
	// there and is not grouped with the others that have none.
	loose := blockDisk("vdd1", tb)
	loose.Kind = string(blockdev.KindPartition)
	other := blockDisk("vde1", tb)
	other.Kind = string(blockdev.KindPartition)
	unplaced := Planner{}.Plan([]nodeprobe.Report{report("worker-1", loose, other)}, blockRun(true, false))
	if got := draftedBlock(unplaced); len(got) != 0 {
		t.Errorf("the draft names %v, partitions of no reported disk", got)
	}
	if got, want := refusedBy(unplaced, OnePartitionRule), []string{"vdd1", "vde1"}; !slices.Equal(got, want) {
		t.Errorf("the partitions declined for naming no disk are %v, want %v", got, want)
	}
}

func TestPlanAdvisesAGKEFleetWhoseDisksAreRAIDMembers(t *testing.T) {
	// GKE builds the array itself, from a node pool's ephemeral-storage local
	// SSDs, so a fleet whose every disk is an array member is a fleet whose
	// node pool was created the wrong way, and the run says which way is right.
	member := Refusal{Worker: "worker-1", Device: "nvme0n1", Rule: "available",
		Reason: "the probe refused it: RAIDMember (a member of the MD RAID array md0 (raid0))"}
	mounted := Refusal{Worker: "worker-1", Device: "nvme1n1", Rule: "available",
		Reason: "the probe refused it: Mounted"}

	got := Plan{Refusals: []Refusal{member}}.Advice(simplyblockv1alpha2.KubernetesEnvironmentGKE)
	for _, want := range []string{"ephemeral", "local-nvme-ssd-block"} {
		if !strings.Contains(got, want) {
			t.Errorf("the advice %q does not mention %s", got, want)
		}
	}

	if got := (Plan{Refusals: []Refusal{mounted}}).Advice(simplyblockv1alpha2.KubernetesEnvironmentGKE); got != "" {
		t.Errorf("advised %q on a GKE fleet with no RAID member", got)
	}
	if got := (Plan{Refusals: []Refusal{member}}).Advice(simplyblockv1alpha2.KubernetesEnvironmentVanilla); got != "" {
		t.Errorf("advised %q about GKE on a fleet that is not GKE", got)
	}
}

// A running storage node holds its logical block devices open without
// excluding anyone, and the probe refuses each as HeldOpen before reading it
// (#1044). Neither kind of run proposes them: a run of partitions skips the
// held partitions, and a run of whole disks does not take their disk back as a
// previous deployment's. A disk a removed deployment left is still found.
func TestDevicesARunningNodeHoldsAreNeverProposed(t *testing.T) {
	fleet := func() []nodeprobe.Report {
		return []nodeprobe.Report{report("worker-1",
			// The node runs on vdb: its journal and data partitions are held,
			// and so, through them, is the disk.
			refused(blockDisk("vdb", 4*tb), blockdev.ReasonPartitioned, blockdev.ReasonHeldOpen),
			blockPartition("vdb", "vdb1", tb/10, blockdev.ContentUnknown, blockdev.ReasonHeldOpen),
			blockPartition("vdb", "vdb2", 3*tb, blockdev.ContentUnknown, blockdev.ReasonHeldOpen),
			// vdc is what a removed deployment left: nothing holds it.
			refused(blockDisk("vdc", 4*tb), blockdev.ReasonPartitioned),
			blockPartition("vdc", "vdc1", tb/10, blockdev.ContentSimplyblock),
			blockPartition("vdc", "vdc2", 3*tb, blockdev.ContentSimplyblock),
		)}
	}

	partitions := Planner{}.Plan(fleet(), blockRun(true, false))
	if got, want := draftedBlock(partitions), byIDs("vdc2"); !slices.Equal(got, want) {
		t.Errorf("a run of partitions drafts %v, want %v; refusals %+v", got, want, partitions.Refusals)
	}
	if got := refusedBy(partitions, AvailableRule{}.Name()); !slices.Contains(got, "vdb2") {
		t.Errorf("vdb2, which the node holds, is not declined as unavailable: %v", got)
	}
	for _, refusal := range partitions.Refusals {
		if refusal.Device == "vdb2" && !strings.Contains(refusal.Reason, "HeldOpen (as the probe found it)") {
			t.Errorf("vdb2 is declined for %q; the reason names the processes holding it", refusal.Reason)
		}
	}

	disks := Planner{}.Plan(fleet(), blockRun(false, false))
	if got, want := draftedBlock(disks), byIDs("vdc"); !slices.Equal(got, want) {
		t.Errorf("a run of whole disks drafts %v, want %v; refusals %+v", got, want, disks.Refusals)
	}
}
