// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The guest's own state as metrics: its role, whether nfsd is stuck, every
// export's paths, and when each client was last heard from. All of it is held
// or read elsewhere in this package, and is looked up at the scrape.

package agent

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/simplyblock/atlas/nfsexport/nfsexportrpc"
	"github.com/simplyblock/atlas/nvmeof"
)

const (
	roleMetric  = "simplyblock_pnfs_mds_role_state"
	roleHelp    = "1 for the role the metadata server guest has, and 0 for the others."
	stuckMetric = "simplyblock_pnfs_mds_nfsd_stuck_seconds"
	stuckHelp   = "How long nfsd has completed no request while it had work, and 0 while it completes them."
	pathsMetric = "simplyblock_pnfs_mds_export_paths_count"
	pathsHelp   = "NVMe-oF paths of an export's volume: those published, and those live."
	renewMetric = "simplyblock_pnfs_mds_client_last_renew_seconds"
	renewHelp   = "Seconds since an NFS client last renewed its lease."
)

var (
	roleDesc  = prometheus.NewDesc(roleMetric, roleHelp, []string{"role"}, nil)
	stuckDesc = prometheus.NewDesc(stuckMetric, stuckHelp, nil, nil)
	pathsDesc = prometheus.NewDesc(pathsMetric, pathsHelp, []string{"export", "state"}, nil)
	renewDesc = prometheus.NewDesc(renewMetric, renewHelp, []string{"client"}, nil)
)

// GuestMetrics is a collector of the guest's state. Every function is called
// at each scrape and may not block.
type GuestMetrics struct {
	// ProcRoot is /proc, or a test's tree.
	ProcRoot string
	Role     func() nfsexportrpc.Role
	StuckFor func() time.Duration
	Paths    func() map[string]nvmeof.PathState
}

// Describe implements prometheus.Collector.
func (m *GuestMetrics) Describe(ch chan<- *prometheus.Desc) {
	ch <- roleDesc
	ch <- stuckDesc
	ch <- pathsDesc
	ch <- renewDesc
}

// Collect implements prometheus.Collector.
func (m *GuestMetrics) Collect(ch chan<- prometheus.Metric) {
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}

	current := m.Role()
	for _, role := range []nfsexportrpc.Role{
		nfsexportrpc.RoleStandby, nfsexportrpc.RolePromoting, nfsexportrpc.RoleActive,
	} {
		value := 0.0
		if role == current {
			value = 1
		}
		gauge(roleDesc, value, role.String())
	}

	gauge(stuckDesc, m.StuckFor().Seconds())

	for export, paths := range m.Paths() {
		// Not reconciled yet, so nothing is known of its paths.
		if paths.Expected == 0 {
			continue
		}
		gauge(pathsDesc, float64(paths.Expected), export, "expected")
		gauge(pathsDesc, float64(paths.Live), export, "live")
	}

	for client, age := range clientRenewals(m.ProcRoot) {
		gauge(renewDesc, age, client)
	}
}

// clientRenewals is how many seconds ago each client renewed its lease, by
// name. A client that reconnected has two entries for a while, and the more
// recent one counts.
func clientRenewals(root string) map[string]float64 {
	out := map[string]float64{}
	for _, fields := range readClientInfos(root) {
		age, err := strconv.ParseFloat(fields["seconds from last renew"], 64)
		if err != nil {
			continue
		}
		if prev, ok := out[fields["name"]]; !ok || age < prev {
			out[fields["name"]] = age
		}
	}
	return out
}
