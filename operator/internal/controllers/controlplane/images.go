// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The images the control-plane install deploys beside the control plane: the
// FoundationDB operator, monitor, and exporter, Prometheus, and the NUMA
// device plugin. They come from the image list (images.yaml), resolved once at
// setup, so the workload builders stay functions of the ControlPlane. None of
// these entries names an API version or rejects a distribution, so their
// resolution cannot change while the operator runs. The control plane's own
// image is the ControlPlane's spec.source.local.image.

package controlplane

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// installEntries are the list's entries this package deploys.
var installEntries = []images.Name{
	images.FDBKubernetesOperator,
	images.FDBKubernetesMonitor,
	images.FoundationDBExporter,
	images.Prometheus,
	images.NUMAPlugin,
}

var installImages atomic.Pointer[map[images.Name]string]

// SetImageResolver resolves every image the install deploys, once at startup
// before any reconciler is set up, since the ControlPlane and ControlPlaneOps
// reconcilers both build workloads from them. It fails when
// one does not resolve, and when the FoundationDB monitor's tag is not the
// database version this package writes, since the FoundationDB operator builds
// the database's image from that tag.
func SetImageResolver(ctx context.Context, r *images.Resolver) error {
	if err := r.List().CheckFoundationDBVersion(fdbVersionString); err != nil {
		return err
	}
	resolved := make(map[images.Name]string, len(installEntries))
	for _, name := range installEntries {
		res, err := r.Resolve(ctx, name)
		if err != nil {
			return fmt.Errorf("resolve the control-plane install's images: %w", err)
		}
		resolved[name] = res.Image
	}
	installImages.Store(&resolved)
	return nil
}

// image is the resolved image of one of installEntries. It is empty before
// SetImageResolver ran, which only a test that sets nothing sees.
func image(name images.Name) string {
	m := installImages.Load()
	if m == nil {
		return ""
	}
	return (*m)[name]
}
