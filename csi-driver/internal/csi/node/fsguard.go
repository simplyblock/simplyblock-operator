// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The filesystem a volume is recorded as carrying, and the volume the record was
// written for, kept on its PersistentVolumeClaim.
//
// The content reading refuses a device it cannot read, so a blank reading is a
// device whose first block is zero. The record is the second statement, kept
// away from the device: a volume formatted once has the annotation, and the
// filesystem layer does not format it on a blank first block alone. Because a
// claim can be recreated with its annotations over a new volume (a Velero
// file-system restore, a re-applied manifest), the record names the lvol it was
// written for. A record naming this volume is never overruled. One naming
// another volume, or none, is checked by a wider read, and the volume is
// formatted only when its head is zero throughout (layers.RecordedBlankSpan).
package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"k8s.io/klog"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/volstack/layers"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
	"github.com/simplyblock/csi-driver/internal/mount"
)

const (
	// annotationOnDiskFilesystem, set on a PersistentVolumeClaim, records the
	// filesystem that claim's volume was staged with and the lvol it was
	// written for, as <filesystem>@<lvol UUID>. The node plugin writes it after
	// every successful stage that finds it missing or different, and reads it
	// when a device reads blank. It does not choose the filesystem of a new
	// volume: the StorageClass does, and the record names it only for a volume
	// whose class names none.
	//
	// A value without the @ and the lvol was written before records named
	// their volume, by this driver or by hand. It is read as a record of no
	// named volume, and rewritten with the lvol on the volume's next
	// NodeStageVolume, including one that finds the volume already staged.
	annotationOnDiskFilesystem = "storage.simplyblock.io/on-disk-filesystem"

	// stagedFsTypeKey is the volume-context key under which the filesystem a
	// volume was staged with is recorded, alongside the other node-local keys
	// stashed at the staging path.
	stagedFsTypeKey = "stagedFsType"
)

// persistentVolumeClaimForVolume returns the PersistentVolumeClaim that owns the
// given CSI volume.
//
// The claim's namespace and name usually travel in the volume context: the
// external-provisioner runs with --extra-create-metadata, so CreateVolume was
// told which claim it was provisioning for and copied that into the context
// that became the PersistentVolume's volume attributes. A volume without them,
// provisioned by an older driver or by a hand-written PersistentVolume, is
// resolved the long way instead: find the PersistentVolume carrying this volume
// handle, and follow its claim reference.
func (ns *Server) persistentVolumeClaimForVolume(
	ctx context.Context,
	volumeID string,
	volumeContext map[string]string,
) (*corev1.PersistentVolumeClaim, error) {
	namespace := strings.TrimSpace(volumeContext[csicommon.CSIStorageNamespaceKey])
	name := strings.TrimSpace(volumeContext[csicommon.CSIStorageNameKey])

	if namespace == "" || name == "" {
		spdkVol, err := csicommon.ParseVolumeHandle(volumeID)
		if err != nil {
			return nil, fmt.Errorf("resolve claim for volume %s: %w", volumeID, err)
		}

		pv, err := ns.manager.PersistentVolumeByLogicalVolumeID(ctx, spdkVol.VolumeID)
		if err != nil {
			return nil, fmt.Errorf("resolve claim for volume %s: %w", volumeID, err)
		}
		if pv.Spec.ClaimRef == nil {
			return nil, fmt.Errorf(
				"resolve claim for volume %s: persistent volume %s is not bound to a claim",
				volumeID, pv.Name,
			)
		}
		namespace, name = pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name
	}

	return ns.manager.PersistentVolumeClaimByNamespaceAndName(ctx, namespace, name)
}

// recordedFilesystem returns the record the volume's claim carries: the
// filesystem, and whether the record was written for this volume, for another
// one, or names none. A claim with no annotation returns no record, which is the
// one reading under which a blank device is formatted with the filesystem the
// volume capability names.
//
// It errors on the other readings. A claim that cannot be read leaves the blank
// reading that led here unexplained, and a value naming a filesystem this driver
// does not create, or an @ with nothing on one side, is a record that cannot be
// understood. Under any of them whether the device holds data is still open, so
// staging fails rather than formatting through the doubt.
func (ns *Server) recordedFilesystem(
	ctx context.Context,
	volumeID string,
	volumeContext map[string]string,
) (layers.PriorRecord, error) {
	pvc, err := ns.persistentVolumeClaimForVolume(ctx, volumeID, volumeContext)
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.V(4).Infof("volume %s: no claim to read %s from: %v", volumeID, annotationOnDiskFilesystem, err)
		} else {
			klog.Warningf("volume %s: failed to read %s from its claim: %v", volumeID, annotationOnDiskFilesystem, err)
		}
		return layers.PriorRecord{}, err
	}

	value := strings.ToLower(strings.TrimSpace(pvc.Annotations[annotationOnDiskFilesystem]))
	if value == "" {
		return layers.PriorRecord{}, nil
	}
	fsType, lvolID, named := strings.Cut(value, "@")
	if !mount.Supported(fsType) {
		klog.Warningf(
			"claim %s/%s records on-disk filesystem %q, which this driver does not create; refusing to stage it",
			pvc.Namespace, pvc.Name, value,
		)
		return layers.PriorRecord{}, errors.New("unsupported filesystem type")
	}
	if !named {
		return layers.PriorRecord{FsType: fsType, Owner: layers.RecordOwnerUnnamed}, nil
	}
	if !lvol.IsCanonicalUUID(lvolID) {
		klog.Warningf("claim %s/%s records %q, whose @ names no lvol UUID; refusing to stage it",
			pvc.Namespace, pvc.Name, value)
		return layers.PriorRecord{}, fmt.Errorf("the %s record %q names no lvol UUID", annotationOnDiskFilesystem, value)
	}

	this, err := recordVolumeID(volumeID)
	if err != nil {
		return layers.PriorRecord{}, err
	}
	if lvolID != this {
		return layers.PriorRecord{FsType: fsType, Owner: layers.RecordOwnerAnotherVolume}, nil
	}
	return layers.PriorRecord{FsType: fsType, Owner: layers.RecordOwnerThisVolume}, nil
}

// recordVolumeID is the identity a record names its volume by: the lvol UUID of
// the volume handle, lowercased. It is unique to the volume and immutable with
// its PersistentVolume, and it is what a copied claim cannot carry for a new one.
func recordVolumeID(volumeID string) (string, error) {
	handle, err := csicommon.ParseVolumeHandle(volumeID)
	if err != nil {
		return "", fmt.Errorf("name the volume %s for its %s record: %w", volumeID, annotationOnDiskFilesystem, err)
	}
	return strings.ToLower(handle.VolumeID), nil
}

// recordOnDiskFilesystem writes the filesystem a volume was staged with onto its
// claim, together with the lvol it describes: <filesystem>@<lvol UUID>. From the
// first successful stage on, that is the record of what is actually down there,
// and naming the volume is what keeps a copy of the claim from vouching for a
// different one.
//
// It writes only when the claim does not already say exactly this, so a volume
// staged on every pod start costs one write in total rather than one per start.
// A record naming no volume, written before records named theirs, is rewritten
// with the lvol on its next stage, and so is a record copied from another volume.
// Nothing here can fail staging: the volume is formatted and mounted by the time
// this runs, and a claim that cannot be read or written is a lost note, not a
// broken mount.
func (ns *Server) recordOnDiskFilesystem(
	ctx context.Context,
	volumeID string,
	volumeContext map[string]string,
	fsType string,
) {
	if ns.kubeClient == nil || fsType == "" {
		return
	}

	lvolID, err := recordVolumeID(volumeID)
	if err != nil {
		klog.Warningf("volume %s: cannot record the on-disk filesystem: %v", volumeID, err)
		return
	}
	value := fsType + "@" + lvolID

	pvc, err := ns.persistentVolumeClaimForVolume(ctx, volumeID, volumeContext)
	if err != nil {
		klog.Warningf("volume %s: no claim to record the on-disk filesystem on: %v", volumeID, err)
		return
	}
	if pvc.Annotations[annotationOnDiskFilesystem] == value {
		return
	}

	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]string{annotationOnDiskFilesystem: value},
		},
	})
	if err != nil {
		klog.Warningf("volume %s: failed to build the %s patch: %v", volumeID, annotationOnDiskFilesystem, err)
		return
	}

	// A merge patch of the one key, so a concurrent writer of any other
	// annotation on this claim is left alone.
	if _, err := ns.kubeClient.CoreV1().PersistentVolumeClaims(pvc.Namespace).Patch(
		ctx, pvc.Name, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		klog.Warningf(
			"volume %s: failed to record %s=%s on claim %s/%s: %v",
			volumeID, annotationOnDiskFilesystem, value, pvc.Namespace, pvc.Name, err,
		)
		return
	}
	klog.Infof("volume %s: recorded %s=%s on claim %s/%s",
		volumeID, annotationOnDiskFilesystem, value, pvc.Namespace, pvc.Name)
}

// rerecordStagedFilesystem writes the record of a volume that is already staged,
// from the filesystem its stash says it was staged with. It is how a record
// written before records named their volume is upgraded on a volume that never
// takes the fresh stage again: kubelet calls NodeStageVolume for a staged volume
// whenever a pod using it starts on the node, and on the restage of a dead mount.
// Like recordOnDiskFilesystem, it never fails the call it runs under.
func (ns *Server) rerecordStagedFilesystem(ctx context.Context, volumeID, stagingParentPath string) {
	if ns.kubeClient == nil {
		return
	}
	stashed, err := lookupVolumeContext(stagingParentPath)
	if err != nil {
		klog.V(4).Infof("volume %s: no stash to record the on-disk filesystem from: %v", volumeID, err)
		return
	}
	ns.recordOnDiskFilesystem(ctx, volumeID, stashed, strings.TrimSpace(stashed[stagedFsTypeKey]))
}
