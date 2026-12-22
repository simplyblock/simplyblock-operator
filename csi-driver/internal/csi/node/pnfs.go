// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The pNFS client path: what NodeStageVolume does for an export.
//
// A client is an NVMe-oF initiator for the same namespace the MDS made the
// filesystem on, which is why the data path bypasses the metadata server. So:
// the namespace attached as a volume stack of its own, plus a device alias the
// kernel resolves the layout through, plus an NFSv4.2 mount.

package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"k8s.io/klog"

	"github.com/simplyblock/atlas/lvol"
	export "github.com/simplyblock/atlas/nfsexport"
	"github.com/simplyblock/atlas/nvme"
	"github.com/simplyblock/atlas/storage"
	"github.com/simplyblock/atlas/volstack"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
	"github.com/simplyblock/csi-driver/internal/initiator"
)

// aliasDir is where the kernel looks for the device the layout names.
const aliasDir = "/dev/disk/by-id"

// aliasPrefix is `nvme-eui.`, not `nvme-eui64.`. The kernel builds the path as
// "/dev/disk/by-id/%s%*phN" and tries dm-uuid-mpath-0x, wwn-0x, then this. A
// name matching none of them fails silently: the layout is returned and every
// byte routes through the metadata server, which looks exactly like working.
const aliasPrefix = "nvme-eui."

// nfsMountOptions are the options every pNFS mount carries. 4.1 was the
// original floor -- layouts do not exist before it -- but the gateway's
// posix backend (design-objectstore.md, design-bucket-provisioning.md)
// stores object/bucket metadata as user.* extended attributes, and
// GETXATTR/SETXATTR/LISTXATTR/REMOVEXATTR do not exist before NFSv4.2
// (RFC 8276): confirmed live against this MDS, a 4.1 mount's xattr calls
// fail with "operation not supported." 4.2 is a strict superset of 4.1 (every
// layout operation 4.1 has is unchanged in 4.2, RFC 7862 §3), so raising the
// floor costs nothing pNFS itself needs.
//
// soft, not the default hard: this connection carries metadata only, never
// data (that is the whole point of a layout -- see stagePNFS and
// primeLayout), so a metadata call that never gets a reply should surface as
// a failure this node's own retry loop can act on, not hang the mounting
// task in uninterruptible sleep forever. Found live: a freshly started nfsd
// can silently never answer a client's very first call, and under the
// default hard mount that leaves the mount(8) process unkillable and blocks
// every later NFS mount attempt from the same node behind it, not just this
// one (RPC's own per-server client init is serialized). timeo/retrans bound
// how long that takes to surface: generous enough that a real but loaded MDS
// is not mistaken for a dead one, bounded enough that it does not hang this
// node the same way.
var nfsMountOptions = []string{"vers=4.2", "soft", "timeo=100", "retrans=2"}

// mountOptionsFor returns nfsMountOptions plus the ones the volume context asks
// for.
func mountOptionsFor(volumeContext map[string]string) []string {
	options := slices.Clone(nfsMountOptions)
	if extra := volumeContext[csicommon.CtxNFSMountOptions]; extra != "" {
		options = append(options, strings.Split(extra, ",")...)
	}
	return options
}

// aliasPath is where the alias for a namespace goes.
func aliasPath(nguid string) string {
	return filepath.Join(aliasDir, aliasPrefix+normalizeNGUID(nguid))
}

// normalizeNGUID reduces an NGUID to the spelling the kernel looks for:
// lowercase hex, no separators. sysfs reports it hyphenated and `nvme id-ns`
// reports it bare, so a name built from the wrong one matches nothing.
func normalizeNGUID(nguid string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(nguid) {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ensureDeviceAlias creates the by-id name the client resolves the layout
// through. Idempotent, and it replaces a stale alias rather than leaving it:
// device nodes are assigned in attach order, so a reconnect can move one.
func ensureDeviceAlias(nguid, devicePath string) (string, error) {
	if normalizeNGUID(nguid) == "" {
		return "", fmt.Errorf("pnfs: namespace has no usable NGUID (%q)", nguid)
	}
	if devicePath == "" {
		return "", fmt.Errorf("pnfs: no device path for namespace %s", nguid)
	}
	alias := aliasPath(nguid)
	if err := os.MkdirAll(aliasDir, 0o755); err != nil {
		return "", fmt.Errorf("pnfs: creating %s: %w", aliasDir, err)
	}

	if existing, err := os.Readlink(alias); err == nil {
		if existing == devicePath {
			return alias, nil
		}
		// Pointing elsewhere: replace rather than leave, per above.
		if err := os.Remove(alias); err != nil {
			return "", fmt.Errorf("pnfs: replacing stale alias %s: %w", alias, err)
		}
	}
	if err := os.Symlink(devicePath, alias); err != nil && !os.IsExist(err) {
		return "", fmt.Errorf("pnfs: linking %s to %s: %w", alias, devicePath, err)
	}
	return alias, nil
}

// removeDeviceAlias drops the alias, and treats an absent one as done.
func removeDeviceAlias(nguid string) error {
	if normalizeNGUID(nguid) == "" {
		return nil
	}
	if err := os.Remove(aliasPath(nguid)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("pnfs: removing alias for %s: %w", nguid, err)
	}
	return nil
}

// nfsSource is what gets mounted: the export's address and its path relative to
// the NFSv4 root, which is the directory the MDS mounts every export under.
func nfsSource(serviceAddress, exportPath string) string {
	return serviceAddress + ":/" + filepath.Base(exportPath)
}

// nfsMounter is the mounting a pNFS client does, which is the driver's own
// mounter narrowed to it. The mount runs in this container and reaches the node
// through the bidirectional propagation on the staging tree.
type nfsMounter interface {
	Mount(source, target, fsType string, flags []string) error
	// UnmountContext unmounts target, killing the unmount when ctx ends, and
	// returns once it has exited.
	UnmountContext(ctx context.Context, target string) error
	IsMounted(path string) (bool, error)
	// Detach forces off and lazily removes a mount that will not unmount.
	Detach(target string) error
}

// unmountTimeout bounds the ordinary unmount of a staging mount. One whose
// server answers is done well within it. One whose server is gone waits on
// it for as long as the server stays away.
var unmountTimeout = 15 * time.Second

// unmountKillGrace bounds how long a killed unmount may take to exit. One that
// outlives it is stuck where the kill does not reach.
var unmountKillGrace = 5 * time.Second

// unmounting holds the staging paths with an unmount still running, which
// nothing may detach or mount over: the unmount resolves its path again when it
// gets to the unmount, and would take off whatever is mounted there by then.
var unmounting sync.Map

// unmountOrDetach unmounts path, and detaches it when that fails or does not
// finish. A dead mount left in place keeps its NFS client, and the kernel
// trunks every later mount of the same metadata server (whose identity
// survives a restart) onto that client, so every later mount on the node
// fails with it.
//
// An unmount that does not finish in time is killed, and the mount is detached
// only once it has exited. One that does not exit keeps the path, and every
// call fails until it does.
func unmountOrDetach(mounter nfsMounter, path string) error {
	if _, busy := unmounting.LoadOrStore(path, struct{}{}); busy {
		return fmt.Errorf("pnfs: an earlier unmount of %s is still running", path)
	}
	ctx, cancel := context.WithTimeout(context.Background(), unmountTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := mounter.UnmountContext(ctx, path)
		unmounting.Delete(path)
		done <- err
	}()
	var err error
	select {
	case err = <-done:
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			err = fmt.Errorf("no answer within %s: %w", unmountTimeout, err)
		}
	case <-time.After(unmountTimeout + unmountKillGrace):
		return fmt.Errorf("pnfs: the unmount of %s did not exit within %s of being killed",
			path, unmountKillGrace)
	}
	klog.Warningf("pnfs: unmounting %s failed (%v); detaching it", path, err)
	if derr := mounter.Detach(path); derr != nil {
		return fmt.Errorf("unmount: %w; detach: %w", err, derr)
	}
	return nil
}

// stagePNFS mounts the export at the staging path. Nothing here formats -- the
// filesystem is the metadata server's, and a client that could make one could
// destroy it.
func stagePNFS(
	ctx context.Context,
	mounter nfsMounter,
	stagingPath, serviceAddress, exportPath, nguid, devicePath string,
	mountOptions []string,
) error {
	if _, err := ensureDeviceAlias(nguid, devicePath); err != nil {
		// Without the alias the mount succeeds and every byte routes through
		// the metadata server. A refused mount beats a slow invisible one.
		return err
	}
	mounted, err := mounter.IsMounted(stagingPath)
	if err != nil {
		return fmt.Errorf("pnfs: checking %s: %w", stagingPath, err)
	}
	if mounted {
		return nil
	}
	if err := os.MkdirAll(stagingPath, 0o750); err != nil {
		return fmt.Errorf("pnfs: creating %s: %w", stagingPath, err)
	}
	source := nfsSource(serviceAddress, exportPath)
	if err := mounter.Mount(source, stagingPath, "nfs", mountOptions); err != nil {
		return fmt.Errorf("pnfs: mounting %s at %s: %w", source, stagingPath, err)
	}

	// Before any pod can. See primeLayout.
	if err := primeLayout(ctx, stagingPath); err != nil {
		// Not fatal: the volume is usable, only the direct path is lost. Loud,
		// because the failure is otherwise invisible.
		klog.Warningf(
			"pnfs: could not take the block layout for %s, so I/O will route through "+
				"the metadata server instead of going direct: %v", stagingPath, err)
		return nil
	}
	// The size this prime was taken at, which an expansion waits to see exceeded.
	if err := recordPrime(stagingPath, 0); err != nil {
		klog.Warningf("pnfs: could not record the prime of %s: %v", stagingPath, err)
	}
	return nil
}

// unstagePNFS detaches the export and drops the alias.
func unstagePNFS(
	mounter nfsMounter, stagingPath, nguid string,
) error {
	mounted, err := mounter.IsMounted(stagingPath)
	if err != nil {
		return fmt.Errorf("pnfs: checking %s: %w", stagingPath, err)
	}
	if mounted {
		if err := unmountOrDetach(mounter, stagingPath); err != nil {
			return fmt.Errorf("pnfs: unmounting %s: %w", stagingPath, err)
		}
	}
	return removeDeviceAlias(nguid)
}

// backingVolumeOf reads the namespace a volume is served from, in the shape the
// attacher wants it. A simplyblock namespace UUID is the logical volume's own
// id, which is what the handle carries.
func backingVolumeOf(volumeHandle string) (export.Spec, bool) {
	handle, ok := lvol.ParseHandle(lvol.VolumeHandle(volumeHandle))
	if !ok {
		return export.Spec{}, false
	}
	return export.Spec{
		VolumeUUID: handle.VolumeID,
		ClusterID:  handle.ClusterID,
		PoolID:     handle.PoolRef,
	}, true
}

// stagePNFSVolume brings the backing namespace up and mounts the export.
//
// The namespace is a volume stack of its own, the fabric and nothing above it:
// the client reads and writes the device directly and never mounts it. Being a
// stack is what lets a publish and the layout primer heal it after it lost
// every path (healPNFSBacking), and what lets an unstage release it from the
// record when the control plane cannot be asked.
func (ns *Server) stagePNFSVolume(
	ctx context.Context,
	req *csi.NodeStageVolumeRequest,
	stagingTargetPath string,
) error {
	volumeID := req.GetVolumeId()
	vc := maps.Clone(req.GetVolumeContext())
	if vc == nil {
		vc = map[string]string{}
	}
	service := vc[csicommon.CtxExportService]
	exportPath := vc[csicommon.CtxExportPath]
	if service == "" || exportPath == "" {
		return fmt.Errorf(
			"pnfs: volume %s has no export address yet (service=%q path=%q)",
			volumeID, service, exportPath)
	}
	if _, ok := backingVolumeOf(volumeID); !ok {
		return fmt.Errorf("pnfs: %q is not a pNFS volume handle", volumeID)
	}

	// The host identity and where the namespace is served, as a block stage
	// resolves them. Stashed with the rest, so a heal and an unstage name the
	// same namespace this attached.
	ns.refreshVolumeContext(ctx, volumeID, vc)
	plan, err := ns.pnfsBackingPlan(ctx, volumeID, vc)
	if err != nil {
		return err
	}
	artifact, err := ns.bringUp(ctx, volumeID, plan, vc)
	if err != nil {
		return fmt.Errorf("pnfs: attaching the namespace of %s: %w", volumeID, err)
	}
	if device, ok := artifact.Device(); ok {
		vc["devicePath"] = device.Path
		// Watched like a block volume's, so a loss of every path reaches the
		// guardian rather than going unnoticed.
		watchDevice(device.Path, deviceLvolID(vc))
	}

	// Read from the attached device, the only place it can come from: the
	// target assigns it.
	nguid, devicePath, err := namespaceIdentity(ctx, volumeID)
	if err != nil {
		return err
	}

	if err := stagePNFS(ctx, ns.mounter, stagingTargetPath,
		service, exportPath, nguid, devicePath, mountOptionsFor(vc)); err != nil {
		return err
	}

	// Stashed like every other volume's, so unstage, publish, and a heal can
	// tell what they are holding without reading it out of the handle.
	return stashVolumeContext(vc, req.GetStagingTargetPath())
}

// pnfsBackingPlan is the stack a stage brings up and a heal repairs: the
// fabric alone, attached where the control plane says the namespace is served
// now, or where the stashed context says when it cannot be asked.
func (ns *Server) pnfsBackingPlan(
	ctx context.Context, volumeID string, vc map[string]string,
) (volstack.Plan, error) {
	connection, hostNQN, err := ns.publishedConnection(ctx, volumeID, vc)
	if err != nil {
		return nil, err
	}
	return ns.stack.node(hostNQN, nil).RawBlock(connection), nil
}

// pnfsTeardownPlan is the stack an unstage releases. It is built from the
// stashed context and the record, never the control plane: a volume being
// unstaged may already be deleted there. A volume staged before the backing
// namespace was a stack has neither, and is released by the namespace UUID its
// handle carries.
func (ns *Server) pnfsTeardownPlan(volumeID string, vc map[string]string) (volstack.Plan, error) {
	record, err := ns.stack.store.Load(volumeID)
	if err != nil && !errors.Is(err, volstack.ErrNoRecord) {
		return nil, err
	}
	connection, err := teardownConnection(record, vc)
	if err != nil {
		spec, ok := backingVolumeOf(volumeID)
		if !ok {
			return nil, err
		}
		connection = lvol.Connection{UUID: spec.VolumeUUID}
	}
	return ns.stack.node("", nil).RawBlock(connection), nil
}

// healPNFSBacking repairs the backing namespace of the pNFS volume staged under
// stagingParentPath, and points the device alias at what the repaired stack
// exposes.
//
// The mount does not depend on the device: the client looks it up by the alias
// when a layout names it. So a namespace that lost every path, which the kernel
// removes, is reattached in place, and nothing above it needs restaging. Until
// it is, every layout the client is given goes unused and its data goes through
// the metadata server.
func (ns *Server) healPNFSBacking(ctx context.Context, volumeID, stagingParentPath string) error {
	vc, err := lookupVolumeContext(stagingParentPath)
	if err != nil {
		return fmt.Errorf("pnfs: lookup volume context of %s: %w", volumeID, err)
	}
	if !isPNFSVolume(vc) {
		return fmt.Errorf("pnfs: %s is not a staged pNFS volume", volumeID)
	}
	plan, err := ns.pnfsBackingPlan(ctx, volumeID, vc)
	if err != nil {
		return err
	}
	if err := ns.healStack(ctx, volumeID, plan, stagingParentPath); err != nil {
		return err
	}
	nguid, devicePath, err := namespaceIdentity(ctx, volumeID)
	if err != nil {
		return err
	}
	if _, err := deviceAlias(nguid, devicePath); err != nil {
		return fmt.Errorf("pnfs: refreshing the device alias of %s: %w", volumeID, err)
	}
	return nil
}

// HealPNFSStagingMount heals the backing namespace of the pNFS staging mount at
// stagingPath. It is the layout primer's heal, run when the mount's namespace
// is gone (KeepLayoutsPrimed).
func (ns *Server) HealPNFSStagingMount(ctx context.Context, stagingPath string) error {
	volumeID := filepath.Base(stagingPath)
	unlock := ns.volumeLocks.Lock(volumeID)
	defer unlock()
	return ns.healPNFSBacking(ctx, volumeID, filepath.Dir(stagingPath))
}

// namespaceIdentity finds the attached namespace and reports its NGUID and
// device node, read fresh from sysfs on every call (see
// nvme.SysfsDeviceResolver). A variable rather than a plain function, not for
// staging -- it only ever had one caller -- but because the periodic alias
// reconciliation in pnfs_prime.go reruns this same lookup on a timer for
// every staged pNFS volume, to catch a device node changing under one after
// a reconnect ensureDeviceAlias never ran again for (issue 10), and its tests
// need to stand in for a live NVMe-oF attach.
var namespaceIdentity = func(
	ctx context.Context,
	volumeHandle string,
) (nguid, devicePath string, err error) {
	handle, ok := lvol.ParseHandle(lvol.VolumeHandle(volumeHandle))
	if !ok {
		return "", "", fmt.Errorf("pnfs: %q is not a volume handle", volumeHandle)
	}
	device, err := storage.Local(nvme.SysfsConfig{}).DeviceByUUID(ctx, handle.VolumeID)
	if err != nil {
		return "", "", fmt.Errorf("pnfs: finding the namespace for %s: %w", handle.VolumeID, err)
	}
	return device.Namespace.NGUID, device.Namespace.DevicePath, nil
}

// unstagePNFSVolume unmounts the export, drops the alias, and releases the
// backing namespace's stack.
//
// Staging's order reversed, and it matters: detaching under a live mount
// leaves a filesystem over a device that is gone. The NGUID is read first
// because after detaching there is nothing left to ask.
func (ns *Server) unstagePNFSVolume(
	ctx context.Context, volumeID, stagingTargetPath string, vc map[string]string,
) error {
	plan, err := ns.pnfsTeardownPlan(volumeID, vc)
	if err != nil {
		return err
	}
	var nguid string
	if spec, ok := backingVolumeOf(volumeID); ok {
		if device, err := storage.Local(nvme.SysfsConfig{}).DeviceByUUID(ctx, spec.VolumeUUID); err == nil {
			nguid = device.Namespace.NGUID
		}
	}
	if err := unstagePNFS(ns.mounter, stagingTargetPath, nguid); err != nil {
		return err
	}
	if err := ns.stack.runner.Down(ctx, volumeID, plan); err != nil {
		return fmt.Errorf("pnfs: releasing the namespace of %s: %w", volumeID, err)
	}
	if devicePath := vc["devicePath"]; devicePath != "" {
		// Released here, not lost: forgotten rather than reported as gone.
		initiator.ForgetDevice(devicePath)
	}
	return nil
}

// isPNFSVolume reads the stash a pNFS stage leaves. The handle does not say:
// it is the backing volume's, so a snapshot or a clone addresses the lvol
// without knowing an export is in front of it.
func isPNFSVolume(volumeContext map[string]string) bool {
	return volumeContext[csicommon.CtxAccessProtocol] == csicommon.AccessProtocolNFS
}

// restagePNFSVolume repairs a dead pNFS staging mount. It takes the volume
// context from the request: a stage resolves the rest again.
func (ns *Server) restagePNFSVolume(
	ctx context.Context,
	req *csi.NodePublishVolumeRequest,
	stagingTargetPath string,
) error {
	klog.Warningf("restaging pNFS volume %s: staging mount %s is dead",
		req.GetVolumeId(), stagingTargetPath)
	// The mount is dead, so its server may be gone: an ordinary unmount would
	// wait on it.
	if mounted, err := ns.mounter.IsMounted(stagingTargetPath); err == nil && mounted {
		if err := unmountOrDetach(ns.mounter, stagingTargetPath); err != nil {
			return fmt.Errorf("pnfs: clearing the dead mount at %s: %w", stagingTargetPath, err)
		}
	}
	if err := ns.mounter.Remove(stagingTargetPath); err != nil {
		return fmt.Errorf("pnfs: clearing the dead mount at %s: %w", stagingTargetPath, err)
	}
	return ns.stagePNFSVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:      req.GetVolumeId(),
		VolumeContext: req.GetVolumeContext(),
	}, stagingTargetPath)
}

// publishPNFSVolume heals the backing namespace and binds the staged export
// into the pod. No filesystem type: a bind takes none, and the capability carries the pnfs
// fsType, which would send mount(8) looking for a helper named after it.
func (ns *Server) publishPNFSVolume(
	ctx context.Context, req *csi.NodePublishVolumeRequest, stagingPath string,
) error {
	// kubelet skips NodeStageVolume while the volume is still referenced on
	// this node, so this is the reliable place to notice that the export's
	// mount died under it. Binding a dead mount into the pod would give it a
	// directory every read returns EIO from.
	if ns.mounter.IsDead(stagingPath) {
		if err := ns.restagePNFSVolume(ctx, req, stagingPath); err != nil {
			return err
		}
	} else if err := ns.healPNFSBacking(ctx, req.GetVolumeId(), req.GetStagingTargetPath()); err != nil {
		// Not fatal: the export serves through the metadata server without the
		// device, and the layout primer keeps healing it in the background. A
		// refused publish would keep the pod from running at all.
		klog.Warningf("pnfs: could not heal the namespace of %s before publishing it: %v",
			req.GetVolumeId(), err)
	}

	target := req.GetTargetPath()
	mounted, err := ns.mounter.EnsureDirectory(target)
	if err != nil {
		return err
	}
	if mounted {
		return nil
	}
	flags := append(req.GetVolumeCapability().GetMount().GetMountFlags(), "bind")
	if req.GetReadonly() {
		// As for a block volume's filesystem (publish.go): mount-utils binds
		// first and then remounts ro, because a bind ignores ro.
		flags = append(flags, "ro")
	}
	return ns.mounter.Mount(stagingPath, target, "", flags)
}
