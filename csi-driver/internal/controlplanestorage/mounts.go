// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Staging, publishing, and the statistics of a mounted volume
// (design-controlplane-storage.md §5.3 and §5.5). Every call reads the mount
// table first, so a repeated call succeeds without acting.

package controlplanestorage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

	"github.com/simplyblock/atlas/loopdev"
)

// walkInterval is how long a directory volume's walked size is reused.
const walkInterval = time.Minute

// mounted reports whether path is a mount point. A path that does not exist is
// not one. The device-number comparison alone misses a bind mount from the
// same filesystem on kernels without statx mount-root support (before 5.8),
// which is what a Directory volume is. IsMountPoint reads the mount table
// whenever the fast check cannot tell.
func (d *Driver) mounted(path string) (bool, error) {
	mnt, err := d.deps.Mounter.IsMountPoint(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check %s: %w", path, err)
	}
	return mnt, nil
}

// backingOf reads a volume's backing from the volume context, and from its
// metadata where the context carries none.
func (d *Driver) backingOf(name string, volumeContext map[string]string) (Backing, error) {
	if b := Backing(volumeContext[BackingAttribute]); b != "" {
		return b, nil
	}
	m, found, err := d.readMeta(name)
	if err != nil {
		return "", status.Error(codes.Internal, err.Error())
	}
	if !found {
		return "", status.Errorf(codes.NotFound, "volume %s does not exist on %s", name, d.cfg.NodeID)
	}
	return m.Backing, nil
}

// NodeStageVolume attaches a loop file and mounts it at the staging path,
// through its dm-crypt mapping when it is encrypted. A directory volume has
// nothing to stage.
func (s *NodeServer) NodeStageVolume(
	ctx context.Context, req *csi.NodeStageVolumeRequest,
) (*csi.NodeStageVolumeResponse, error) {
	d := s.d
	name, staging := req.GetVolumeId(), req.GetStagingTargetPath()
	if err := validName(name); err != nil {
		return nil, err
	}
	if staging == "" {
		return nil, status.Error(codes.InvalidArgument, "no staging path")
	}
	backing, err := d.backingOf(name, req.GetVolumeContext())
	if err != nil {
		return nil, err
	}
	if backing == BackingDirectory {
		return &csi.NodeStageVolumeResponse{}, nil
	}

	if ok, err := d.mounted(staging); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	} else if ok {
		return &csi.NodeStageVolumeResponse{}, nil
	}
	img := d.imagePath(name)
	if _, err := os.Stat(img); err != nil {
		return nil, status.Errorf(codes.NotFound, "volume %s has no image on %s: %v", name, d.cfg.NodeID, err)
	}
	// The key is unwrapped before anything is attached, so a key store that
	// cannot answer leaves nothing behind.
	m, _, err := d.readMeta(name)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	key, err := d.stagingKey(ctx, m)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(staging, 0o750); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	device, found, err := d.deps.Loops.Find(img)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	release := func() error { return nil }
	if !found {
		device, release, err = d.deps.Loops.Attach(img)
		if errors.Is(err, loopdev.ErrNoLoopDevices) {
			return nil, status.Errorf(codes.FailedPrecondition,
				"volume %s is a loop file and %s has no loop devices any more: %v", name, d.cfg.NodeID, err)
		}
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	// The device is released after the mount either way: mounted, the mount
	// keeps it attached, and not mounted, autoclear detaches it.
	defer func() {
		if err := release(); err != nil {
			klog.Warningf("release %s after staging %s: %v", device, name, err)
		}
	}()
	source := device
	if m.Encryption != nil {
		mapping := mapperName(name)
		if key != nil {
			if err := d.deps.Crypt.Open(ctx, device, mapping, key); err != nil {
				return nil, status.Errorf(codes.Internal, "open %s: %v", mapping, status.Convert(err).Message())
			}
		}
		source = d.deps.Crypt.MapperPath(mapping)
	}
	flags := req.GetVolumeCapability().GetMount().GetMountFlags()
	if err := d.deps.Mounter.Mount(source, staging, "ext4", flags); err != nil {
		// A mapping this call opened holds the loop device, which autoclear
		// then never detaches, and the kubelet calls no unstage after a
		// failed stage. It is closed here or never.
		if key != nil {
			if cerr := d.closeMapping(context.WithoutCancel(ctx), name); cerr != nil {
				klog.Warningf("close %s after its mount failed: %v", mapperName(name), cerr)
			}
		}
		return nil, status.Errorf(codes.Internal, "mount %s at %s: %v", source, staging, err)
	}
	klog.Infof("staged volume %s from %s at %s", name, source, staging)
	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume unmounts the staging path and closes an encrypted
// volume's mapping, which detaches the loop device through autoclear.
func (s *NodeServer) NodeUnstageVolume(
	ctx context.Context, req *csi.NodeUnstageVolumeRequest,
) (*csi.NodeUnstageVolumeResponse, error) {
	name := req.GetVolumeId()
	if err := validName(name); err != nil {
		return nil, err
	}
	if err := s.d.unmount(req.GetStagingTargetPath()); err != nil {
		return nil, err
	}
	if err := s.d.closeMapping(ctx, name); err != nil {
		return nil, err
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume bind-mounts the staged filesystem, or the directory, onto
// the pod's target path.
func (s *NodeServer) NodePublishVolume(
	_ context.Context, req *csi.NodePublishVolumeRequest,
) (*csi.NodePublishVolumeResponse, error) {
	d := s.d
	name, target := req.GetVolumeId(), req.GetTargetPath()
	if err := validName(name); err != nil {
		return nil, err
	}
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "no target path")
	}
	backing, err := d.backingOf(name, req.GetVolumeContext())
	if err != nil {
		return nil, err
	}
	if ok, err := d.mounted(target); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	} else if ok {
		return &csi.NodePublishVolumeResponse{}, nil
	}
	source := req.GetStagingTargetPath()
	if backing == BackingDirectory {
		source = d.dirPath(name)
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	opts := []string{"bind"}
	if req.GetReadonly() {
		opts = append(opts, "ro")
	}
	if err := d.deps.Mounter.Mount(source, target, "", opts); err != nil {
		return nil, status.Errorf(codes.Internal, "bind-mount %s at %s: %v", source, target, err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmounts the pod's target path and removes it.
func (s *NodeServer) NodeUnpublishVolume(
	_ context.Context, req *csi.NodeUnpublishVolumeRequest,
) (*csi.NodeUnpublishVolumeResponse, error) {
	target := req.GetTargetPath()
	if err := s.d.unmount(target); err != nil {
		return nil, err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// unmount unmounts path when it is mounted, and succeeds when it is not.
func (d *Driver) unmount(path string) error {
	if path == "" {
		return status.Error(codes.InvalidArgument, "no path")
	}
	ok, err := d.mounted(path)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if !ok {
		return nil
	}
	if err := d.deps.Mounter.Unmount(path); err != nil {
		return status.Errorf(codes.Internal, "unmount %s: %v", path, err)
	}
	return nil
}

// NodeGetVolumeStats reports a loop file's filesystem as statfs sees it, and
// a directory volume's requested size against what its files hold.
func (s *NodeServer) NodeGetVolumeStats(
	_ context.Context, req *csi.NodeGetVolumeStatsRequest,
) (*csi.NodeGetVolumeStatsResponse, error) {
	d := s.d
	name, path := req.GetVolumeId(), req.GetVolumePath()
	if err := validName(name); err != nil {
		return nil, err
	}
	m, found, err := d.readMeta(name)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !found {
		return nil, status.Errorf(codes.NotFound, "volume %s does not exist on %s", name, d.cfg.NodeID)
	}

	var total, avail, used int64
	inodesPath := path
	if m.Backing == BackingDirectory {
		used, err = d.walkedSize(name)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		total, avail = m.Size, max(0, m.Size-used)
		inodesPath = d.cfg.Root
	} else {
		total, avail, err = d.deps.FS.Usage(path)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		used = total - avail
	}
	inodes, inodesFree, err := d.deps.FS.Inodes(inodesPath)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodeGetVolumeStatsResponse{Usage: []*csi.VolumeUsage{
		{Unit: csi.VolumeUsage_BYTES, Total: total, Available: avail, Used: used},
		{Unit: csi.VolumeUsage_INODES, Total: inodes, Available: inodesFree, Used: inodes - inodesFree},
	}}, nil
}

// walkedSize is a directory volume's size, walked at most once per
// walkInterval: the kubelet asks every minute or so, and a walk of a large
// FoundationDB data directory is not free.
func (d *Driver) walkedSize(name string) (int64, error) {
	d.usageMu.Lock()
	defer d.usageMu.Unlock()
	now := d.deps.Now()
	if w, ok := d.usage[name]; ok && now.Sub(w.at) < walkInterval {
		return w.bytes, nil
	}
	bytes, err := d.deps.Walk(d.dirPath(name))
	if err != nil {
		return 0, fmt.Errorf("walk %s: %w", d.dirPath(name), err)
	}
	d.usage[name] = walked{bytes: bytes, at: now}
	return bytes, nil
}
