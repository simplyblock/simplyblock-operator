// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Turning what atlas/inventory read into what the probe reports.
//
// It is a translation and nothing more: no filtering, no judgment, and no
// device dropped. A discovery run's device filter is applied by the operator
// that holds the whole fleet's reports, not here, because the filter is an
// input to the run and the report is the evidence the run rests on. A probe
// that had already narrowed its answer would leave an administrator reading a
// narrowed report that never said what it left out.

package nodeprobe

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/inventory"
	"github.com/simplyblock/atlas/nvme"
	"github.com/simplyblock/atlas/pci"
)

// FromInventory renders a collected inventory as the report for one node.
//
// The error is the one Collect returned beside the inventory, and it belongs in
// the report rather than replacing it: what a partial collection produced is
// still what the worker has, and the failures are recorded so a reviewer knows
// which part of the answer is missing.
func FromInventory(node string, at time.Time, inv inventory.Inventory, unreadable error) Report {
	return Report{
		Version:            ReportVersion,
		Node:               node,
		ProbedAt:           metav1.NewTime(at),
		CPU:                cpuOf(inv.CPU),
		Memory:             memoryOf(inv.Memory),
		HugePages:          hugePagesOf(inv.HugePages),
		Interfaces:         interfacesOf(inv.Interfaces),
		Devices:            devicesOf(inv.Devices),
		NVMeControllers:    controllersOf(inv.NVMeControllers, inv.NVMeFormats),
		Reclaimed:          controllersOf(inv.Reclaimed, nil),
		HostOS:             hostOSOf(inv.HostOS),
		SANInitiators:      sanInitiatorsOf(inv.SANInitiators),
		NetworkAttachments: networkAttachmentsOf(inv.NetworkAttachments),
		Unreadable:         sentences(unreadable),
	}
}

// sanInitiatorsOf renders the initiators, or nothing for a worker with none.
func sanInitiatorsOf(in inventory.SANInitiators) *SANInitiators {
	if in.ISCSIIQN == "" && len(in.FCWWPNs) == 0 && in.NVMeHostNQN == "" {
		return nil
	}
	return &SANInitiators{
		ISCSIIQN:    in.ISCSIIQN,
		FCWWPNs:     append([]string(nil), in.FCWWPNs...),
		NVMeHostNQN: in.NVMeHostNQN,
	}
}

// networkAttachmentsOf renders the definitions, or nothing for a collection
// that was given no cluster to read them from.
func networkAttachmentsOf(attachments inventory.NetworkAttachments) *NetworkAttachments {
	if attachments.State == "" {
		return nil
	}
	out := &NetworkAttachments{
		State:     string(attachments.State),
		Detail:    attachments.Detail,
		Namespace: attachments.Namespace,
	}
	for _, definition := range attachments.Definitions {
		out.Definitions = append(out.Definitions, NetworkAttachment{
			Namespace:     definition.Namespace,
			Name:          definition.Name,
			Type:          definition.Config.Type,
			HostInterface: definition.Config.HostInterface,
			PCIAddress:    definition.Config.PCIAddress,
			Mode:          definition.Config.Mode,
			IPAM:          definition.Config.IPAM,
			ResourceName:  definition.ResourceName,
			Problem:       definition.Config.Problem,
		})
	}
	return out
}

// hostOSOf renders the OS reading, which is five strings and no judgment:
// whether a distribution is supported is the operator's question and not the
// probe's.
func hostOSOf(os inventory.HostOS) HostOS {
	return HostOS{
		Distro:       string(os.Distro),
		Family:       string(os.Family),
		Version:      os.Version,
		PrettyName:   os.PrettyName,
		Architecture: os.Architecture,
		Kernel: Kernel{
			Release:       os.Kernel.Release,
			Version:       kernelVersionOf(os.Kernel.Version),
			NVMeMultipath: Fact{State: string(os.Kernel.NVMeMultipath.State), Detail: os.Kernel.NVMeMultipath.Detail},
			KVM:           capabilityOf(os.Kernel.KVM),
			TUN:           capabilityOf(os.Kernel.TUN),
			PNFSBlock:     capabilityOf(os.Kernel.PNFSBlock),
		},
	}
}

// kernelVersionOf is the kernel version in the report, or nil for one that was
// not read.
func kernelVersionOf(version inventory.KernelVersion) *KernelVersion {
	if version == (inventory.KernelVersion{}) {
		return nil
	}
	return &KernelVersion{Major: version.Major, Minor: version.Minor, Patch: version.Patch}
}

// capabilityOf is one optional kernel capability in the report's vocabulary.
func capabilityOf(capability inventory.Capability) Fact {
	return Fact{State: string(capability.State), Detail: capability.Detail}
}

func cpuOf(cpu inventory.CPU) CPU {
	out := CPU{
		OnlineCPUs:     cpu.OnlineCount,
		OfflineCPUs:    cpu.OfflineCount,
		PhysicalCores:  cpu.PhysicalCores,
		Sockets:        cpu.Sockets,
		ThreadsPerCore: cpu.ThreadsPerCore,
		HyperThreading: cpu.HyperThreading,
	}
	for _, node := range cpu.NUMANodes {
		out.NUMANodes = append(out.NUMANodes, NUMACPUs{
			Node:          node.Node,
			OnlineCPUs:    node.OnlineCPUs,
			PhysicalCores: node.PhysicalCores,
		})
	}
	return out
}

func memoryOf(memory inventory.Memory) Memory {
	out := Memory{
		TotalBytes:     memory.TotalBytes,
		FreeBytes:      memory.FreeBytes,
		AvailableBytes: memory.AvailableBytes,
		HugePagesBytes: memory.HugePagesBytes,
		SwapTotalBytes: memory.SwapTotalBytes,
		SwapFreeBytes:  memory.SwapFreeBytes,
	}
	for _, node := range memory.NUMANodes {
		out.NUMANodes = append(out.NUMANodes, NUMAMemory{
			Node: node.Node, TotalBytes: node.TotalBytes, FreeBytes: node.FreeBytes,
		})
	}
	return out
}

func hugePagesOf(pages inventory.HugePages) []HugePagePool {
	out := make([]HugePagePool, 0, len(pages.Pools))
	for _, pool := range pages.Pools {
		entry := HugePagePool{SizeBytes: pool.SizeBytes, Total: pool.Total, Free: pool.Free}
		for _, share := range pool.NUMANodes {
			entry.NUMANodes = append(entry.NUMANodes, NUMAHugePages{
				Node: share.Node, Total: share.Total, Free: share.Free,
			})
		}
		out = append(out, entry)
	}
	return out
}

func interfacesOf(ifaces []inventory.Interface) []Interface {
	out := make([]Interface, 0, len(ifaces))
	for _, iface := range ifaces {
		out = append(out, Interface{
			Name:       iface.Name,
			MACAddress: iface.MACAddress,
			SpeedMbps:  iface.SpeedMbps,
			MTU:        iface.MTU,
			State:      string(iface.OperState),
			Driver:     iface.Driver,
			PCIAddress: iface.PCIAddress,
			NUMANode:   iface.NUMANode,
			Virtual:    iface.Virtual,
			Peered:     iface.Peered,
			Loopback:   iface.Loopback,
			Bridge:     iface.Bridge,
			Kind:       string(iface.Kind),
			Lower:      iface.Lower,
			Upper:      iface.Upper,
			VLAN:       vlanOf(iface.VLAN),
			VXLAN:      vxlanOf(iface.VXLAN),
			Addresses:  iface.Addresses,
		})
	}
	return out
}

func vlanOf(tag *inventory.VLANTag) *VLAN {
	if tag == nil {
		return nil
	}
	return &VLAN{ID: tag.ID, Protocol: tag.Protocol}
}

func vxlanOf(overlay *inventory.VXLANOverlay) *VXLAN {
	if overlay == nil {
		return nil
	}
	return &VXLAN{VNI: overlay.VNI}
}

func devicesOf(candidates []blockdev.Candidate) []Device {
	out := make([]Device, 0, len(candidates))
	for _, c := range candidates {
		device := Device{
			Name:       c.Name,
			Path:       c.Path,
			StablePath: c.StablePath,
			Links:      c.Links,
			PCIAddress: c.PCIAddress,
			SizeBytes:  c.SizeBytes,
			Kind:       string(c.Kind),
			Transport:  string(c.Transport),
			Parent:     c.Parent,
			Vendor:     c.Vendor,
			Model:      c.Model,
			Serial:     c.Serial,
			Rotational: c.Rotational,
			// The geometry: the block size, and the atomic write units carried
			// as the scan read them, nil included (see Device).
			LogicalBlockSize:        c.LogicalBlockSize,
			AtomicWriteUnitMaxBytes: c.AtomicWriteUnitMaxBytes,
			AtomicWriteUnitMinBytes: c.AtomicWriteUnitMinBytes,
			NUMANode:                c.NUMANode,
			SubsystemNQN:            c.SubsystemNQN,
			HostDriver:              c.HostDriver,
			HardwareRAID:            hardwareRAIDOf(c.HardwareRAID),
			Available:               c.Available(),
			ContentType:             c.Reading.Type,
		}
		// A device refused before anything was opened carries ContentUnknown,
		// and the report leaves the field empty rather than writing "Unknown":
		// an absent reading is what happened, and a named one would read as a
		// device that was checked.
		if c.Reading.Content != blockdev.ContentUnknown {
			device.Content = c.Reading.Content.String()
		}
		for _, rejection := range c.Rejections {
			device.Rejections = append(device.Rejections, Rejection{
				Reason: string(rejection.Reason),
				Detail: rejection.Detail,
			})
		}
		out = append(out, device)
	}
	return out
}

// hardwareRAIDOf renders a RAID controller's finding, and nothing for a device
// no controller said anything about.
func hardwareRAIDOf(raid blockdev.HardwareRAID) *HardwareRAID {
	if raid.Finding == blockdev.HardwareRAIDNone {
		return nil
	}
	return &HardwareRAID{Finding: string(raid.Finding), Level: raid.Level, Evidence: raid.Evidence}
}

// controllersOf renders the controllers, each with the LBA formats read from
// it. The formats are joined by PCI address, which is the key both readings
// share.
func controllersOf(devices []pci.Device, formats []inventory.NVMeControllerFormats) []Controller {
	byAddress := make(map[string][]NamespaceFormats, len(formats))
	for _, controller := range formats {
		for _, namespace := range controller.Namespaces {
			// A namespace with no formats says nothing a reader can use.
			if len(namespace.Formats) == 0 {
				continue
			}
			byAddress[controller.Address] = append(byAddress[controller.Address], namespaceFormatsOf(namespace))
		}
	}

	out := make([]Controller, 0, len(devices))
	for _, device := range devices {
		out = append(out, Controller{
			Address:    device.Address,
			Driver:     device.Driver,
			Vendor:     device.Vendor,
			Product:    device.Product,
			NUMANode:   device.NUMANode,
			InUse:      device.InUse,
			LBAFormats: byAddress[device.Address],
		})
	}
	return out
}

// namespaceFormatsOf renders one namespace's formats. The broadcast NSID
// becomes Common, because 4294967295 in a report reads as a namespace.
func namespaceFormatsOf(namespace nvme.NamespaceFormats) NamespaceFormats {
	out := NamespaceFormats{
		Formats:          make([]LBAFormat, 0, len(namespace.Formats)),
		ExtendedMetadata: namespace.ExtendedMetadata,
	}
	if namespace.NSID == nvme.NSIDAll {
		out.Common = true
	} else {
		out.NSID = uint32(namespace.NSID)
	}
	if namespace.InUse >= 0 {
		current := namespace.InUse
		out.Current = &current
	}
	for _, format := range namespace.Formats {
		out.Formats = append(out.Formats, LBAFormat{
			Index:               format.Index,
			DataSize:            format.DataSize,
			MetadataSize:        format.MetadataSize,
			RelativePerformance: format.RelativePerformance.String(),
		})
	}
	if a := namespace.PowerFailAtomicity; a != nil {
		out.PowerFailAtomicity = &PowerFailAtomicity{
			NamespaceSpecific: a.NamespaceSpecific,
			NamespaceBlocks:   a.NamespaceBlocks,
			ControllerBlocks:  a.ControllerBlocks,
			BoundaryBlocks:    a.BoundaryBlocks,
			BoundaryOffset:    a.BoundaryOffset,
		}
	}
	return out
}

// sentences flattens the error Collect joins into one entry per reader that
// failed.
//
// errors.Join builds a tree, so this walks it: a caller reading the joined
// Error() string would get one blob with embedded newlines, and the report says
// what could not be read as a list because that is what it is.
func sentences(err error) []string {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var out []string
		for _, inner := range joined.Unwrap() {
			out = append(out, sentences(inner)...)
		}
		return out
	}
	return []string{err.Error()}
}

// Summary is the one line the probe logs when it is done, so that a
// kubectl logs of a finished Job says what it found without anybody parsing
// JSON.
// orUnknown is what a summary prints for a reading that was not taken, so that
// a line with a blank in it says which blank it is.
func orUnknown(value, unknown string) string {
	if value == "" {
		return unknown
	}
	return value
}

func Summary(report Report) string {
	return fmt.Sprintf(
		"node %s: %s on %s, %d of %d block devices free, %d online CPUs over %d cores (hyperthreading %v), "+
			"%d MiB of %d MiB memory available, %d MiB of huge pages, %d interfaces, %d NVMe controllers bound to a userspace "+
			"driver, %d readings unavailable",
		report.Node,
		orUnknown(report.HostOS.PrettyName, "an unknown OS"),
		orUnknown(report.HostOS.Architecture, "an unknown architecture"),
		len(report.AvailableDevices()), len(report.Devices),
		report.CPU.OnlineCPUs, report.CPU.PhysicalCores, report.CPU.HyperThreading,
		report.Memory.AvailableBytes>>20, report.Memory.TotalBytes>>20,
		report.HugePageBytes()>>20,
		len(report.Interfaces),
		len(report.ControllersBoundToUserspace()),
		len(report.Unreadable),
	)
}
