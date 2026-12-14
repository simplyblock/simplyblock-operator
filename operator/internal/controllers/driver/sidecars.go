// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The group snapshot gate of the csi-snapshotter sidecar. Which snapshotter
// release runs is the image list's choice (images.yaml), by the newest
// groupsnapshot.storage.k8s.io version the cluster serves.
//
// Specified by operator/docs/designs/crd-redesign/design-simplyblockdriver.md
// §3.1 and §4.3.

package driver

import (
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
)

// csiVolumeGroupSnapshotGate is the sidecar flag that turns group snapshots on
// or off, without its value.
const csiVolumeGroupSnapshotGate = "--feature-gates=CSIVolumeGroupSnapshot="

// withGroupSnapshotAPI sets the csi-snapshotter sidecar's group snapshot gate
// for the version of groupsnapshot.storage.k8s.io the cluster serves, the
// empty string for none.
//
// Where the cluster serves a version the gate is on, and the image list has
// chosen the release that watches it. Where it serves none the gate is off, so
// the sidecar serves VolumeSnapshots without a watch that fails on every retry;
// it has to be said, because 8.7 turns the gate on by default.
func withGroupSnapshotAPI(sts *appsv1.StatefulSet, version string) *appsv1.StatefulSet {
	containers := sts.Spec.Template.Spec.Containers
	for i := range containers {
		c := &containers[i]
		if c.Name != "csi-snapshotter" {
			continue
		}
		gate := csiVolumeGroupSnapshotGate + strconv.FormatBool(version != "")
		args := slices.DeleteFunc(c.Args, func(arg string) bool {
			return strings.HasPrefix(arg, csiVolumeGroupSnapshotGate)
		})
		c.Args = append(args, gate)
	}
	return sts
}
