// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image the rebalancer runs, and the migration settings a cluster gets when
// it states none.
//
// One resolution answers for every caller: the migration Jobs, the latency
// benchmark, and the injected rebalancer. The image list's rebalancer entry
// decides (images.yaml): the cluster's own rebalancerImage in
// spec.volumeMigrationSettings, then SIMPLYBLOCK_REBALANCER_IMAGE where the
// deployment sets it, then the rebalancer of the operator's own release.

package volumemigration

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
)

// RebalancerImageEnvVar names the rebalancer image a deployment pins. The
// chart sets it to the operator's tag unless told otherwise, so it is the way
// to run a rebalancer from a different tag than the operator. The resolver
// reads it as the override of the rebalancer entry.
const RebalancerImageEnvVar = "SIMPLYBLOCK_REBALANCER_IMAGE"

// RebalancerImage is the image a rebalancer runs for cluster, which may be nil
// for a namespace that has no StorageCluster yet.
//
// There is no literal fallback. A Job that cannot be given the operator's
// release fails with a sentence naming what to set, rather than running a
// binary from some other release against the host's fabric.
func RebalancerImage(ctx context.Context, r *images.Resolver, cluster *simplyblockv1alpha2.StorageCluster) (string, error) {
	if r == nil {
		return "", fmt.Errorf("no rebalancer image: no image resolver is configured")
	}
	var key client.ObjectKey
	var opts []images.Option
	if cluster != nil {
		key = client.ObjectKeyFromObject(cluster)
		opts = append(opts, images.For(cluster))
	}
	res, err := r.ResolveForCluster(ctx, key, images.Rebalancer, opts...)
	if err != nil {
		return "", fmt.Errorf(
			"no rebalancer image: set spec.volumeMigrationSettings.rebalancerImage on the "+
				"StorageCluster, %s on the operator's deployment, or %s to the operator's "+
				"own image (%w)",
			RebalancerImageEnvVar, ownimage.Env, err)
	}
	return res.Image, nil
}

// GetConfig is the cluster's migration settings with the rebalancer image
// resolved. cluster may be nil.
//
// An image that cannot be resolved is left unset, which the latency benchmark
// and the rebalancer injector both read as the rebalancer not being configured.
func GetConfig(
	ctx context.Context, r *images.Resolver, cluster *simplyblockv1alpha2.StorageCluster,
) simplyblockv1alpha2.VolumeMigrationSettings {
	var spec *simplyblockv1alpha2.VolumeMigrationSettings
	if cluster != nil {
		spec = cluster.Spec.VolumeMigrationSettings
	}
	settings := ptr.From(spec, simplyblockv1alpha2.VolumeMigrationSettings{})
	if image, err := RebalancerImage(ctx, r, cluster); err == nil {
		settings.RebalancerImage = ptr.To(image)
	}
	return settings
}
