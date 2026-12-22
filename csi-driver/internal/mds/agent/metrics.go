// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The guest's own state as metrics, looked up at each scrape from what this
// package already holds or reads.

package agent

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/simplyblock/atlas/nfsexport/nfsexportrpc"
	"github.com/simplyblock/atlas/nvmeof"
)

var (
	roleDesc = prometheus.NewDesc("simplyblock_pnfs_mds_role_state",
		"1 for the role the guest has, and 0 for the others.", []string{"role"}, nil)
	stuckDesc = prometheus.NewDesc("simplyblock_pnfs_mds_nfsd_stuck_seconds",
		"How long nfsd has completed no request while it had work.", nil, nil)
	pathsDesc = prometheus.NewDesc("simplyblock_pnfs_mds_export_paths_count",
		"NVMe-oF paths of an export's volume, expected and live.", []string{"export", "state"}, nil)
	renewDesc = prometheus.NewDesc("simplyblock_pnfs_mds_client_last_renew_seconds",
		"Seconds since an NFS client last renewed its lease.", []string{"client"}, nil)
)

// GuestMetrics collects the guest's state. Its functions may not block.
type GuestMetrics struct {
	// ProcRoot is /proc, or a test's tree.
	ProcRoot string
	Role     func() nfsexportrpc.Role
	StuckFor func() time.Duration
	Paths    func() map[string]nvmeof.PathState
}

// Describe implements prometheus.Collector.
func (m *GuestMetrics) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{roleDesc, stuckDesc, pathsDesc, renewDesc} {
		ch <- desc
	}
}

// Collect implements prometheus.Collector.
func (m *GuestMetrics) Collect(ch chan<- prometheus.Metric) {
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	roles := map[nfsexportrpc.Role]float64{
		nfsexportrpc.RoleStandby: 0, nfsexportrpc.RolePromoting: 0, nfsexportrpc.RoleActive: 0,
	}
	roles[m.Role()] = 1
	for role, value := range roles {
		gauge(roleDesc, value, role.String())
	}
	gauge(stuckDesc, m.StuckFor().Seconds())
	for export, paths := range m.Paths() {
		// Zero expected is an export whose paths were not looked at yet.
		if paths.Expected > 0 {
			gauge(pathsDesc, float64(paths.Expected), export, "expected")
			gauge(pathsDesc, float64(paths.Live), export, "live")
		}
	}
	// A reconnected client has two entries for a while. The recent one counts.
	renewed := map[string]float64{}
	for _, c := range readClientMDSData(m.ProcRoot) {
		if age, ok := renewed[c.Name]; !ok || c.RenewAge < age {
			renewed[c.Name] = c.RenewAge
		}
	}
	for client, age := range renewed {
		gauge(renewDesc, age, client)
	}
}
