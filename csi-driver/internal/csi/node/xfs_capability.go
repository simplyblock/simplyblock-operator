// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether this node's kernel mounts XFS with the largest block a volume is
// formatted with: the probe, and the node label that publishes the answer.
//
// The controller formats new volumes with 8 KiB or 16 KiB blocks only when every
// node says yes, and pins them to such nodes (controller/xfsblocks.go). It
// follows the VDO probe in capability.go: probe once at start, publish a label,
// and leave a hand-set label alone.

package node

import (
	"context"

	"k8s.io/client-go/kubernetes"
	"k8s.io/klog"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/xfs"
)

// AdvertiseXFSLargeBlockCapability sets nodeName's xfs-large-block-capable label
// from the running kernel. Runs once at process start: a new kernel needs a
// reboot, which restarts the plugin.
func AdvertiseXFSLargeBlockCapability(
	ctx context.Context, kubeClient kubernetes.Interface, nodeName string,
) error {
	return advertiseXFSLargeBlockCapability(ctx, kubeClient, nodeName, xfs.HostKernel)
}

func advertiseXFSLargeBlockCapability(
	ctx context.Context, kubeClient kubernetes.Interface, nodeName string, probe func() (xfs.Kernel, error),
) error {
	capable := false
	if kernel, err := probe(); err != nil {
		klog.Warningf("xfs probe: node %s: %v", nodeName, err)
	} else {
		capable = kernel.MaxBlockBytes() >= xfs.LargestStripeBytes
		klog.Infof("xfs probe: node %s runs kernel %d.%d with %d-byte pages (transparent huge pages: %t) "+
			"and mounts XFS blocks of up to %d bytes",
			nodeName, kernel.Major, kernel.Minor, kernel.PageBytes, kernel.HugePages, kernel.MaxBlockBytes())
	}
	return publishCapability(ctx, kubeClient, nodeName, capabilityLabel{
		probe:        "xfs",
		label:        kube.LabelXFSLargeBlockCapable,
		managedBy:    kube.AnnoXFSLargeBlockCapableManagedBy,
		managedValue: kube.AnnoXFSLargeBlockCapableManagedByAutoDetect,
	}, capable)
}
