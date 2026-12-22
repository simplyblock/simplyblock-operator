// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which of the eight CSI sidecar images (internal/csisidecars) a deployment gets.
//
// The versions are this operator release's, pinned in internal/csisidecars, and
// spec.sidecarImages overrides one at a time. The field
// exists so that a pin a Helm release made survives the adoption of that
// release's deployment. A sidecar the release left at its chart default takes the
// pinned version instead, so a deployment that never made a choice is not frozen at
// a tag nobody maintains.
//
// Specified by operator/docs/designs/crd-redesign/design-simplyblockdriver.md
// §3.1 and §4.3.

package driver

import (
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/csisidecars"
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
				c.Image = csisidecars.Snapshotter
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
	snapshotMetadata    string
}

func sidecars(d *simplyblockv1alpha2.SimplyblockDriver) resolvedSidecars {
	o := d.Spec.SidecarImages
	return resolvedSidecars{
		provisioner:         orDefault(string(o.Provisioner), csisidecars.Provisioner),
		attacher:            orDefault(string(o.Attacher), csisidecars.Attacher),
		resizer:             orDefault(string(o.Resizer), csisidecars.Resizer),
		snapshotter:         orDefault(string(o.Snapshotter), csisidecars.Snapshotter),
		healthMonitor:       orDefault(string(o.HealthMonitor), csisidecars.HealthMonitor),
		nodeDriverRegistrar: orDefault(string(o.NodeDriverRegistrar), csisidecars.NodeDriverRegistrar),
		csiAddons:           orDefault(string(o.CSIAddons), csisidecars.CSIAddons),
		snapshotMetadata:    orDefault(string(o.SnapshotMetadata), csisidecars.SnapshotMetadata),
	}
}

func orDefault(override, fallback string) string {
	if override != "" {
		return override
	}
	return fallback
}
