// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The sweep that deletes the volumes under the root that no PV describes
// (design-controlplane-storage.md §5.8). Such a volume is left when the
// operator removed a gone node's PVs (§6.8) and the same machine joined again
// under its name with its root filesystem intact: nothing calls DeleteVolume
// for it any more, and the capacity computation keeps counting it.

package controlplanestorage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog"
)

const (
	// SweepInterval is how often the plugin sweeps after the first sweep at
	// startup.
	SweepInterval = 10 * time.Minute

	// sweepGrace is how old a volume's metadata has to be before the sweep
	// may delete it. CreateVolume returns before the provisioner creates the
	// PV, so a volume just created has no PV yet.
	sweepGrace = 10 * time.Minute

	// sweepTimeout bounds one sweep's calls to the API server, so a hung list
	// does not hold up every later sweep.
	sweepTimeout = time.Minute

	// claimPrefix starts every volume name: the provisioner names a volume
	// `pvc-<UID of its claim>`.
	claimPrefix = "pvc-"

	// leftoverDeletedReason is the reason of the event on the node's Node
	// object for each volume the sweep deletes.
	leftoverDeletedReason = "ControlPlaneVolumeLeftoverDeleted"
)

func leftoverMessage(name string) string {
	return fmt.Sprintf("Deleted control-plane volume %s, which no PersistentVolume on this node describes", name)
}

// RunSweeps sweeps and runs the rewrap pass (design §5.9.5) at once and then
// every interval until ctx is done. A failed pass is logged and the next one
// tries again.
func (d *Driver) RunSweeps(ctx context.Context, interval time.Duration) {
	for {
		sweepCtx, cancel := context.WithTimeout(ctx, sweepTimeout)
		if _, err := d.Sweep(sweepCtx); err != nil {
			klog.Errorf("sweep of %s: %v", d.cfg.Root, err)
		}
		cancel()
		rewrapCtx, cancel := context.WithTimeout(ctx, sweepTimeout)
		if _, err := d.Rewrap(rewrapCtx); err != nil {
			klog.Errorf("rewrap of %s: %v", d.cfg.Root, err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// Sweep deletes every volume under the root that no PV of this driver places
// on this node and no existing claim asks for, once its metadata is older than
// sweepGrace and nothing uses it. It returns the names it deleted. When either
// list cannot be read it deletes nothing.
func (d *Driver) Sweep(ctx context.Context) ([]string, error) {
	if d.deps.PersistentVolumes == nil || d.deps.PersistentVolumeClaims == nil {
		return nil, errors.New("no PersistentVolume or claim source configured")
	}
	pvs, err := d.deps.PersistentVolumes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list PersistentVolumes: %w", err)
	}
	pvcs, err := d.deps.PersistentVolumeClaims(ctx)
	if err != nil {
		return nil, fmt.Errorf("list PersistentVolumeClaims: %w", err)
	}
	keep := d.volumesPlacedHere(pvs)
	// A claim that still exists may still be waiting for its PV, which the
	// provisioner writes after CreateVolume returns, and retries.
	for i := range pvcs {
		keep[claimPrefix+string(pvcs[i].UID)] = true
	}

	metas, err := d.listMeta()
	if err != nil {
		return nil, err
	}
	var deleted []string
	var errs []error
	for _, m := range metas {
		if keep[m.Name] {
			continue
		}
		ok, err := d.sweepOne(m)
		if err != nil {
			errs = append(errs, fmt.Errorf("volume %s: %w", m.Name, err))
			continue
		}
		if ok {
			deleted = append(deleted, m.Name)
		}
	}
	return deleted, errors.Join(errs...)
}

// volumesPlacedHere returns the volume handles of this driver's PVs whose node
// affinity names this node.
func (d *Driver) volumesPlacedHere(pvs []corev1.PersistentVolume) map[string]bool {
	here := map[string]bool{}
	for i := range pvs {
		csi := pvs[i].Spec.CSI
		if csi == nil || csi.Driver != DriverName {
			continue
		}
		if placesOn(pvs[i].Spec.NodeAffinity, d.cfg.NodeID) {
			here[csi.VolumeHandle] = true
		}
	}
	return here
}

// placesOn reports whether a PV's node affinity names node under the
// driver's topology key.
func placesOn(affinity *corev1.VolumeNodeAffinity, node string) bool {
	if affinity == nil || affinity.Required == nil {
		return false
	}
	for _, term := range affinity.Required.NodeSelectorTerms {
		for _, expr := range term.MatchExpressions {
			if expr.Key == TopologyKey && expr.Operator == corev1.NodeSelectorOpIn &&
				slices.Contains(expr.Values, node) {
				return true
			}
		}
	}
	return false
}

// sweepOne deletes one volume no PV places here, under the lock every create
// and delete holds, when it is old enough and unused. It reports whether it
// deleted the volume.
func (d *Driver) sweepOne(m volumeMeta) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	st, err := os.Stat(d.metaPath(m.Name))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // deleted since the listing
	}
	if err != nil {
		return false, err
	}
	if d.deps.Now().Sub(st.ModTime()) <= sweepGrace {
		return false, nil
	}
	inUse, err := d.inUse(m)
	if err != nil || inUse {
		return false, err
	}
	if err := d.removeVolume(m.Name); err != nil {
		return false, err
	}
	klog.Infof("deleted volume %s, which no PersistentVolume on %s describes", m.Name, d.cfg.NodeID)
	if d.deps.Event != nil {
		d.deps.Event(leftoverDeletedReason, leftoverMessage(m.Name))
	}
	return true, nil
}

// inUse reports whether a volume is attached or mounted. Without a mounter
// a directory's mounts cannot be read, so it counts as in use.
func (d *Driver) inUse(m volumeMeta) (bool, error) {
	if _, attached, err := d.attachedImage(m.Name); err != nil || attached {
		return attached, err
	}
	if m.Backing != BackingDirectory {
		return false, nil
	}
	if d.deps.Mounter == nil {
		return true, nil
	}
	refs, err := d.deps.Mounter.GetMountRefs(d.dirPath(m.Name))
	if err != nil {
		return false, fmt.Errorf("read the mounts of %s: %w", d.dirPath(m.Name), err)
	}
	return len(refs) > 0, nil
}
