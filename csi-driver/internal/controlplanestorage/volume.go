// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// CreateVolume and DeleteVolume: a volume is a preallocated ext4 image where
// the node provides loop devices, and a plain directory where it does not
// (design-controlplane-storage.md §5.3 and §5.5).

package controlplanestorage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

	"github.com/simplyblock/atlas/luks"
)

const (
	// imageSuffix ends the name of a loop-file volume's image.
	imageSuffix = ".img"

	// sizeAlignment is what a requested size is rounded up to: the ext4 block
	// size, so the image holds whole blocks.
	sizeAlignment = 4096

	// dirMode is a directory volume's mode before the pod's fsGroup applies.
	dirMode = 0o750
	// rootMode and imageMode keep the root and the images to root.
	rootMode  = 0o700
	imageMode = 0o600
)

// volumeName is what a volume ID may be: the provisioner passes the name of
// the PersistentVolume. Anything that could leave the root is refused.
var volumeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (d *Driver) imagePath(name string) string { return filepath.Join(d.cfg.Root, name+imageSuffix) }
func (d *Driver) dirPath(name string) string   { return filepath.Join(d.cfg.Root, name) }

func validName(name string) error {
	if !volumeName.MatchString(name) {
		return status.Errorf(codes.InvalidArgument, "volume name %q is not a plain name", name)
	}
	return nil
}

// validCapabilities admits a filesystem volume for one node, the only kind
// the driver serves (design §5.7).
func validCapabilities(caps []*csi.VolumeCapability) error {
	if len(caps) == 0 {
		return status.Error(codes.InvalidArgument, "no volume capabilities")
	}
	for _, c := range caps {
		if c.GetMount() == nil {
			return status.Error(codes.InvalidArgument, "only filesystem volumes are served, not block volumes")
		}
		switch c.GetAccessMode().GetMode() {
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER:
		default:
			return status.Errorf(codes.InvalidArgument,
				"access mode %s is not served: a volume lives on one node", c.GetAccessMode().GetMode())
		}
	}
	return nil
}

// requestedSize is required_bytes rounded up to whole blocks. A request
// without one is refused, because the reserve is checked against the size the
// claim asked for.
func requestedSize(r *csi.CapacityRange) (int64, error) {
	size := r.GetRequiredBytes()
	if size <= 0 {
		return 0, status.Error(codes.InvalidArgument, "the request names no size")
	}
	return (size + sizeAlignment - 1) / sizeAlignment * sizeAlignment, nil
}

// CreateVolume creates a volume on this node.
func (s *ControllerServer) CreateVolume(
	ctx context.Context, req *csi.CreateVolumeRequest,
) (*csi.CreateVolumeResponse, error) {
	d := s.d
	name := req.GetName()
	if err := validName(name); err != nil {
		return nil, err
	}
	if err := validCapabilities(req.GetVolumeCapabilities()); err != nil {
		return nil, err
	}
	size, err := requestedSize(req.GetCapacityRange())
	if err != nil {
		return nil, err
	}
	if ns := req.GetParameters()[namespaceParameter]; ns != d.cfg.AllowedNamespace {
		return nil, status.Errorf(codes.PermissionDenied,
			"the class serves claims in namespace %s only, and this one is in %q", d.cfg.AllowedNamespace, ns)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if m, found, err := d.readMeta(name); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	} else if found {
		if m.Size != size {
			return nil, status.Errorf(codes.AlreadyExists,
				"volume %s exists with %d bytes, and %d were requested", name, m.Size, size)
		}
		// The provisioner asked for the volume again, so its PV may still be
		// on the way: the sweep's grace period starts over (design §5.8).
		now := d.deps.Now()
		if err := os.Chtimes(d.metaPath(name), now, now); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		return d.volumeResponse(m), nil
	}
	// Data without metadata is what a create interrupted before its metadata
	// leaves behind, possibly with its mapping still open. It was never
	// handed out, so it is started again.
	if err := d.closeMapping(context.WithoutCancel(ctx), name); err != nil {
		return nil, err
	}
	if err := d.removeData(name); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	ks, err := d.newVolumeKeyStore()
	if err != nil {
		return nil, err
	}
	need := size
	if ks != nil {
		need += luks.HeaderBytes
	}
	if err := d.admit(need); err != nil {
		return nil, err
	}

	m := volumeMeta{Name: name, Size: size, Backing: d.chooseBacking(ctx)}
	if ks != nil {
		if err := d.requireEncryptionSupport(ctx, m.Backing); err != nil {
			return nil, err
		}
		err = d.createEncrypted(ctx, ks, &m)
	} else {
		err = d.createData(ctx, m)
	}
	if err != nil {
		_ = d.removeData(name)
		return nil, err
	}
	if err := d.writeMeta(m); err != nil {
		// The rename may have succeeded before the directory sync failed, and
		// a metadata file without its data would answer the retry.
		_ = os.Remove(d.metaPath(name))
		_ = d.removeData(name)
		return nil, status.Error(codes.Internal, err.Error())
	}
	klog.Infof("created volume %s: %d bytes, %s", name, size, m.Backing)
	return d.volumeResponse(m), nil
}

// PrepareRoot creates the root directory the volumes live in, and closes it to
// every user but root. MkdirAll leaves the mode of a directory that exists
// alone, and the kubelet creates a hostPath directory with mode 0755.
func PrepareRoot(root string) error {
	if err := os.MkdirAll(root, rootMode); err != nil {
		return err
	}
	return os.Chmod(root, rootMode)
}

// allocateImage creates the image readable by its owner only, then reserves
// its blocks. fallocate would create the file with the umask's mode, which
// lets any user on the node read an unencrypted volume. Mode 0 of fallocate
// reserves the blocks, so the space is taken from the filesystem now and a
// full root cannot fail the volume's writes later.
func (d *Driver) allocateImage(ctx context.Context, img string, size int64) error {
	f, err := os.OpenFile(img, os.O_WRONLY|os.O_CREATE, imageMode)
	if err != nil {
		return status.Errorf(codes.Internal, "create %s: %v", img, err)
	}
	// The file may be left from an attempt that failed, with another mode.
	err = f.Chmod(imageMode)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return status.Errorf(codes.Internal, "create %s: %v", img, err)
	}
	return d.run(ctx, "fallocate", "-l", strconv.FormatInt(size, 10), img)
}

// createData allocates and formats an image, or creates a directory.
func (d *Driver) createData(ctx context.Context, m volumeMeta) error {
	if m.Backing == BackingDirectory {
		if err := os.Mkdir(d.dirPath(m.Name), dirMode); err != nil {
			return status.Errorf(codes.Internal, "create %s: %v", d.dirPath(m.Name), err)
		}
		return d.labelForSELinux(ctx, d.dirPath(m.Name))
	}
	img := d.imagePath(m.Name)
	if err := d.allocateImage(ctx, img, m.Size); err != nil {
		return err
	}
	// -m 0 keeps no blocks for root: the volume belongs to one workload.
	// mke2fs discards a regular file by punching it out, which would undo the
	// fallocate above and leave the volume's space unreserved.
	return d.run(ctx, "mkfs.ext4", "-q", "-F", "-m", "0", "-E", "nodiscard", img)
}

// run runs a command and turns a failure into an Internal status carrying the
// command's own output.
func (d *Driver) run(ctx context.Context, name string, args ...string) error {
	out, code, err := d.deps.Run(ctx, name, args...)
	if err == nil && code == 0 {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	if err != nil {
		msg = err.Error() + ": " + msg
	}
	return status.Errorf(codes.Internal, "%s exited %d: %s", name, code, msg)
}

// removeData removes a volume's image or directory, whichever exists.
func (d *Driver) removeData(name string) error {
	if err := os.Remove(d.imagePath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", d.imagePath(name), err)
	}
	if err := os.RemoveAll(d.dirPath(name)); err != nil {
		return fmt.Errorf("remove %s: %w", d.dirPath(name), err)
	}
	return nil
}

func (d *Driver) volumeResponse(m volumeMeta) *csi.CreateVolumeResponse {
	return &csi.CreateVolumeResponse{Volume: &csi.Volume{
		VolumeId:      m.Name,
		CapacityBytes: m.Size,
		VolumeContext: map[string]string{BackingAttribute: string(m.Backing)},
		AccessibleTopology: []*csi.Topology{{
			Segments: map[string]string{TopologyKey: d.cfg.NodeID},
		}},
	}}
}

// DeleteVolume removes a volume. A loop file still attached is refused, so a
// volume a pod has mounted is never deleted underneath it.
func (s *ControllerServer) DeleteVolume(
	_ context.Context, req *csi.DeleteVolumeRequest,
) (*csi.DeleteVolumeResponse, error) {
	d := s.d
	name := req.GetVolumeId()
	if err := validName(name); err != nil {
		return nil, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	dev, attached, err := d.attachedImage(name)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if attached {
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %s is still attached as %s", name, dev)
	}
	if err := d.removeVolume(name); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	klog.Infof("deleted volume %s", name)
	return &csi.DeleteVolumeResponse{}, nil
}

// attachedImage reports the loop device a volume's image is attached to. A
// volume without an image is never attached. Any other failure to look at the
// image is an error, because not attached lets the caller remove it.
func (d *Driver) attachedImage(name string) (string, bool, error) {
	if _, err := os.Stat(d.imagePath(name)); errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	return d.deps.Loops.Find(d.imagePath(name))
}

// removeVolume removes a volume's data and then its metadata, so an
// interrupted removal leaves metadata a retry finds, never data nothing
// describes. An encrypted image's header is zeroed first, so its key is gone
// before its blocks are freed (design §5.9.1). The caller holds d.mu.
func (d *Driver) removeVolume(name string) error {
	m, found, err := d.readMeta(name)
	if err != nil {
		return err
	}
	if found && m.Encryption != nil {
		if err := zeroHeader(d.imagePath(name)); err != nil {
			return err
		}
	}
	if err := d.removeData(name); err != nil {
		return err
	}
	if err := os.Remove(d.metaPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
