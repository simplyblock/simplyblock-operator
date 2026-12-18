// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image the rebalancer runs, and the migration settings a cluster gets when
// it states none.
//
// One resolver answers for every caller: the migration Jobs, the latency
// benchmark, and the injected rebalancer. The rebalancer binary ships in the
// operator's image, so all three run the operator's own release unless a
// cluster pins something else.

package volumemigration

import (
	"fmt"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
)

// RebalancerImage is the image a rebalancer runs for a cluster with these
// settings: the cluster's own pin, then the operator's own image, which the
// rebalancer binary ships in.
//
// There is no literal fallback. A Job that cannot be given the operator's
// image fails with a sentence naming what to set, rather than running a binary
// from some other release against the host's fabric.
func RebalancerImage(spec *simplyblockv1alpha2.VolumeMigrationSettings) (string, error) {
	if spec != nil {
		if image := ptr.From(spec.RebalancerImage, ""); image != "" {
			return image, nil
		}
	}
	image, err := ownimage.Operator()
	if err != nil {
		return "", fmt.Errorf(
			"no rebalancer image: set spec.volumeMigrationSettings.rebalancerImage on the "+
				"StorageCluster, or %s to the operator's own image (%w)",
			ownimage.Env, err)
	}
	return image, nil
}

// GetConfig is the cluster's migration settings with the rebalancer image
// resolved where the cluster pins none.
//
// An image that cannot be resolved is left unset, which the latency benchmark
// and the rebalancer injector both read as the rebalancer not being configured.
func GetConfig(spec *simplyblockv1alpha2.VolumeMigrationSettings) simplyblockv1alpha2.VolumeMigrationSettings {
	settings := ptr.From(spec, simplyblockv1alpha2.VolumeMigrationSettings{})
	if image, err := RebalancerImage(spec); err == nil {
		settings.RebalancerImage = ptr.To(image)
	}
	return settings
}
