// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The images a driver deploys today, written out, so the tests hold the
// default each sidecar resolves to rather than comparing a constant with
// itself. The image list (images.yaml at the repository root) changes none of
// them.

package driver

import (
	"context"
	"slices"
	"testing"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

const (
	wantProvisionerImage         = "quay.io/simplyblock-io/csi-provisioner:v5.1.0"
	wantAttacherImage            = "quay.io/simplyblock-io/csi-attacher:v4.7.0"
	wantResizerImage             = "quay.io/simplyblock-io/csi-resizer:v1.14.0"
	wantSnapshotterImage         = "quay.io/simplyblock-io/csi-snapshotter:v8.2.0"
	wantSnapshotterImageV1beta2  = "quay.io/simplyblock-io/csi-snapshotter:v8.4.0"
	wantSnapshotterImageV1       = "quay.io/simplyblock-io/csi-snapshotter:v8.7.0"
	wantHealthMonitorImage       = "quay.io/simplyblock-io/csi-external-health-monitor-controller:v0.14.0"
	wantNodeDriverRegistrarImage = "quay.io/simplyblock-io/csi-node-driver-registrar:v2.12.0"
	wantCSIAddonsImage           = "quay.io/simplyblock-io/csi-addons-k8s-sidecar:v0.15.0"
)

// testSidecars are the sidecars a driver that pins none resolves to.
var testSidecars = resolvedSidecars{
	provisioner:         wantProvisionerImage,
	attacher:            wantAttacherImage,
	resizer:             wantResizerImage,
	snapshotter:         wantSnapshotterImage,
	healthMonitor:       wantHealthMonitorImage,
	nodeDriverRegistrar: wantNodeDriverRegistrarImage,
	csiAddons:           wantCSIAddonsImage,
}

// testImages are the images the workload builders are given in tests that
// are not about images.
var testImages = driverImages{plugin: testImage, sidecars: testSidecars}

// mdsImageOf is the metadata server image the reconciler resolves for d: its
// spec.pnfs.mds.image where it sets one.
func mdsImageOf(t testing.TB, d *simplyblockv1alpha2.SimplyblockDriver) string {
	t.Helper()
	image, err := MDSImage(context.Background(), testResolver(t), d)
	if err != nil {
		t.Fatalf("resolve the metadata server image: %v", err)
	}
	return image
}

// servingGroupSnapshot answers the newest group snapshot version as version,
// where the entry asks about it.
func servingGroupSnapshot(version string) images.NewestFunc {
	return func(_ context.Context, _ string, versions ...string) (string, error) {
		if slices.Contains(versions, version) {
			return version, nil
		}
		return "", nil
	}
}

// testResolver is a resolver over the repository's image list.
func testResolver(t testing.TB, edit ...func(*images.Config)) *images.Resolver {
	t.Helper()
	return imagestest.Resolver(t, edit...)
}

// resolvedFor resolves d's images on a cluster whose newest served group
// snapshot version is groupVersion, under the operator image operator.
func resolvedFor(t *testing.T, d *simplyblockv1alpha2.SimplyblockDriver, operator, groupVersion string) (driverImages, error) {
	t.Helper()
	r := testResolver(t, func(c *images.Config) {
		c.OperatorImage = operator
		c.Newest = servingGroupSnapshot(groupVersion)
	})
	return resolveImages(t.Context(), r, d)
}

// sidecarsOf resolves d's sidecars on a cluster serving no group snapshot
// version.
func sidecarsOf(t *testing.T, d *simplyblockv1alpha2.SimplyblockDriver) resolvedSidecars {
	t.Helper()
	imgs, err := resolvedFor(t, d, imagestest.OperatorImage, "")
	if err != nil {
		t.Fatalf("resolve the driver's images: %v", err)
	}
	return imgs.sidecars
}
