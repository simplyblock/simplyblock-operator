// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The seven CSI sidecar images, and which of them a deployment gets.
//
// The versions below are this operator release's, meaning the combination it was
// tested against, and spec.sidecarImages overrides one at a time. The field
// exists so that a pin a Helm release made survives the adoption of that
// release's deployment; a sidecar the release left at its chart default takes the
// version here instead, so a deployment that never made a choice is not frozen at
// a tag nobody maintains.
//
// On OpenShift the provisioner, attacher, resizer, and node-driver-registrar
// run as Red Hat's builds instead, which OpenShift CSI certification accepts
// without a build of our own being certified. They come from
// registry.redhat.io, which needs the pull secret every OpenShift cluster has
// and no other cluster does, so every other distribution keeps the set above.
//
// Specified by operator/docs/designs/crd-redesign/design-simplyblockdriver.md
// §3.1 and §4.3.

package driver

import (
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/simplyblock/atlas/inventory"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The pinned set. Moving one of these is a driver rollout for every deployment
// that has not overridden it, so it is a deliberate edit rather than a bump.
const (
	defaultProvisionerImage = "quay.io/simplyblock-io/csi-provisioner:v5.1.0"
	defaultAttacherImage    = "quay.io/simplyblock-io/csi-attacher:v4.7.0"
	// defaultResizerImage is upstream's v1.14.0, which sets a claim's
	// status.allocatedResources (RecoverVolumeExpansionFailure, on by default
	// in this release). Kubernetes 1.34 made the recovery GA, and from there the
	// storage e2e suite checks the field after every expansion, which v1.12.0
	// left at zero. Pulled from quay.io/simplyblock-io like every other
	// sidecar, so one mirror rule covers an air-gapped installation.
	defaultResizerImage             = "quay.io/simplyblock-io/csi-resizer:v1.14.0"
	defaultSnapshotterImage         = "quay.io/simplyblock-io/csi-snapshotter:v8.2.0"
	defaultHealthMonitorImage       = "quay.io/simplyblock-io/csi-external-health-monitor-controller:v0.14.0"
	defaultNodeDriverRegistrarImage = "quay.io/simplyblock-io/csi-node-driver-registrar:v2.12.0"
	// defaultCSIAddonsImage is the kubernetes-csi-addons sidecar, pinned at the
	// same v0.15.0 the chart's controller-manager runs (design P0-5). It is the
	// upstream image (quay.io/csiaddons/k8s-sidecar) copied unchanged to
	// quay.io/simplyblock-io, so an air-gapped installation mirrors one
	// registry namespace for every image the driver runs.
	defaultCSIAddonsImage = "quay.io/simplyblock-io/csi-addons-k8s-sidecar:v0.15.0"
)

// The csi-snapshotter releases for the newer versions of
// groupsnapshot.storage.k8s.io. A release watches VolumeGroupSnapshotClass at
// one version only (8.2, the default above, watches v1beta1), so the sidecar is
// picked by the version the cluster serves (withGroupSnapshotAPI). Mirrored
// under quay.io/simplyblock-io like the rest of the pinned set.
const (
	snapshotterImageV1beta2 = "quay.io/simplyblock-io/csi-snapshotter:v8.4.0"
	snapshotterImageV1      = "quay.io/simplyblock-io/csi-snapshotter:v8.7.0"
)

// Red Hat's builds of four sidecars, from the OpenShift 4.22 release (tag
// v4.22.0-202611210521), pinned by the digest of their multi-architecture
// manifest list. Each carries its upstream release: csi-provisioner 6.2,
// csi-attacher 4.11, csi-resizer 2.1, and csi-node-driver-registrar 2.16. One
// set runs on every OpenShift version the bundle supports. Kubernetes below
// 1.34 serves no storage.k8s.io/v1 VolumeAttributesClass, so on those versions
// the provisioner and the resizer leave the feature off.
//
// The snapshotter stays upstream because its release is picked by the
// group snapshot API version the cluster serves (withGroupSnapshotAPI), and
// the health monitor and the csi-addons sidecar have no Red Hat build.
//
// The Makefile lists the same four in the CSV's relatedImages, and
// TestTheBundleListsTheOpenShiftSidecarImages holds the two together.
const (
	openShiftProvisionerImage         = "registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9@sha256:a98c005d267bad6283399c087e8ef763cb1475f100f0dd95af1bacfc506eacb4"
	openShiftAttacherImage            = "registry.redhat.io/openshift4/ose-csi-external-attacher-rhel9@sha256:15249e46272479dccdc009bf785213b318da14d279dbb968b0468da0bb2935e8"
	openShiftResizerImage             = "registry.redhat.io/openshift4/ose-csi-external-resizer-rhel9@sha256:13d557b88ef9feb803f3b79bf8a4ad37b1038564e4aa2700ffe360de9584d94c"
	openShiftNodeDriverRegistrarImage = "registry.redhat.io/openshift4/ose-csi-node-driver-registrar-rhel9@sha256:f94e2e21bb13248391e902e543e9a6fdb637070128ec9c68a0e06da43b5a3bf6"
)

// withDistributionSidecars sets the sidecars the cluster's distribution runs
// its own builds of, where the deployment did not set the image.
//
// It applies to a built pod spec, by container name, as withGroupSnapshotAPI
// does, so the workload builders stay independent of the distribution.
func withDistributionSidecars(
	spec *corev1.PodSpec, d *simplyblockv1alpha2.SimplyblockDriver, distribution inventory.Distribution,
) {
	if distribution != inventory.DistributionOpenShift {
		return
	}
	o := d.Spec.SidecarImages
	images := map[string]string{
		"csi-provisioner": orDefault(string(o.Provisioner), openShiftProvisionerImage),
		"csi-attacher":    orDefault(string(o.Attacher), openShiftAttacherImage),
		"csi-resizer":     orDefault(string(o.Resizer), openShiftResizerImage),
		"csi-registrar":   orDefault(string(o.NodeDriverRegistrar), openShiftNodeDriverRegistrarImage),
	}
	for i := range spec.Containers {
		if image, ok := images[spec.Containers[i].Name]; ok {
			spec.Containers[i].Image = image
		}
	}
}

// csiVolumeGroupSnapshotGate is the sidecar flag that turns group snapshots on
// or off, without its value.
const csiVolumeGroupSnapshotGate = "--feature-gates=CSIVolumeGroupSnapshot="

// withGroupSnapshotAPI sets the csi-snapshotter sidecar for the version of
// groupsnapshot.storage.k8s.io the cluster serves, the empty string for none.
//
// The sidecar is the release that watches that version, and its group snapshot
// gate is on. Where the cluster serves no version the gate is off, so the
// sidecar serves VolumeSnapshots without a watch that fails on every retry; it
// has to be said, because 8.7 turns the gate on by default. An image the
// deployment set is kept: which version it watches is the deployment's to know.
func withGroupSnapshotAPI(
	sts *appsv1.StatefulSet, d *simplyblockv1alpha2.SimplyblockDriver, version string,
) *appsv1.StatefulSet {
	containers := sts.Spec.Template.Spec.Containers
	for i := range containers {
		c := &containers[i]
		if c.Name != "csi-snapshotter" {
			continue
		}
		if d.Spec.SidecarImages.Snapshotter == "" {
			switch version {
			case "v1":
				c.Image = snapshotterImageV1
			case "v1beta2":
				c.Image = snapshotterImageV1beta2
			default:
				c.Image = defaultSnapshotterImage
			}
		}
		gate := csiVolumeGroupSnapshotGate + strconv.FormatBool(version != "")
		args := slices.DeleteFunc(c.Args, func(arg string) bool {
			return strings.HasPrefix(arg, csiVolumeGroupSnapshotGate)
		})
		c.Args = append(args, gate)
	}
	return sts
}

// resolvedSidecars is the image each sidecar runs, after the overrides.
type resolvedSidecars struct {
	provisioner         string
	attacher            string
	resizer             string
	snapshotter         string
	healthMonitor       string
	nodeDriverRegistrar string
	csiAddons           string
}

func sidecars(d *simplyblockv1alpha2.SimplyblockDriver) resolvedSidecars {
	o := d.Spec.SidecarImages
	return resolvedSidecars{
		provisioner:         orDefault(string(o.Provisioner), defaultProvisionerImage),
		attacher:            orDefault(string(o.Attacher), defaultAttacherImage),
		resizer:             orDefault(string(o.Resizer), defaultResizerImage),
		snapshotter:         orDefault(string(o.Snapshotter), defaultSnapshotterImage),
		healthMonitor:       orDefault(string(o.HealthMonitor), defaultHealthMonitorImage),
		nodeDriverRegistrar: orDefault(string(o.NodeDriverRegistrar), defaultNodeDriverRegistrarImage),
		csiAddons:           orDefault(string(o.CSIAddons), defaultCSIAddonsImage),
	}
}

func orDefault(override, fallback string) string {
	if override != "" {
		return override
	}
	return fallback
}
