// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The images a driver deployment runs: the plugin, the seven sidecars, and
// the pNFS metadata server, resolved once per reconcile through the image list
// (operator/docs/designs/design-image-list.md §6). An image the driver's spec
// sets wins through images.For. Otherwise, the list decides, and the images
// this repository builds follow the operator's own registry and tag, which is
// the pairing every release is tested as.

package driver

import (
	"context"
	"fmt"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// driverImages is every image one deployment runs.
type driverImages struct {
	// plugin is the CSI plugin both workloads run, and the node's
	// nvme-tcp module init container.
	plugin string
	// sidecars are the CSI sidecars of the two workloads.
	sidecars resolvedSidecars
}

// resolvedSidecars is the image each sidecar runs.
type resolvedSidecars struct {
	provisioner         string
	attacher            string
	resizer             string
	snapshotter         string
	healthMonitor       string
	nodeDriverRegistrar string
	csiAddons           string
}

// resolveImages resolves the plugin and the sidecars of d. The snapshotter
// follows the newest group snapshot version the cluster serves, which the
// list's alternatives choose by.
func resolveImages(ctx context.Context, r *images.Resolver, d *simplyblockv1alpha2.SimplyblockDriver) (driverImages, error) {
	if r == nil {
		return driverImages{}, fmt.Errorf("no image resolver is configured")
	}
	var out driverImages
	for name, dst := range map[images.Name]*string{
		images.SPDKCSI:                            &out.plugin,
		images.CSIProvisioner:                     &out.sidecars.provisioner,
		images.CSIAttacher:                        &out.sidecars.attacher,
		images.CSIResizer:                         &out.sidecars.resizer,
		images.CSISnapshotter:                     &out.sidecars.snapshotter,
		images.CSIExternalHealthMonitorController: &out.sidecars.healthMonitor,
		images.CSINodeDriverRegistrar:             &out.sidecars.nodeDriverRegistrar,
		images.CSIAddons:                          &out.sidecars.csiAddons,
	} {
		res, err := r.Resolve(ctx, name, images.For(d))
		if err != nil {
			return driverImages{}, err
		}
		*dst = res.Image
	}
	return out, nil
}

// pluginImage is the CSI plugin's image alone. It asks the cluster nothing,
// so an error is a configuration nothing can deploy rather than a passing
// failure of the API server, which the snapshotter's resolution can be.
func pluginImage(ctx context.Context, r *images.Resolver, d *simplyblockv1alpha2.SimplyblockDriver) (string, error) {
	if r == nil {
		return "", fmt.Errorf("no image resolver is configured")
	}
	res, err := r.Resolve(ctx, images.SPDKCSI, images.For(d))
	if err != nil {
		return "", err
	}
	return res.Image, nil
}

// MDSImage is the pNFS metadata server's image, which the MDS StatefulSet and
// the mds-proxy DaemonSet run.
func MDSImage(ctx context.Context, r *images.Resolver, d *simplyblockv1alpha2.SimplyblockDriver) (string, error) {
	if r == nil {
		return "", fmt.Errorf("no image resolver is configured")
	}
	res, err := r.Resolve(ctx, images.PNFSMDS, images.For(d))
	if err != nil {
		return "", err
	}
	return res.Image, nil
}
