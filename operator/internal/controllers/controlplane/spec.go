// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The reads of ControlPlane.spec that more than one file needs.
//
// They exist because spec.source is two optional members of which exactly one is
// set, so every read of anything under it is a nil check the API server's CEL
// rule has already made. Doing it once here means a builder reads the image
// rather than the source, and a controller asks whether the control plane is
// managed rather than unpacking a pointer.

package controlplane

import (
	"context"
	"fmt"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// localImage is the image the control plane's workloads run: status.image,
// which recordImage sets at the first install and an upgrade moves, else the
// spec's own, and empty for a remote control plane. The workload builders call
// it rather than reaching through the source themselves.
func localImage(cp *simplyblockv1alpha2.ControlPlane) string {
	local := cp.Spec.Source.Local
	if local == nil {
		return ""
	}
	if cp.Status.Image != "" {
		return cp.Status.Image
	}
	return string(local.Image)
}

// foundationDBSpecOf is the sizing block, which is optional inside an optional
// member. A nil return is the API's defaults rather than an error.
func foundationDBSpecOf(cp *simplyblockv1alpha2.ControlPlane) *simplyblockv1alpha2.FoundationDBSpec {
	if local := cp.Spec.Source.Local; local != nil {
		return local.FoundationDB
	}
	return nil
}

// storageClassOf is the StorageClass of the control plane's volumes: the one
// the spec names, else the one the operator chose on Amazon EKS and recorded
// in the status. Empty leaves the claims to the cluster's default class.
func storageClassOf(cp *simplyblockv1alpha2.ControlPlane) string {
	if fdb := foundationDBSpecOf(cp); fdb != nil && fdb.StorageClassName != "" {
		return fdb.StorageClassName
	}
	return cp.Status.StorageClassName
}

// apiReplicas is how many management API instances to run. Two is the default
// and the number the phases assume: a single instance makes Degraded unreachable
// for this component and turns every restart into an outage.
func apiReplicas(local *simplyblockv1alpha2.LocalControlPlane) int32 {
	if local == nil || local.Replicas == nil {
		return 2
	}
	return *local.Replicas
}

// isLocal reports whether the operator installs this control plane. It is the
// branch every path in the reconciler takes first, and the one the operations
// are refused on.
func isLocal(cp *simplyblockv1alpha2.ControlPlane) bool {
	return cp.Spec.Source.Local != nil
}

// isManaged reports whether the control plane already exists somewhere the
// operator does not own. A source with neither member set is neither, which is
// what the reconciler reports rather than guessing at.
func isManaged(cp *simplyblockv1alpha2.ControlPlane) bool {
	return cp.Spec.Source.Managed != nil
}

// recordImage records the image a local control plane runs, once: the
// simplyblock entry resolved for the ControlPlane, its spec first, then an
// installation override, then the release's default. Afterward, only an
// upgrade operation moves it, because the entry is rollout: Upgrade and a
// changed resolution is pending rather than rolled (design-image-list.md §8.5).
func (r *ControlPlaneReconciler) recordImage(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	if cp.Spec.Source.Local == nil || cp.Status.Image != "" {
		return nil
	}
	image, err := resolvedControlPlaneImage(ctx, r.Images, cp)
	if err != nil {
		return err
	}
	return r.writeStatus(ctx, cp, func(status *simplyblockv1alpha2.ControlPlaneStatus) {
		if status.Image == "" {
			status.Image = image
		}
	})
}

// resolvedControlPlaneImage is the simplyblock entry resolved for cp. Without a
// resolver it is the spec's own image, as it was before the list.
func resolvedControlPlaneImage(
	ctx context.Context, r *images.Resolver, cp *simplyblockv1alpha2.ControlPlane,
) (string, error) {
	if r == nil {
		if image := string(cp.Spec.Source.Local.Image); image != "" {
			return image, nil
		}
		return "", fmt.Errorf("ControlPlane %s names no image and no image resolver is configured", cp.Name)
	}
	res, err := r.Resolve(ctx, images.Simplyblock, images.For(cp))
	if err != nil {
		return "", fmt.Errorf("resolve the control plane's image: %w", err)
	}
	return res.Image, nil
}
