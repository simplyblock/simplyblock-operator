// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Lease the controller plugin holds around the consistency-group label
// watcher, the one piece of its work no CSI sidecar elects for. It is here
// rather than beside the watcher because the choice to elect is the process's
// configuration, which only the driver's start-up reads.

package driver

import (
	"os"
	"strings"

	"k8s.io/client-go/kubernetes"

	"github.com/simplyblock/csi-driver/internal/config"
	sbkube "github.com/simplyblock/csi-driver/internal/kubernetes"
)

// labelWatcherLeasePrefix starts the watcher's Lease name; the driver name
// follows, so two drivers in one namespace hold two leases.
const labelWatcherLeasePrefix = "spdkcsi-cg-membership-"

// labelWatcherLease is the watcher's election. With leader election off it
// carries no client, and the watcher runs unguarded, as a single replica
// always has.
func labelWatcherLease(conf *config.Config, kube kubernetes.Interface) sbkube.LeaderConfig {
	if !conf.LeaderElection {
		return sbkube.LeaderConfig{}
	}
	identity := conf.PodName
	if identity == "" {
		identity, _ = os.Hostname()
	}
	return sbkube.LeaderConfig{
		Client:    kube,
		Namespace: conf.LeaderElectionNamespace,
		// Dots replaced with dashes, as the sidecars name their leases.
		Name:     labelWatcherLeasePrefix + strings.ReplaceAll(conf.DriverName, ".", "-"),
		Identity: identity,
	}
}
