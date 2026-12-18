// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image the rebalancer runs.
//
// One resolver answers for every caller: the migration Jobs, the latency
// benchmark, and the injected rebalancer. The rebalancer binary ships in the
// operator's image, so all three run the operator's own release.

package volumemigration

import (
	"fmt"

	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
)

// RebalancerImage is the image every rebalancer pod runs: the operator's own,
// which carries the rebalancer binary, nvme-cli, and fio.
//
// There is no literal fallback. A pod that cannot be given the operator's image
// is not created, and the error names the variable to set, rather than a binary
// from some other release running against the host's fabric.
func RebalancerImage() (string, error) {
	image, err := ownimage.Operator()
	if err != nil {
		return "", fmt.Errorf("no rebalancer image: set %s to the operator's own image (%w)", ownimage.Env, err)
	}
	return image, nil
}
