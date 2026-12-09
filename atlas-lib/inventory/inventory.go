// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A deployment's whole inventory, gathered in one call.
//
// This is the only place a caller has to know about to ask what there is to
// deploy on. The readings come from as many places — the CPU topology, the
// memory, the huge-page pools, the network interfaces, the block devices, the
// host's own os-release, and the Kubernetes API — and a discovery run wants all
// of them before it writes a document, so collecting them separately would
// leave every caller writing the same calls and the same partial-failure
// handling.
//
// All but one are a machine's own and the last is the cluster's, and they are
// gathered together anyway because that is the shape of the answer: a
// ClusterDeploymentConfig states an environment and a set of workers with their
// devices, so a run that produced one half without the other has produced
// nothing reviewable.
//
// The disks are read by the blockdev package rather than here. What a block
// device is, who is using it, and whether it may be handed over is that
// package's subject and needs to open devices where the rest of this one only
// reads attributes. This file composes that reading in; it does not repeat it.
//
// ByNUMANode is the reason the per-node readings exist at all. A storage node
// is pinned to a socket, and it needs its cores, its memory, its NIC, and its
// disks on the same side of the interconnect; the join is what makes that
// answerable before anything is deployed.

package inventory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/discovery"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/pci"
)

const (
	// DefaultSysfsRoot is where the kernel's sysfs is mounted on a host that
	// did not move it.
	DefaultSysfsRoot = "/sys"

	// DefaultProcRoot is the conventional procfs mount point.
	DefaultProcRoot = "/proc"
)

// NUMANodeUnknown is the memory node of a device that sits on no bus, and of
// one whose bus does not say.
//
// It is blockdev's constant rather than a second one with the same value. Both
// packages report it on the same kind of field, and two definitions of one
// kernel sentinel is one definition too many.
const NUMANodeUnknown = blockdev.NUMANodeUnknown

// Config names the trees a reading is taken from, and the two seams the disk
// reading is taken through.
//
// A container inspecting its host mounts that host's /sys, /proc, and /dev
// somewhere of its own choosing, and the three roots are separate fields
// because nothing requires them to sit beside each other.
type Config struct {
	// SysfsRoot is the sysfs mount point, defaulting to DefaultSysfsRoot.
	SysfsRoot string

	// ProcRoot is the procfs mount point, defaulting to DefaultProcRoot.
	ProcRoot string

	// DevRoot is the device-node directory, defaulting to
	// blockdev.DefaultDevRoot. It decides the paths the disks are opened by.
	DevRoot string

	// HostRoot is where the host's root filesystem is mounted, defaulting to
	// DefaultHostRoot. The OS reading is the only one that uses it, and it is
	// the reading a container gets a plausible wrong answer for when it is left
	// alone: every image carries an os-release of its own. See ReadHostOS.
	HostRoot string

	// MountinfoPath is the mount table the disk reading consults, defaulting to
	// this process's own. A collection running in a pod has to point it at the
	// host's, which is PID 1's: a pod has its own mount namespace, so its own
	// table lists none of the host's mounts and every mounted host disk would
	// be reported free. See blockdev.ScanConfig.MountinfoPath.
	MountinfoPath string

	// Prober reads what each block device carries. A nil Prober is the local
	// one, reading devices on this host with the page cache bypassed.
	Prober *blockdev.Prober

	// Exclusive asks the kernel whether it will hand a device over. A nil
	// Exclusive is blockdev.OpenExclusive, the real question against the real
	// kernel.
	Exclusive blockdev.ExclusiveOpener

	// Openers answers which processes hold each block device open. A nil
	// Openers is blockdev.ReadOpeners over ProcRoot, which a collection running
	// in a pod has to point at the host's procfs to see the host's processes.
	Openers blockdev.ProcessReader

	// InterfaceAddresses answers which IP addresses each interface holds. A nil
	// reader is LocalAddresses, this process's own network namespace, which is
	// the host's for a caller running with host networking.
	InterfaceAddresses AddressReader

	// InterfaceLinks answers which VLAN tag or VXLAN network identifier each
	// interface carries. A nil reader is LocalLinks, which asks netlink in this
	// process's own network namespace and has the same caveat as the addresses.
	InterfaceLinks LinkReader

	// Machine answers what hardware the kernel is running on. A nil reader is
	// LocalMachine, the uname of the kernel this process runs under, which is
	// the host's kernel whether or not the process is in a container.
	Machine MachineReader

	// ReclaimControllers hands every NVMe controller a userspace driver holds,
	// and nothing is driving, back to the kernel before the block devices are
	// read.
	//
	// It is how a fleet that has run this product before reports its disks at
	// all. A controller SPDK took presents no block device, so a collection
	// that only looks finds a machine with no storage on it. Off by default,
	// because a collection that changes the machine it came to read is
	// something a caller asks for: the capture tool and anything else
	// inspecting a host it does not own leaves it alone.
	//
	// What a running deployment is driving is never taken. See
	// [pci.ReclaimIdle].
	ReclaimControllers bool

	// ReclaimSettle is how long to wait for the kernel to enumerate the disks
	// behind the controllers it was handed. It is ignored unless
	// ReclaimControllers is set, and a zero value waits DefaultReclaimSettle.
	//
	// A bind returns before the namespaces exist, and reading the disks in that
	// window finds the absence the reclaim was for. A negative value waits not
	// at all, which is what a test against a tree with no kernel behind it
	// wants.
	ReclaimSettle time.Duration

	// NVMeFormats reads the LBA formats of one namespace. A nil reader is
	// nvme.ReadNamespaceFormats, an Identify Namespace admin command against
	// the controller's character device under DevRoot.
	NVMeFormats FormatReader

	// Kubernetes is the cluster half of a collection's sources. The zero value
	// collects no environment, which is what a caller inspecting a machine
	// outside a cluster has.
	Kubernetes KubernetesSources
}

// addresses is the reader to use, defaulted.
func (c Config) addresses() AddressReader {
	if c.InterfaceAddresses != nil {
		return c.InterfaceAddresses
	}
	return LocalAddresses
}

// links is the link-identity reader to use, defaulted.
func (c Config) links() LinkReader {
	if c.InterfaceLinks != nil {
		return c.InterfaceLinks
	}
	return LocalLinks
}

// KubernetesSources is what the environment is concluded from.
//
// Both fields are optional and are read independently: a caller with the nodes
// but no permission to list API groups still gets a conclusion, from the half
// it has. Both being empty is not an error either, and it is the difference
// between Environment.Distribution being empty and being DistributionVanilla.
type KubernetesSources struct {
	// Discovery lists the API groups the server registers, which is the
	// strongest evidence a distribution leaves.
	Discovery discovery.DiscoveryInterface

	// Nodes are the cluster's nodes. A caller inspecting a fleet has listed
	// them already, so they are passed in rather than listed again here.
	Nodes []corev1.Node

	// NetworkAttachments is where the NetworkAttachmentDefinitions are read
	// from. It is separate from Discovery because it needs a client that lists
	// objects and is scoped to a namespace, and because a caller giving it does
	// not thereby ask for the environment: a probe on one worker reads the
	// definitions and leaves the distribution to the run.
	NetworkAttachments NetworkAttachmentSource
}

// sysfs, proc, and dev resolve the roots, so that the zero Config reads the
// live host.
func (c Config) sysfs() string {
	if c.SysfsRoot == "" {
		return DefaultSysfsRoot
	}
	return c.SysfsRoot
}

func (c Config) proc() string {
	if c.ProcRoot == "" {
		return DefaultProcRoot
	}
	return c.ProcRoot
}

func (c Config) dev() string {
	if c.DevRoot == "" {
		return blockdev.DefaultDevRoot
	}
	return c.DevRoot
}

// sysfsPath and procPath join a relative path onto the resolved root.
func (c Config) sysfsPath(elem ...string) string {
	return filepath.Join(append([]string{c.sysfs()}, elem...)...)
}

func (c Config) procPath(elem ...string) string {
	return filepath.Join(append([]string{c.proc()}, elem...)...)
}

// inspector is the disk reading this configuration describes, with the roots
// resolved once so that the block devices are read from the same trees as
// everything else.
func (c Config) inspector() blockdev.Inspector {
	return blockdev.Inspector{
		Config: blockdev.ScanConfig{
			SysfsRoot:     c.sysfs(),
			ProcRoot:      c.proc(),
			DevRoot:       c.dev(),
			MountinfoPath: c.MountinfoPath,
		},
		Prober:    c.Prober,
		Exclusive: c.Exclusive,
		Openers:   c.Openers,
	}
}

// Inventory is one worker's resources, as one value.
//
// It is a snapshot with no handle back to the host, following the convention
// the NVMe package holds to: a stale inventory is re-collected rather than
// refreshed in place.
type Inventory struct {
	// CPU is the machine's processor count and topology, including which CPUs
	// each memory node owns.
	CPU CPU

	// Memory is how much the machine has and how much of it is available,
	// which huge pages alone do not say: a host may have 12 GiB reserved as
	// huge pages and 4 GiB of ordinary memory left, and a storage node needs
	// both.
	Memory Memory

	// HugePages is what has already been allocated, per size and per NUMA node.
	HugePages HugePages

	// Interfaces is every network interface the kernel presents, virtual ones
	// included: which of them is a data NIC is the caller's judgment, and a
	// reading that dropped the others would not let the caller make it.
	Interfaces []Interface

	// Devices is every block device the kernel presents, with the grounds on
	// which each one was refused as backend storage. Refused devices are here
	// too, for the same reason the virtual interfaces are: an administrator has
	// to be able to be told why the disk they expected is not a candidate.
	Devices []blockdev.Candidate

	// NVMeControllers is every NVMe controller on the machine's PCI bus, with
	// the driver that owns each.
	//
	// It is here because the disk reading cannot see all of them. SPDK takes a
	// controller by rebinding it from the kernel's NVMe driver to a
	// userspace-IO one, and from that moment the kernel presents no block
	// device for it: a worker with four such controllers reports no NVMe disks
	// at all. This is what says the disks are there and something else has
	// them.
	NVMeControllers []pci.Device

	// NVMeFormats is the LBA formats each kernel-driven NVMe controller
	// offers, by PCI address. A controller on a userspace driver has no entry:
	// the kernel cannot ask it, and the collection does not take it to ask.
	NVMeFormats []NVMeControllerFormats

	// Reclaimed is the controllers this collection handed back to the kernel,
	// as they were before it did.
	//
	// It is empty unless Config.ReclaimControllers was set. It is reported
	// because the machine keeps the new binding: a collection that changed a
	// host owes its reader the list, and these are the disks that are in
	// Devices only because it did.
	Reclaimed []pci.Device

	// HostOS is the distribution the worker runs and the architecture it runs
	// on. It is the machine's own answer, read from its os-release and its
	// kernel, where Environment is the cluster's.
	HostOS HostOS

	// SANInitiators are the identities a storage array knows the worker by
	// (iSCSI IQN, FC port names, NVMe host NQN), for a cluster whose LUNs the
	// array presents.
	SANInitiators SANInitiators

	// Environment is which Kubernetes distribution the cluster runs, and the
	// markers that said so.
	//
	// Its Distribution is empty when no Kubernetes sources were given, which is
	// not the same as DistributionVanilla: one means nothing was asked, and the
	// other means the cluster was read and carried no distinctive marker.
	Environment Environment

	// NetworkAttachments is the Multus NetworkAttachmentDefinitions the
	// configured namespace holds, which a storage node can be attached through
	// instead of host networking. Its State is empty when no source was given.
	NetworkAttachments NetworkAttachments
}

// AvailableDevices is the block devices that may be handed to a storage
// cluster.
//
// It is the shortcut for the common read, and it is deliberately not what
// Devices holds: a caller that needs to explain a refusal, or that means to
// override one with blockdev.Candidate.OnlyRejectedFor, reads Devices instead.
func (i Inventory) AvailableDevices() []blockdev.Candidate {
	var free []blockdev.Candidate
	for _, device := range i.Devices {
		if device.Available() {
			free = append(free, device)
		}
	}
	return free
}

// ControllersBoundToUserspace is the NVMe controllers a userspace driver owns,
// which are the disks this machine has and the kernel does not present.
//
// A discovery run that found no candidate devices should say whether this is
// empty: no disks and no controllers is a machine with no storage, and no disks
// with four controllers is a machine whose storage something else is already
// driving. They are different answers and only one of them is a surprise.
//
// Whether that something is still running is a separate question, answered per
// controller by [pci.Device.InUse]. Both belong in the refusal, because they
// ask a reviewer for opposite things: reclaim these disks, or leave the machine
// alone.
func (i Inventory) ControllersBoundToUserspace() []pci.Device {
	var taken []pci.Device
	for _, controller := range i.NVMeControllers {
		if controller.BoundToUserspace() {
			taken = append(taken, controller)
		}
	}
	return taken
}

// NUMANodeInventory is everything one memory node has.
type NUMANodeInventory struct {
	// Node is the memory node's id, or NUMANodeUnknown for the entry holding
	// what could not be placed on any node.
	Node int

	// CPUs is the node's share of the host's processors.
	CPUs NUMACPUs

	// Memory is the node's own memory, which is what a storage node pinned
	// here would draw on.
	Memory NUMAMemory

	// HugePages is the node's share of each huge-page pool, ascending by page
	// size. The page size is on the entry, so a caller reading one node's
	// memory does not have to hold the pool it came from.
	HugePages []NUMAHugePagesOfSize

	// Interfaces and Devices are the network interfaces and block devices
	// attached to this node.
	Interfaces []Interface
	Devices    []blockdev.Candidate

	// NVMeControllers is the NVMe controllers on this node, including the ones
	// no block device corresponds to because a userspace driver has them.
	NVMeControllers []pci.Device
}

// NUMAHugePagesOfSize is one node's share of one pool, carrying the page size
// the pool is for.
//
// NUMAHugePages does not carry the size, because it sits inside the pool that
// states it. A per-node rollup has no pool around it, so the size travels with
// the entry rather than being lost.
type NUMAHugePagesOfSize struct {
	NUMAHugePages

	// SizeBytes is the size of one page in the pool this entry came from.
	SizeBytes uint64
}

// AllocatedBytes is how much huge-page memory this entry accounts for.
func (n NUMAHugePagesOfSize) AllocatedBytes() uint64 { return n.Total * n.SizeBytes }

// FreeBytes is how much of it nothing has taken.
func (n NUMAHugePagesOfSize) FreeBytes() uint64 { return n.Free * n.SizeBytes }

// ByNUMANode is the inventory grouped by memory node, ascending, with one final
// entry for what belongs to no node.
//
// That last entry is a finding rather than a fixture: it appears only when
// something could not be placed, and it exists because a rollup that silently
// dropped the unplaceable would read as the whole inventory while missing part
// of it. A bridge and loopback hang off no bus, and so does a disk behind a
// controller whose bus does not report a node.
//
// The nodes come from the CPU reading, which is the one source that enumerates
// them, so a host whose CPU topology could not be read yields the unknown entry
// alone. That is the honest answer: nothing can be placed when there is nowhere
// to place it.
func (i Inventory) ByNUMANode() []NUMANodeInventory {
	byNode := make(map[int]*NUMANodeInventory, len(i.CPU.NUMANodes)+1)
	order := make([]int, 0, len(i.CPU.NUMANodes)+1)

	node := func(id int) *NUMANodeInventory {
		if existing, ok := byNode[id]; ok {
			return existing
		}
		byNode[id] = &NUMANodeInventory{Node: id}
		order = append(order, id)
		return byNode[id]
	}

	for _, cpus := range i.CPU.NUMANodes {
		node(cpus.Node).CPUs = cpus
	}

	for _, share := range i.Memory.NUMANodes {
		node(share.Node).Memory = share
	}

	for _, pool := range i.HugePages.Pools {
		for _, share := range pool.NUMANodes {
			entry := NUMAHugePagesOfSize{NUMAHugePages: share, SizeBytes: pool.SizeBytes}
			target := node(share.Node)
			target.HugePages = append(target.HugePages, entry)
		}
	}

	for _, iface := range i.Interfaces {
		target := node(iface.NUMANode)
		target.Interfaces = append(target.Interfaces, iface)
	}

	for _, device := range i.Devices {
		target := node(device.NUMANode)
		target.Devices = append(target.Devices, device)
	}

	for _, controller := range i.NVMeControllers {
		target := node(controller.NUMANode)
		target.NVMeControllers = append(target.NVMeControllers, controller)
	}

	// Ascending by node, with the unknown entry last: it is not a node, and a
	// caller walking the list expects the real ones first. Its id is negative,
	// so it has to be moved rather than sorted into place.
	slices.Sort(order)
	if len(order) > 0 && order[0] == NUMANodeUnknown {
		order = append(order[1:], NUMANodeUnknown)
	}

	nodes := make([]NUMANodeInventory, 0, len(order))
	for _, id := range order {
		entry := *byNode[id]
		slices.SortFunc(entry.HugePages, func(a, b NUMAHugePagesOfSize) int {
			return cmp.Compare(a.SizeBytes, b.SizeBytes)
		})
		nodes = append(nodes, entry)
	}
	return nodes
}

// Collect reads all of them, and returns what it could read beside what it
// could not.
//
// The error joins every reader that failed, so a caller inspecting twenty
// workers can record the failure against the one worker and keep the rest of
// its inventory. The returned Inventory is populated for the readers that
// succeeded whatever the error says, which is why the error is not a reason to
// discard it.
//
// A device that could not be read is not one of those failures. The disk
// reading returns every device with the grounds it was refused on, and "its
// content could not be established" is one of those grounds: it belongs on the
// device rather than on the collection, because the other nineteen disks are
// still readable.
func Collect(ctx context.Context, cfg Config) (Inventory, error) {
	var inv Inventory
	var errs []error

	cpu, err := ReadCPU(cfg)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the CPU topology: %w", err))
	}
	inv.CPU = cpu

	memory, err := ReadMemory(cfg)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the memory: %w", err))
	}
	inv.Memory = memory

	pages, err := ReadHugePages(cfg)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the huge pages: %w", err))
	}
	inv.HugePages = pages

	hostOS, err := ReadHostOS(cfg)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the host OS: %w", err))
	}
	hostOS.Kernel, err = ReadKernel(cfg)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the kernel: %w", err))
	}
	inv.HostOS = hostOS

	initiators, err := ReadSANInitiators(cfg)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the SAN initiators: %w", err))
	}
	inv.SANInitiators = initiators

	ifaces, err := ReadInterfaces(cfg)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the network interfaces: %w", err))
	}
	inv.Interfaces = ifaces

	// The bus is read before the disks, and not only because the reclaim has to
	// happen first. The controllers are what says a machine reporting no disks
	// is full of them, and the reclaim is what turns that statement into a disk
	// the reading can answer questions about.
	pciCfg := pci.Config{
		SysfsRoot: cfg.sysfs(),
		ProcRoot:  cfg.proc(),
		DevRoot:   cfg.dev(),
	}
	controllers, err := pci.Scan(pciCfg)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the PCI controllers: %w", err))
	}
	// Which driver is bound comes from sysfs and whether anything is driving it
	// comes from the process table, and the second is the one that says whether
	// a controller can be reclaimed. A failure to answer it is recorded rather
	// than defaulted, because an unchecked controller and an idle one are
	// indistinguishable once the error is dropped.
	checked, err := pci.CheckHolders(pciCfg, pci.NVMeControllers(controllers))
	if err != nil {
		errs = append(errs, err)
	}

	if cfg.ReclaimControllers {
		reclaimed, err := pci.ReclaimIdle(pciCfg, checked)
		if err != nil {
			// A controller that could not be handed back is reported and the
			// rest are still taken: one machine's refusal is not a reason to
			// read none of the disks the others just presented.
			errs = append(errs, err)
		}
		inv.Reclaimed = reclaimed

		if len(reclaimed) > 0 {
			waitForReclaimed(cfg.sysfs(), reclaimed, cfg.reclaimSettle())
			// The scan is stale the moment a controller changes hands, and the
			// driver it is on now is the fact a reader checks the reclaim by.
			if rescanned, err := pci.Scan(pciCfg); err == nil {
				if rechecked, err := pci.CheckHolders(pciCfg, pci.NVMeControllers(rescanned)); err == nil {
					checked = rechecked
				}
			}
		}
	}
	inv.NVMeControllers = checked

	// After the reclaim, so a controller handed back is asked too.
	formats, err := ReadNVMeFormats(cfg, checked)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the NVMe LBA formats: %w", err))
	}
	inv.NVMeFormats = formats

	devices, err := cfg.inspector().Candidates(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the block devices: %w", err))
	}
	inv.Devices = devices

	if cfg.Kubernetes.Discovery != nil || len(cfg.Kubernetes.Nodes) > 0 {
		env, err := CollectEnvironment(ctx, cfg.Kubernetes.Discovery, cfg.Kubernetes.Nodes)
		if err != nil {
			errs = append(errs, fmt.Errorf("read the Kubernetes environment: %w", err))
		}
		inv.Environment = env
	}

	// An unread list is recorded on the reading and joined here as well, so a
	// caller that only looks at the error still learns the attachments are
	// missing from the answer.
	if cfg.Kubernetes.NetworkAttachments.configured() {
		inv.NetworkAttachments = CollectNetworkAttachments(ctx, cfg.Kubernetes.NetworkAttachments)
		if inv.NetworkAttachments.State == NetworkAttachmentsUnread {
			errs = append(errs, fmt.Errorf("read the network attachments: %s", inv.NetworkAttachments.Detail))
		}
	}

	return inv, errors.Join(errs...)
}
