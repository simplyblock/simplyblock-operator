// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The captured-fleet cases: two real fleets, read by the real readers.
//
// Every other family in this package states a machine in Go — these disks, this
// NUMA layout, this NIC — which is what a case about one mutation wants. This
// family states none of it. It replays the sysfs of machines a run of the e2e
// suite actually ran on, hands it to inventory.Collect, and turns what comes
// back into the report a probe would have written on those machines.
//
// What that covers is the half no synthetic fixture can: the shape of a real
// host. A GCP worker running K3s presents sixteen nbd devices nobody asked for,
// a boot disk carrying a partition table, a flannel bridge and a veth pair
// beside the one physical NIC, and — on the NVMe fleet — a single controller
// exporting two namespaces, which is the case a hand-written fixture gets right
// only by knowing to write it. A reader that starts disagreeing with a machine
// says so here rather than on a cluster.
//
// The two fleets are the two device classes, captured from the runs that
// exercise them: gs://simplyblock-e2e-test-logs-gcp/35988660084 for the NVMe
// fleet and .../35975993533 for the block one.

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/inventory"
	"github.com/simplyblock/atlas/inventory/transcript"
	atlasnvme "github.com/simplyblock/atlas/nvme"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

// capturedHosts is where the transcripts live, relative to this package.
const capturedHosts = "hack/discoveryfixtures/testdata/hosts"

// statedMemory is what a captured fleet's workers are said to have.
//
// It is the one reading a transcript cannot supply: capture-host.py walks the
// trees the readers walk under /sys, and memory is read from /proc/meminfo,
// which is not one of them. The figures below are the machine type's, checked
// against what the capture does carry — sixteen CPUs and 31 GiB of 2 MiB huge
// pages already reserved on the NVMe fleet, eight and 15 GiB on the block one —
// so the memory a case states and the huge pages it read agree with each other.
//
// Everything else in these reports is the machine's own.
type statedMemory struct {
	// TotalBytes is the machine's RAM, and AvailableBytes what is left with the
	// huge pages the capture recorded already taken out of it.
	TotalBytes     uint64
	AvailableBytes uint64
}

// capturedFleet is every transcript in one directory, read by the real readers
// and turned into the reports a probe would have written.
//
// The management address is handed out by position rather than derived from the
// name, because these are real names and two of them end in the same digit: the
// extra node and the first storage node are both -1, and an address keyed off
// that would have the fleet's workers claiming one address.
func capturedFleet(dir string, memory statedMemory) []nodeprobe.Report {
	paths, err := filepath.Glob(filepath.Join(capturedHosts, dir, "*.json.gz"))
	if err != nil || len(paths) == 0 {
		panic(fmt.Sprintf("no transcripts under %s/%s: %v", capturedHosts, dir, err))
	}
	sort.Strings(paths)

	reports := make([]nodeprobe.Report, 0, len(paths))
	for i, path := range paths {
		name := filepath.Base(path)
		name = name[:len(name)-len(".json.gz")]
		reports = append(reports, capturedHost(path, name, fleetAddress(i), memory))
	}
	return reports
}

// withStatedGCPLinks gives each disk of a captured GCP fleet the /dev/disk/by-id
// links GCP publishes for it, where the capture recorded none.
//
// It is stated for the reason the memory is. The block fleet was captured
// before the walker read /dev/disk, so its transcripts carry no links, and a
// disk without one has no name a draft can record. GCP names an instance's
// persistent disks persistent-disk-0 (the boot disk), persistent-disk-1, and on,
// in attachment order, and its guest environment publishes each as
// google-<name> and scsi-0Google_PersistentDisk_<name>, a partition with
// -part<n> appended. The order is the kernel's sda, sdb, sdc, which is what an
// instance with only persistent disks enumerates.
func withStatedGCPLinks(reports []nodeprobe.Report) []nodeprobe.Report {
	for i := range reports {
		for j := range reports[i].Devices {
			device := &reports[i].Devices[j]
			if device.StablePath != "" || device.Vendor != "Google" {
				continue
			}
			disk, part := device.Name, ""
			if device.Parent != "" {
				disk, part = device.Parent, "-part"+strings.TrimPrefix(device.Name, device.Parent)
			}
			if len(disk) != 3 || !strings.HasPrefix(disk, "sd") {
				continue
			}
			name := fmt.Sprintf("persistent-disk-%d%s", disk[2]-'a', part)
			device.Links = []string{
				"/dev/disk/by-id/google-" + name,
				"/dev/disk/by-id/scsi-0Google_PersistentDisk_" + name,
			}
			device.StablePath = device.Links[0]
		}
	}
	return reports
}

// fleetAddress is the management address of the worker at this position.
func fleetAddress(index int) string { return fmt.Sprintf("10.10.10.%d", index+1) }

// capturedHost replays one transcript and reads it.
//
// The collect error is passed through as the report's unreadable field rather
// than swallowed or panicked on, because that is what the probe does with it: a
// reading that failed on a real host reaches the operator as a report saying
// so, and a case built from a capture should reach it the same way.
func capturedHost(path, name, address string, memory statedMemory) nodeprobe.Report {
	host, err := transcript.Load(path)
	if err != nil {
		panic(err.Error())
	}

	root, err := os.MkdirTemp("", "discoveryfixtures-host-")
	if err != nil {
		panic(err.Error())
	}
	defer func() { _ = os.RemoveAll(root) }()

	// class/block, which the scan reads, is derived rather than captured: the
	// walker that took these transcripts seeds block/ instead. See
	// transcript.WithClassBlock.
	if err := host.WithClassBlock().Materialize(root); err != nil {
		panic(err.Error())
	}
	if err := writeStatedProc(root, memory); err != nil {
		panic(err.Error())
	}

	hostRoot := transcript.HostRootOf(root)
	inventoryOf, unreadable := inventory.Collect(context.Background(), inventory.Config{
		SysfsRoot: root,
		ProcRoot:  root,
		DevRoot:   transcript.DevRootOf(root),
		// The transcript's own root and nothing outside it. Left unset, the OS
		// reading would take the os-release of whichever machine generated the
		// fixtures, so the committed reports would say what the last reviewer
		// runs. A capture taken before the root section existed carries no
		// os-release, and the reading then fails and the report says so, which
		// is what a probe on a host it could not read also writes.
		HostRoot: hostRoot,
		// The architecture is the capture's where it has one, and stated where
		// it does not, for the reason the memory is stated: uname is a system
		// call and not a tree. Both fleets ran on GCP x86 instances, which is
		// what their captured CPU topology is.
		Machine: func() (string, error) { return statedMachine(host.Machine), nil },
		// What each disk carries is stated blank rather than read, and the two
		// reasons are the same reason. A transcript captures sysfs and not the
		// disks themselves, so there is nothing to read; and the local reader is
		// Linux-only, so a fixture that read would say "this is darwin" or not,
		// depending on who generated it. Blank is what these disks held: the
		// fleet was captured on fresh machines before a cluster took them.
		Prober: blockdev.NewProberWithOpener(capturedDevice(root)),
		// And whether the kernel would hand the device over is stated the same
		// way, for the same two reasons: there is no kernel holding these disks
		// here, and the real question is Linux-only. Free is what they were.
		Exclusive: func(string) error { return nil },
		// And so is which processes hold a device open: a transcript captures
		// no processes, and nothing held these disks when it was taken.
		Openers: func() (map[blockdev.DeviceNumber][]blockdev.Process, error) { return nil, nil },
		// The addresses a host holds are the kernel's to answer over netlink,
		// which a transcript does not capture and a fixture must therefore
		// state. It is the management address of the node object this worker
		// gets, so the two agree the way they do on a machine, and it is a /32
		// because that is how GCP hands an instance its primary address: the
		// subnet is reached through a route rather than through the prefix.
		InterfaceAddresses: func() (map[string][]string, error) {
			return map[string][]string{"eth0": {address + "/32"}}, nil
		},
		// The tags and network identifiers are netlink's too, and these hosts
		// have no VLAN or VXLAN, so the answer is stated as none rather than
		// read from whatever machine regenerates the fixtures.
		InterfaceLinks: func() (map[string]inventory.LinkIdentity, error) { return nil, nil },
		// The LBA formats come from an Identify admin command, which a
		// transcript does not capture and which is Linux-only, so they are
		// stated as none rather than read from the machine generating the
		// fixtures. A namespace with no formats is left out of the report.
		NVMeFormats: func(_ string, nsid atlasnvme.NamespaceID) (atlasnvme.NamespaceFormats, error) {
			return atlasnvme.NamespaceFormats{NSID: nsid, InUse: -1}, nil
		},
	})
	// The paths a device is at on the machine, rather than inside the temporary
	// tree this transcript was replayed in: both are built from DevRoot, and a
	// fixture carrying one reviewer's scratch directory would be rewritten by
	// the next reviewer to carry theirs.
	//
	// The kernel path is rebuilt from the device's name and the links
	// rewritten, because each is a udev link whose own name this does not
	// know — it is whatever the captured machine's udev called it.
	devRoot := transcript.DevRootOf(root)
	for i := range inventoryOf.Devices {
		device := &inventoryOf.Devices[i]
		device.Path = filepath.Join(blockdev.DefaultDevRoot, device.Name)
		if device.StablePath != "" {
			device.StablePath = strings.Replace(
				device.StablePath, devRoot, blockdev.DefaultDevRoot, 1)
		}
		for j, link := range device.Links {
			device.Links[j] = strings.Replace(link, devRoot, blockdev.DefaultDevRoot, 1)
		}
	}

	report := nodeprobe.FromInventory(name, probedAt.Time, inventoryOf, unreadable)
	// A reading that failed names the tree it failed on, and for the same
	// reason as the device paths above, that tree has to be the one the probe
	// would have been given rather than this reviewer's scratch directory.
	for i, sentence := range report.Unreadable {
		report.Unreadable[i] = strings.ReplaceAll(sentence, hostRoot, nodeprobe.HostRootMount)
	}
	// A device that could not be read names the path it was opened at, which
	// was inside the temporary tree as well.
	for i := range report.Devices {
		for j := range report.Devices[i].Rejections {
			rejection := &report.Devices[i].Rejections[j]
			rejection.Detail = strings.ReplaceAll(rejection.Detail, devRoot, blockdev.DefaultDevRoot)
		}
	}
	return report
}

// capturedDevice opens a device of the transcript at root: a whole disk reads
// as zeros, which is a blank disk (see the Prober above), and a partition does
// not open at all.
//
// The partitions are the boot disk's, and blank is not what they held: the
// captured machines booted from them. A transcript carries no partition
// contents, so the honest reading is that none was taken, for the reason the
// mount table below is left empty rather than invented. The disk itself is
// still refused for its partition table, and each partition is refused as
// unreadable rather than proposed as free.
func capturedDevice(root string) blockdev.Opener {
	return func(_ context.Context, dev blockdev.Device) (blockdev.Reader, error) {
		if _, err := os.Stat(filepath.Join(root, "class", "block", dev.Name, "partition")); err == nil {
			return nil, fmt.Errorf("the transcript carries no contents for partition %s", dev.Name)
		}
		return zeroReader{}, nil
	}
}

// zeroReader answers every read with zeros and never fails.
type zeroReader struct{}

func (zeroReader) ReadAt(_ context.Context, p []byte, _ int64) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func (zeroReader) Close() error { return nil }

// writeStatedProc writes the /proc entries the readers want and the transcript
// does not carry: the memory above, and an empty mount table.
//
// The mount table is empty rather than invented. On the machine, the boot disk
// carries the root filesystem and is refused for being mounted as well as for
// carrying a partition table; here only the partition table is left, so the
// disk is refused for one of the two reasons it would really be refused for.
// Writing a mount table naming devices nobody checked would be a fixture
// asserting something about a host that nothing in the capture supports.
// statedMachine is the capture's machine name, or the fleet's where the capture
// was taken before the walker recorded one.
func statedMachine(captured string) string {
	if captured != "" {
		return captured
	}
	return "x86_64"
}

func writeStatedProc(root string, memory statedMemory) error {
	meminfo := fmt.Sprintf(
		"MemTotal:       %d kB\nMemFree:        %d kB\nMemAvailable:   %d kB\n",
		memory.TotalBytes/1024, memory.AvailableBytes/1024, memory.AvailableBytes/1024)
	if err := os.WriteFile(filepath.Join(root, "meminfo"), []byte(meminfo), 0o644); err != nil {
		return fmt.Errorf("write the stated meminfo: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o755); err != nil {
		return fmt.Errorf("create the stated proc self: %w", err)
	}
	if err := os.WriteFile(filepath.Join(root, "self", "mountinfo"), nil, 0o644); err != nil {
		return fmt.Errorf("write the stated mount table: %w", err)
	}
	return nil
}

// capturedNodes is what Kubernetes says about a captured fleet: the names the
// transcripts were taken under, at the addresses their reports hold.
func capturedNodes(reports []nodeprobe.Report) []corev1.Node {
	nodes := make([]corev1.Node, 0, len(reports))
	for i, report := range reports {
		nodes = append(nodes, kubeNode(report.Node, reachableAt(fleetAddress(i))))
	}
	return nodes
}

func hostCases() map[string]Case {
	// n2-standard-16, with the 31 GiB of huge pages the capture recorded
	// already reserved out of its 64.
	nvmeMemory := statedMemory{TotalBytes: 64 * gb, AvailableBytes: 30 * gb}
	// n2-standard-8, the same way: 32 GiB with 15 reserved.
	blockMemory := statedMemory{TotalBytes: 32 * gb, AvailableBytes: 15 * gb}
	// The QEMU worker: 64 GiB, all of it available, because this capture
	// recorded no huge pages reserved at all. It is the one figure of the three
	// that is a round number rather than a machine type's, since the host is
	// somebody's hypervisor and not a catalog entry.
	qemuMemory := statedMemory{TotalBytes: 64 * gb, AvailableBytes: 64 * gb}

	nvmeFleet := capturedFleet("gcp-k3s-nvme", nvmeMemory)
	blockFleet := withStatedGCPLinks(capturedFleet("gcp-k3s-block", blockMemory))
	qemuFleet := capturedFleet("qemu-nvme-with-optical", qemuMemory)

	return map[string]Case{
		"HOST-01": {
			Family:  "host",
			Slug:    "a-captured-nvme-fleet-on-gcp",
			Reports: nvmeFleet,
			Nodes:   capturedNodes(nvmeFleet),
			Note: "The six storage workers of e2e run 35988660084 and the extra worker " +
				"beside them, replayed from sysfs. Each storage worker has one NVMe " +
				"controller exporting two namespaces, a partitioned boot disk on the " +
				"virtio-scsi bus, and sixteen nbd devices; the extra worker has only its " +
				"own boot disk, which is an NVMe namespace. Memory is stated rather than " +
				"captured; see statedMemory. Both captured cases record vcpuCount at the " +
				"API's minimum of 4 on machines of 16 and 8 cores, because these hosts " +
				"place no device on a memory node -- GCP exports no NUMA affinity for " +
				"either bus -- and the sizing reads the cores of the node a device sits " +
				"on. No synthetic case shows it, because every one of them states a " +
				"memory node per device.",
		},
		"HOST-02": {
			Family:   "host",
			Slug:     "a-captured-block-fleet-on-gcp",
			Reports:  blockFleet,
			Nodes:    capturedNodes(blockFleet),
			Discover: blockClass(),
			Note: "The three storage workers of e2e run 35975993533 and the extra worker " +
				"beside them. Each storage worker has two unpartitioned virtio disks " +
				"beside a partitioned boot disk and no NVMe at all, which is the fleet " +
				"the block class exists for. The capture predates the walker reading " +
				"/dev/disk, so the by-id links GCP publishes are stated; see " +
				"withStatedGCPLinks.",
		},
		"HOST-03": {
			Family:   "host",
			Slug:     "a-captured-qemu-worker-with-an-optical-drive",
			Reports:  qemuFleet,
			Nodes:    capturedNodes(qemuFleet),
			Discover: blockClass(),
			Note: "One worker off a QEMU host rather than a cloud one, and the family's " +
				"smallest fleet. It carries two devices no cloud image presents, and each " +
				"is why it is here. Its two Samsung 1.92 TB NVMe disks are the case for " +
				"the block class taking local NVMe: the classes are not disjoint sets of " +
				"hardware, and a machine whose only real storage is NVMe has to be " +
				"deployable as logical block devices. Its QEMU DVD-ROM is the case for " +
				"refusing a removable device: with install media in it the drive reports " +
				"a whole disk of 924 MB on the SATA bus and reads as blank, so every " +
				"other ground admits it. Beside them are a partitioned virtio boot disk " +
				"and sixteen nbd devices. Memory is stated rather than captured; see " +
				"statedMemory.",
		},
		"HOST-04": {
			Family:  "host",
			Slug:    "a-captured-qemu-worker-filtered-by-slot",
			Reports: qemuFleet,
			Nodes:   capturedNodes(qemuFleet),
			Discover: func() *simplyblockv1alpha2.DiscoverSpec {
				spec := blockClass()
				spec.DeviceFilter = &simplyblockv1alpha2.DeviceFilter{
					BlockAllowList: []string{"/dev/disk/by-path/pci-0000:02:00.0-nvme-1"},
				}
				return spec
			}(),
			Note: "The QEMU worker of HOST-03 with an allow list naming one of its two " +
				"NVMe disks by its by-path link, the name an administrator reads off " +
				"`ls -l /dev/disk/by-path` on a virtual machine. The draft proposes that " +
				"disk alone and still names it by its by-id link, which ranks above the " +
				"slot: a slot is recorded only for a disk with no other link.",
		},
	}
}
