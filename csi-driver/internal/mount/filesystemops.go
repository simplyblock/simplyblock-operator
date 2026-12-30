// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The volume stack's filesystem operations, performed with this node's mount
// utilities.
//
// The stack's filesystem layer takes formatting and mounting as an interface,
// because atlas has no business depending on a Kubernetes mount library. This
// is the side of that seam the CSI driver fills in, and it lives here rather
// than in the node service because every one of these is a question about the
// node: what mkfs is called, whether a path is mounted, and how a mount that
// will not come down is taken down anyway.
//
// It is deliberately thin. Nothing here decides whether a device may be
// formatted. That decision is the layer's, and it is the whole point of the
// layer that it is made in one place.

package mount

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"k8s.io/klog"
	k8smount "k8s.io/mount-utils"

	"github.com/simplyblock/atlas/errs/deferrers"
	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/volstack/layers"
	"github.com/simplyblock/atlas/xfs"
)

// FilesystemOperations is the stack's FilesystemOps over one node's mounter.
type FilesystemOperations struct {
	m *Mounter
	// mountinfo is the mount table OtherMounts reads; empty means this
	// process's own, which shares /var/lib/kubelet with the host through
	// bidirectional propagation and so lists every pod's bind mount.
	mountinfo string
}

// selfMountinfo is this process's mount table.
const selfMountinfo = "/proc/self/mountinfo"

// FilesystemOps returns the operations the stack's filesystem layer is built
// with.
func (m *Mounter) FilesystemOps() *FilesystemOperations {
	return &FilesystemOperations{m: m}
}

// Compile-time proof that this is the seam the layer asks for, so a change to
// the contract fails here rather than at the one call site that wires it.
var _ layers.FilesystemOps = (*FilesystemOperations)(nil)

// ErrDeadMount reports a mount whose backing device is gone: total path loss
// removed the device and left the mount answering ENOTCONN, ESTALE, or EIO, or
// answering from cache while writing nowhere.
var ErrDeadMount = errors.New("the mount is dead, because the device behind it is gone")

// Format writes a new filesystem on device.
//
// The layer calls this only for a device its content reading found blank, so
// nothing here re-decides that: a format arriving here is one that has already
// been established as safe. The options are passed as they are with the device
// last, which is where every mkfs expects it.
//
// A block size this node's kernel cannot mount is refused before anything is
// written. mkfs.xfs would create the filesystem and only the mount would fail,
// with an errno that names neither the block nor the kernel.
func (o *FilesystemOperations) Format(_ context.Context, device, fsType string, options []string) error {
	if block := blockSizeOption(options); fsType == fsTypeXFS && block > xfs.DefaultBlockBytes {
		if err := o.m.refuseLargeBlock(device, block); err != nil {
			return err
		}
	}
	args := append(append([]string{}, options...), device)

	tool := "mkfs." + fsType
	output, err := o.m.execer.Command(tool, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %v: %w (%s)", tool, args, err, output)
	}
	return nil
}

// blockSizeOption is the block size mkfs.xfs is asked for, and zero when the
// options state none.
func blockSizeOption(options []string) int64 {
	for i := 0; i+1 < len(options); i++ {
		if value, found := strings.CutPrefix(options[i+1], "size="); options[i] == "-b" && found {
			n, _ := strconv.ParseInt(value, 10, 64)
			return n
		}
	}
	return 0
}

// refuseLargeBlock answers an error naming the block size and the remedy when
// this node's kernel cannot mount an XFS filesystem with it.
func (m *Mounter) refuseLargeBlock(device string, block int64) error {
	limit := m.maxXFSBlock
	if limit == nil {
		limit = hostMaxXFSBlock
	}
	largest, err := limit()
	if err != nil {
		// An unreadable kernel release is no evidence against the mount, and the
		// kernel refuses what it cannot serve.
		klog.Warningf("cannot tell which XFS block sizes this node mounts: %v", err)
		return nil
	}
	if block <= largest {
		return nil
	}
	return fmt.Errorf("the XFS filesystem of %s has %d-byte blocks and this node's kernel mounts at most %d: "+
		"blocks above the page size need Linux 6.12 or newer with transparent huge pages; "+
		"run the pod on a node labeled %s=true", device, block, largest, kube.LabelXFSLargeBlockCapable)
}

func hostMaxXFSBlock() (int64, error) {
	kernel, err := xfs.HostKernel()
	return kernel.MaxBlockBytes(), err
}

// xfsBlockOf reads the block size of the XFS filesystem on device, and zero when
// it cannot be read: the mount that follows says what is wrong with the device.
func xfsBlockOf(device string) int64 {
	f, err := os.Open(device)
	if err != nil {
		return 0
	}
	defer deferrers.Close(f)
	block, _, err := xfs.ReadBlockBytes(f)
	if err != nil {
		return 0
	}
	return block
}

// Mount attaches source at target, creating the directory the mount lands on.
//
// The directory is this package's to make: the layer describes a filesystem and
// owns nothing about the paths beneath it, and a staging path that does not
// exist yet is the ordinary case on a volume's first stage.
//
// An XFS filesystem with blocks this node's kernel cannot mount is refused by
// name. The volume's node affinity keeps it off such a node, and a clone or a
// PersistentVolume restored without that affinity arrives here.
func (o *FilesystemOperations) Mount(_ context.Context, source, target, fsType string, options []string) error {
	if fsType == fsTypeXFS {
		if err := o.m.refuseLargeBlock(source, xfsBlockOf(source)); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return fmt.Errorf("create the mount point %s: %w", target, err)
	}
	return o.m.Mount(source, target, fsType, options)
}

// Unmount detaches whatever is mounted at target.
func (o *FilesystemOperations) Unmount(_ context.Context, target string) error {
	return o.m.Unmount(target)
}

// ForceUnmount detaches a mount that will not come down the ordinary way, which
// is what total path loss leaves behind.
func (o *FilesystemOperations) ForceUnmount(_ context.Context, target string) error {
	return o.m.ForceUnmount(target)
}

// IsMountPoint reports whether anything is mounted at path.
//
// A path that does not exist is not mounted, which is the answer that lets a
// first stage carry on. A mount whose backing device is gone is reported as an
// error rather than as either answer, because it is neither: the layer treats
// that as a mount to be cleared and, on the heal path, as a mount to be
// remade. Saying "mounted" would have the layer leave a dead mount in place,
// and saying "not mounted" would have it mount a second filesystem on top of
// one that is still there.
func (o *FilesystemOperations) IsMountPoint(_ context.Context, path string) (bool, error) {
	mounted, err := o.m.mounter.IsMountPoint(path)
	switch {
	case os.IsNotExist(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("check whether %s is a mount point: %w", path, err)
	}
	if mounted && o.m.IsDead(path) {
		return false, fmt.Errorf("%s: %w", path, ErrDeadMount)
	}
	return mounted, nil
}

// OtherMounts lists every mount point other than path that holds the
// filesystem mounted at path, matched by device number: a bind mount carries
// the device of what it binds, whatever subdirectory it binds and whatever name
// the mount source was given. A path that is not mounted has none.
//
// It reads the mount table rather than asking the mount, which is the point on
// the path it serves: a mount over a device that lost every path may answer
// EIO or hang, and the table is the kernel's own record of it.
func (o *FilesystemOperations) OtherMounts(_ context.Context, path string) ([]string, error) {
	table := o.mountinfo
	if table == "" {
		table = selfMountinfo
	}
	mounts, err := k8smount.ParseMountInfo(table)
	if err != nil {
		return nil, fmt.Errorf("read the mount table %s: %w", table, err)
	}
	var major, minor int
	found := false
	for _, m := range mounts {
		if m.MountPoint == path {
			major, minor, found = m.Major, m.Minor, true
		}
	}
	if !found {
		return nil, nil
	}
	var others []string
	for _, m := range mounts {
		if m.MountPoint != path && m.Major == major && m.Minor == minor {
			others = append(others, m.MountPoint)
		}
	}
	return others, nil
}

// Grow runs the resize command the filesystem chose. Which tool it is and what
// it is pointed at are the filesystem's business: ext resizes a device and XFS
// resizes a mount.
func (o *FilesystemOperations) Grow(_ context.Context, command []string) error {
	if len(command) == 0 {
		return fmt.Errorf("no resize command to run")
	}
	output, err := o.m.execer.Command(command[0], command[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %w (%s)", command, err, output)
	}
	return nil
}
