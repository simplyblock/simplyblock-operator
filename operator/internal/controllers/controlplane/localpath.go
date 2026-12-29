// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// local-path-provisioner after it left the prerequisites
// (design-controlplane-storage.md §4.3 and §11). A fresh install never gets
// it. One the operator installed earlier is kept upgraded while a volume of it
// exists and the flag allows, and released, never deleted, once none does,
// because claims outside the control plane may use it.

package controlplane

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
)

// provisionedByAnnotation names the provisioner that created a PV.
const provisionedByAnnotation = "pv.kubernetes.io/provisioned-by"

// maintainLocalPath upgrades a local-path-provisioner the operator installed
// while it still holds volumes, and reports a control plane whose claims
// depend on one that is gone.
func (r *ControlPlaneReconciler) maintainLocalPath(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, opts prerequisites.InstallOptions,
) error {
	lp := prerequisites.LocalPathProvisioner
	state, err := lp.State(ctx, r.Client, opts)
	if err != nil {
		return err
	}

	// Claims that name no class were bound by whatever was the default when
	// the database was created, which on these installs was local-path.
	if state == prerequisites.Absent && storageClassOf(cp) == "" {
		exists, err := r.databaseExists(ctx, cp)
		if err != nil {
			return err
		}
		if exists {
			r.announceOnce(cp, "localpath-missing/"+cp.Namespace, corev1.EventTypeWarning,
				LocalPathProvisionerMissing, "the control plane's claims name no StorageClass and no "+
					"local-path-provisioner serves them; new claims bind to the default class or stay Pending, "+
					"and the operator no longer installs local-path-provisioner")
		}
		return nil
	}

	if !cp.Spec.Source.Local.Prerequisites.InstallsLocalPathProvisioner() {
		return nil
	}
	if state != prerequisites.Outdated && state != prerequisites.Current {
		return nil
	}
	holds, err := r.localPathHoldsVolumes(ctx)
	if err != nil {
		return err
	}
	if !holds {
		r.announceOnce(cp, "localpath-released", corev1.EventTypeNormal, LocalPathProvisionerReleased,
			"no PersistentVolume of local-path-provisioner is left, so the operator stopped upgrading "+
				"the one it installed; it stays in place for any other claim using it")
		return nil
	}
	if state == prerequisites.Outdated {
		if err := lp.Install(ctx, r.Client, opts); err != nil {
			r.emit(cp, corev1.EventTypeWarning, PrerequisiteOutdated,
				fmt.Sprintf("upgrading %s failed: %v", lp.Name, err))
		}
	}
	return nil
}

// localPathHoldsVolumes reports whether any PV was provisioned by
// local-path-provisioner.
func (r *ControlPlaneReconciler) localPathHoldsVolumes(ctx context.Context) (bool, error) {
	var pvs corev1.PersistentVolumeList
	if err := r.List(ctx, &pvs); err != nil {
		return false, fmt.Errorf("listing PersistentVolumes of local-path-provisioner: %w", err)
	}
	for _, pv := range pvs.Items {
		if pv.Annotations[provisionedByAnnotation] == prerequisites.LocalPathProvisionerName {
			return true, nil
		}
	}
	return false, nil
}

// announceOnce emits an event the first time this process sees its key.
func (r *ControlPlaneReconciler) announceOnce(
	cp *simplyblockv1alpha2.ControlPlane, key, eventType, reason, message string,
) {
	if _, seen := r.announced.LoadOrStore(key, true); !seen {
		r.emit(cp, eventType, reason, message)
	}
}
