// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package csisidecars pins the CSI sidecar images this operator release
// deploys. It is its own package because two installs run sidecars: the
// SimplyblockDriver's (internal/controllers/driver) and the control plane's
// local storage driver (internal/controllers/controlplane), and the driver
// package already imports the controlplane package.
//
// The versions are this operator release's, meaning the combination it was
// tested against. Moving one is a driver rollout for every deployment that has
// not overridden it, so it is a deliberate edit rather than a bump.
package csisidecars

const (
	Provisioner = "quay.io/simplyblock-io/csi-provisioner:v5.1.0"
	Attacher    = "quay.io/simplyblock-io/csi-attacher:v4.7.0"
	// Resizer is upstream's v1.14.0, which sets a claim's
	// status.allocatedResources (RecoverVolumeExpansionFailure, on by default
	// in this release). Kubernetes 1.34 made the recovery GA, and from there the
	// storage e2e suite checks the field after every expansion, which v1.12.0
	// left at zero. Pulled from quay.io/simplyblock-io like every other
	// sidecar, so one mirror rule covers an air-gapped installation.
	Resizer             = "quay.io/simplyblock-io/csi-resizer:v1.14.0"
	Snapshotter         = "quay.io/simplyblock-io/csi-snapshotter:v8.2.0"
	HealthMonitor       = "quay.io/simplyblock-io/csi-external-health-monitor-controller:v0.14.0"
	NodeDriverRegistrar = "quay.io/simplyblock-io/csi-node-driver-registrar:v2.12.0"
	// CSIAddons is the kubernetes-csi-addons sidecar, pinned at the same
	// v0.15.0 the chart's controller-manager runs (design P0-5). It is the
	// upstream image (quay.io/csiaddons/k8s-sidecar) copied unchanged to
	// quay.io/simplyblock-io, so an air-gapped installation mirrors one
	// registry namespace for every image the driver runs.
	CSIAddons = "quay.io/simplyblock-io/csi-addons-k8s-sidecar:v0.15.0"
	// SnapshotMetadata is upstream's external-snapshot-metadata v1.2.0
	// (registry.k8s.io/sig-storage/csi-snapshot-metadata), the first release
	// that honors --audience, copied to quay.io/simplyblock-io like the rest of
	// the set.
	SnapshotMetadata = "quay.io/simplyblock-io/csi-snapshot-metadata:v1.2.0"
)
