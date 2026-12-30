// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The XFS layout of a new volume: which filesystems CreateVolume accepts, the
// erasure-coding stripe the filesystem is aligned to, and whether its blocks are
// as large as that stripe.
//
// A filesystem whose block is the stripe writes whole stripes and spares the
// storage nodes the parity read-modify-write of a partial one. Such a volume
// mounts only on a kernel that supports the block size, and a filesystem keeps
// its block size for life. So the decision is made once, here, for the whole
// Kubernetes cluster: large blocks need every node running the driver to report
// the capability (node/xfs_capability.go), and the volume is then pinned to
// nodes that do. A node with an older kernel that joins later leaves a pod
// Pending rather than failing its mount.

package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/xfs"

	"github.com/simplyblock/csi-driver/internal/clusters"
	"github.com/simplyblock/csi-driver/internal/controlplane"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

// fsTypeXFS is the filesystem a volume is formatted with.
const fsTypeXFS = "xfs"

// xfsLargeBlockCapable is the label value of a node that mounts large blocks.
const xfsLargeBlockCapable = "true"

// refuseFilesystem refuses a filesystem the driver does not create.
//
// ext4 is accepted next to a content source, because the volume then already
// carries a filesystem and nothing is formatted: it is the way to restore a
// snapshot of a volume formatted before ext4 was dropped.
func refuseFilesystem(req *csi.CreateVolumeRequest) error {
	for _, c := range req.GetVolumeCapabilities() {
		switch fsType := c.GetMount().GetFsType(); fsType {
		case "", fsTypeXFS, pnfsFSType:
		case "ext4":
			if req.GetVolumeContentSource() == nil {
				return status.Errorf(codes.InvalidArgument,
					"%s %q is no longer supported for new volumes: use a class with %q or %q. "+
						"Existing ext4 volumes keep working, and their snapshots and clones can still be restored as ext4",
					fsTypeParameter, fsType, fsTypeXFS, pnfsFSType)
			}
		default:
			return status.Errorf(codes.InvalidArgument,
				"%s %q is not supported: use %q or %q", fsTypeParameter, fsType, fsTypeXFS, pnfsFSType)
		}
	}
	return nil
}

// largeBlocksAllowed reads the class's xfs_block_size: whether blocks larger
// than 4 KiB may be used at all.
func largeBlocksAllowed(params map[string]string) (bool, error) {
	switch value := strings.ToLower(strings.TrimSpace(params[kube.ParamXFSBlockSize])); value {
	case "", kube.XFSBlockSizeAuto:
		return true, nil
	case kube.XFSBlockSize4K:
		return false, nil
	default:
		return false, status.Errorf(codes.InvalidArgument, "%s is %q, and it is either %q or %q",
			kube.ParamXFSBlockSize, value, kube.XFSBlockSizeAuto, kube.XFSBlockSize4K)
	}
}

// setXFSLayout writes the layout of the volume's filesystem into its context,
// for the node to format it with, and reports whether the volume has to be
// pinned to nodes that mount large blocks.
//
// It never fails the create: whatever cannot be read is logged and answered with
// 4 KiB blocks, which every node mounts.
func (cs *Server) setXFSLayout(
	ctx context.Context, req *csi.CreateVolumeRequest, client *controlplane.ClusterClient, vol *csi.Volume,
) (pin bool) {
	vc := vol.GetVolumeContext()
	// The context starts out as the class's parameters, and these two are not
	// the class's to state.
	delete(vc, csicommon.CtxECStripeBytes)
	delete(vc, csicommon.CtxXFSBlockBytes)

	if !formatsXFS(req) {
		return false
	}
	if source := cs.sourceContext(ctx, req.GetVolumeContentSource()); source != nil {
		return copyXFSLayout(vc, source)
	}

	stripe, err := volumeStripe(ctx, client, vol.GetVolumeId())
	if err != nil {
		klog.Warningf("volume %s: %v; its filesystem gets %d-byte blocks and the default alignment",
			vol.GetVolumeId(), err, xfs.DefaultBlockBytes)
		return false
	}

	block := int64(xfs.DefaultBlockBytes)
	if stripe > block && mayUseBlock(req.GetParameters(), stripe) {
		if err := cs.everyNodeMountsLargeBlocks(ctx); err != nil {
			klog.Infof("volume %s: %d-byte XFS blocks aligned to its %d-byte stripe rather than blocks of that size: %v",
				vol.GetVolumeId(), block, stripe, err)
		} else {
			block = stripe
		}
	}
	vc[csicommon.CtxECStripeBytes] = strconv.FormatInt(stripe, 10)
	vc[csicommon.CtxXFSBlockBytes] = strconv.FormatInt(block, 10)
	return block > xfs.DefaultBlockBytes
}

// formatsXFS reports whether the request is for a volume whose filesystem sits
// on the erasure-coded device and is, or will be, XFS. VDO relocates the blocks
// written to it, so nothing above it can be laid out for the stripe.
func formatsXFS(req *csi.CreateVolumeRequest) bool {
	if key, _ := vdoCapableSegment(req); key != "" {
		return false
	}
	for _, c := range req.GetVolumeCapabilities() {
		if c.GetMount() != nil {
			fsType := c.GetMount().GetFsType()
			return fsType == "" || fsType == fsTypeXFS
		}
	}
	return false
}

// mayUseBlock reports whether the class leaves room for blocks of the given
// size. A class that states its own xfs_su or xfs_sw chose a layout, which is
// kept. On a striped volume, where those two are not read, the block has to
// divide the chunk each member takes.
func mayUseBlock(params map[string]string, block int64) bool {
	if allowed, err := largeBlocksAllowed(params); err != nil || !allowed {
		return false
	}
	if spec, err := parseStripeSpec(params); err == nil && spec.striped() {
		return spec.chunkBytes%block == 0
	}
	return params["xfs_su"] == "" && params["xfs_sw"] == ""
}

// volumeStripe is the erasure-coding stripe of a volume. It is asked of the
// control plane rather than read from the class, whose distr_ndcs parameter may
// be stale or missing: a class's parameters are immutable.
func volumeStripe(ctx context.Context, client *controlplane.ClusterClient, volumeID string) (int64, error) {
	handle, err := csicommon.ParseVolumeHandle(volumeID)
	if err != nil {
		return 0, err
	}
	ndcs, err := client.DataChunks(ctx, handle.VolumeID)
	if err != nil {
		return 0, fmt.Errorf("its data chunk count cannot be read: %w", err)
	}
	stripe, ok := xfs.StripeBytes(ndcs)
	if !ok {
		return 0, fmt.Errorf("the control plane reports %d data chunks, and 1, 2, and 4 are known", ndcs)
	}
	return stripe, nil
}

// everyNodeMountsLargeBlocks answers nil when every node running this driver
// carries the capability label, and otherwise what speaks against it.
func (cs *Server) everyNodeMountsLargeBlocks(ctx context.Context) error {
	if cs.kubeClient == nil {
		return fmt.Errorf("the nodes cannot be read without a Kubernetes client")
	}
	csiNodes, err := cs.kubeClient.StorageV1().CSINodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the CSI nodes: %w", err)
	}
	nodes, err := cs.kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	capable := make(map[string]bool, len(nodes.Items))
	for i := range nodes.Items {
		capable[nodes.Items[i].Name] = nodes.Items[i].Labels[kube.LabelXFSLargeBlockCapable] == xfsLargeBlockCapable
	}

	running := 0
	for i := range csiNodes.Items {
		for _, driver := range csiNodes.Items[i].Spec.Drivers {
			if driver.Name != cs.Driver.GetName() {
				continue
			}
			running++
			if !capable[csiNodes.Items[i].Name] {
				return fmt.Errorf("node %s is not labeled %s=%s",
					csiNodes.Items[i].Name, kube.LabelXFSLargeBlockCapable, xfsLargeBlockCapable)
			}
		}
	}
	if running == 0 {
		return fmt.Errorf("no node runs %s", cs.Driver.GetName())
	}
	return nil
}

// copyXFSLayout gives a clone the layout of the filesystem it is made of.
func copyXFSLayout(vc, source map[string]string) (pin bool) {
	block, err := strconv.ParseInt(source[csicommon.CtxXFSBlockBytes], 10, 64)
	if err != nil {
		// A volume from before the layout was recorded has 4 KiB blocks.
		return false
	}
	vc[csicommon.CtxXFSBlockBytes] = source[csicommon.CtxXFSBlockBytes]
	vc[csicommon.CtxECStripeBytes] = source[csicommon.CtxECStripeBytes]
	return block > xfs.DefaultBlockBytes
}

// sourceContext is the volume context of the volume a clone or a restore is
// made of, read from its PersistentVolume, and nil when there is no source or
// its PersistentVolume is not found, because the source was deleted or lived in
// another Kubernetes cluster. The clone is then laid out as a new volume is,
// which only decides where it may run: a node refuses a block size its kernel
// cannot mount by name (mount.FilesystemOperations.Mount).
func (cs *Server) sourceContext(ctx context.Context, source *csi.VolumeContentSource) map[string]string {
	if source == nil || cs.kubeClient == nil {
		return nil
	}
	lvolID, err := sourceVolumeID(ctx, source)
	if err != nil {
		klog.Warningf("cannot tell which volume a clone is made of: %v", err)
		return nil
	}
	pvs, err := cs.kubeClient.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		klog.Warningf("cannot read the PersistentVolume of clone source %s: %v", lvolID, err)
		return nil
	}
	for i := range pvs.Items {
		if attributes, ok := attributesOf(&pvs.Items[i], lvolID); ok {
			return attributes
		}
	}
	klog.Infof("no PersistentVolume names clone source %s", lvolID)
	return nil
}

// attributesOf is the volume context of pv when it is the PersistentVolume of
// the logical volume lvolID.
func attributesOf(pv *corev1.PersistentVolume, lvolID string) (map[string]string, bool) {
	if pv.Spec.CSI == nil {
		return nil, false
	}
	handle, err := csicommon.ParseVolumeHandle(pv.Spec.CSI.VolumeHandle)
	if err != nil || handle.VolumeID != lvolID {
		return nil, false
	}
	if pv.Spec.CSI.VolumeAttributes == nil {
		return map[string]string{}, true
	}
	return pv.Spec.CSI.VolumeAttributes, true
}

// sourceVolumeID is the logical volume a content source is, or is a snapshot of.
func sourceVolumeID(ctx context.Context, source *csi.VolumeContentSource) (string, error) {
	if volume := source.GetVolume(); volume != nil {
		handle, err := csicommon.ParseVolumeHandle(volume.GetVolumeId())
		if err != nil {
			return "", err
		}
		return handle.VolumeID, nil
	}
	// A striped snapshot is named after its first member's, as its volume is.
	id := source.GetSnapshot().GetSnapshotId()
	if base, _, ok := lvol.SplitStripeMarker(id); ok {
		id = base
	}
	snapshot, err := parseSnapshotID(id)
	if err != nil {
		return "", err
	}
	client, err := clusters.Client(ctx, snapshot.clusterID, snapshot.poolID)
	if err != nil {
		return "", err
	}
	snapshots, err := client.ListSnapshots(ctx)
	if err != nil {
		return "", err
	}
	for _, s := range snapshots {
		if s.UUID == snapshot.snapshotID && s.LvolURL != "" {
			return lvolIDFromURL(s.LvolURL), nil
		}
	}
	return "", fmt.Errorf("the control plane names no source volume for snapshot %s", snapshot.snapshotID)
}
