// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The metrics of the metadata server's takeovers: how many, how long, and how
// often a promotion could not fence. The events say the same and expire.

package mdsfailover

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	takeoversTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "simplyblock_pnfs_mds_takeovers_total",
			Help: "Metadata server takeovers that completed, by cause: First, Deleted, and Lost.",
		},
		[]string{"cluster", "cause"},
	)

	takeoverDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "simplyblock_pnfs_mds_takeover_duration_seconds",
			Help:    "Time from the decision to take over to every export being served, without the detection before it.",
			Buckets: []float64{0.5, 1, 2, 5, 10, 15, 20, 30, 60, 120, 300},
		},
		[]string{"cluster", "cause"},
	)

	fenceFailuresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "simplyblock_pnfs_mds_fence_failures_total",
			Help: "Promotions of a metadata server that failed or were refused, each of which is retried.",
		},
		[]string{"cluster"},
	)
)

func init() {
	ctrlmetrics.Registry.MustRegister(takeoversTotal, takeoverDurationSeconds, fenceFailuresTotal)
}
