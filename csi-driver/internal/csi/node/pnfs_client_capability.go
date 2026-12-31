// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether this node's NFS client can open the device a pNFS SCSI layout
// names: the probe that asks the kernel for its layout client, and the node
// label that publishes the answer (design-pnfs-rwx.md §7.3).
//
// The client looks the device up under /dev/disk/by-id with name prefixes
// compiled into blocklayoutdriver, and the node plugin links the device under
// nvme-eui. and wwn-0x (pnfs.go). Every kernel with the SCSI layout tries
// wwn-0x, so a node whose kernel has the layout client at all can open the
// device, and one without it sends every byte of every pNFS volume through the
// metadata server with nothing failing to say so.
//
// The controller pins every new pNFS volume to nodes labeled true, so a node
// left unlabeled or wrongly labeled false keeps those volumes' pods Pending.
// Two rules follow. The label is false only when the kernel is known to lack
// the layout client: a kernel nothing could be read about is labeled true and
// reported, because its I/O at worst goes through the metadata server, which
// is what every node did before the pin. And the label is retried until it
// lands, rather than tried once at start like the VDO label, whose volumes
// are opt-in.

package node

import (
	"context"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/klog"

	"github.com/simplyblock/atlas/inventory"
	"github.com/simplyblock/atlas/kube"
)

// pnfsLabelRetryInterval is the first wait before a failed label patch is
// tried again. Each further failure doubles it, up to pnfsLabelRetryCap.
var pnfsLabelRetryInterval = time.Second

// pnfsLabelRetryCap bounds the wait between two label patches.
const pnfsLabelRetryCap = time.Minute

// AdvertisePNFSClientCapability asks this node's kernel for the pNFS layout
// client and sets nodeName's pnfs-client-capable label to match, retrying the
// label until it lands or ctx ends.
func AdvertisePNFSClientCapability(ctx context.Context, kubeClient kubernetes.Interface, nodeName string) error {
	return advertisePNFSClientCapabilityFrom(ctx, kubeClient, nodeName, inventory.Config{})
}

// advertisePNFSClientCapability is AdvertisePNFSClientCapability over a host
// whose /proc, /sys, and module directories are under root.
func advertisePNFSClientCapability(
	ctx context.Context, kubeClient kubernetes.Interface, nodeName, root string,
) error {
	return advertisePNFSClientCapabilityFrom(ctx, kubeClient, nodeName, hostUnder(root))
}

func advertisePNFSClientCapabilityFrom(
	ctx context.Context, kubeClient kubernetes.Interface, nodeName string, cfg inventory.Config,
) error {
	capable := probePNFSClientIn(nodeName, cfg)
	label := capabilityLabel{
		probe:        "pnfs-client",
		label:        kube.LabelPNFSClientCapable,
		managedBy:    kube.AnnoPNFSClientCapableManagedBy,
		managedValue: kube.AnnoPNFSClientCapableManagedByAutoDetect,
	}
	wait := pnfsLabelRetryInterval
	for {
		err := publishCapability(ctx, kubeClient, nodeName, label, capable)
		if err == nil {
			return nil
		}
		klog.Warningf("pnfs-client probe: node %s not labeled yet, trying again in %s: %v", nodeName, wait, err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		wait = min(2*wait, pnfsLabelRetryCap)
	}
}

// hostUnder is the inventory configuration of a host whose /proc, /sys, and
// module directories are under root.
func hostUnder(root string) inventory.Config {
	return inventory.Config{
		ProcRoot:  root + "/proc",
		SysfsRoot: root + "/sys",
		HostRoot:  root,
	}
}

// probePNFSClientIn reports whether the kernel has the pNFS layout client, and
// logs the evidence. Only a kernel known to lack it answers false.
func probePNFSClientIn(nodeName string, cfg inventory.Config) bool {
	kernel, err := inventory.ReadKernel(cfg)
	if err != nil {
		klog.Infof("pnfs-client probe: node %s: %v", nodeName, err)
	}
	layout := kernel.PNFSBlock
	switch layout.State {
	case inventory.CapabilityAvailable, inventory.CapabilityLoadable:
		klog.Infof("pnfs-client probe: node %s (kernel %s) has the layout client: %s",
			nodeName, kernel.Release, layout.Detail)
		return true
	case inventory.CapabilityAbsent:
		klog.Infof("pnfs-client probe: node %s (kernel %s) has no layout client: %s",
			nodeName, kernel.Release, layout.Detail)
		return false
	}
	klog.Warningf("pnfs-client probe: node %s (kernel %q) could not be read (%s); labeled capable, "+
		"so its pNFS I/O may go through the metadata server rather than its pods staying Pending",
		nodeName, kernel.Release, layout.Detail)
	return true
}
