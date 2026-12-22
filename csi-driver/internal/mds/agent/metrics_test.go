// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the guest's own state as metrics, against a /proc tree in a
// temporary directory and fixed answers from the role, watchdog, and paths.

package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/simplyblock/atlas/nfsexport/nfsexportrpc"
	"github.com/simplyblock/atlas/nvmeof"
)

func guestMetrics(t *testing.T, p *fakeProc) *GuestMetrics {
	t.Helper()
	return &GuestMetrics{
		ProcRoot: p.root,
		Role:     func() nfsexportrpc.Role { return nfsexportrpc.RoleStandby },
		StuckFor: func() time.Duration { return 0 },
		Paths:    func() map[string]nvmeof.PathState { return nil },
	}
}

// renewal writes the info of a client that last renewed its lease age seconds
// ago.
func (p *fakeProc) renewal(id int, name string, age int) {
	p.write(fmt.Sprintf("fs/nfsd/clients/%d/info", id),
		fmt.Sprintf("clientid: 0x%x\nstatus: confirmed\nseconds from last renew: %d\nname: %q\n", id, age, name))
}

func wantMetric(t *testing.T, m *GuestMetrics, name, series string) {
	t.Helper()
	var want strings.Builder
	for _, d := range []struct{ name, help string }{
		{roleMetric, roleHelp}, {stuckMetric, stuckHelp}, {pathsMetric, pathsHelp}, {renewMetric, renewHelp},
	} {
		if d.name == name {
			fmt.Fprintf(&want, "# HELP %s %s\n# TYPE %s gauge\n%s\n", name, d.help, name, series)
		}
	}
	if err := testutil.CollectAndCompare(m, strings.NewReader(want.String()), name); err != nil {
		t.Error(err)
	}
}

func TestTheGuestsRoleIsOneForTheCurrentRoleOnly(t *testing.T) {
	m := guestMetrics(t, newFakeProc(t))
	m.Role = func() nfsexportrpc.Role { return nfsexportrpc.RoleActive }
	wantMetric(t, m, roleMetric, `simplyblock_pnfs_mds_role_state{role="Active"} 1
simplyblock_pnfs_mds_role_state{role="Promoting"} 0
simplyblock_pnfs_mds_role_state{role="Standby"} 0`)
}

func TestAStuckNFSDIsReportedInSeconds(t *testing.T) {
	m := guestMetrics(t, newFakeProc(t))
	wantMetric(t, m, stuckMetric, `simplyblock_pnfs_mds_nfsd_stuck_seconds 0`)
	m.StuckFor = func() time.Duration { return 90 * time.Second }
	wantMetric(t, m, stuckMetric, `simplyblock_pnfs_mds_nfsd_stuck_seconds 90`)
}

// An export that lost a path shows fewer live than expected. One not looked at
// yet has no counts: zero of zero would read as an export with no path.
func TestAnExportsPathsAreCountedOnceTheyWereLookedAt(t *testing.T) {
	m := guestMetrics(t, newFakeProc(t))
	m.Paths = func() map[string]nvmeof.PathState {
		return map[string]nvmeof.PathState{
			"/exports/a":   {Expected: 2, Live: 1},
			"/exports/b":   {Expected: 2, Live: 0},
			"/exports/new": {},
		}
	}
	wantMetric(t, m, pathsMetric, `simplyblock_pnfs_mds_export_paths_count{export="/exports/a",state="expected"} 2
simplyblock_pnfs_mds_export_paths_count{export="/exports/a",state="live"} 1
simplyblock_pnfs_mds_export_paths_count{export="/exports/b",state="expected"} 2
simplyblock_pnfs_mds_export_paths_count{export="/exports/b",state="live"} 0`)
}

// A client that reconnected has two entries for a while. The newer one says
// how long ago the client was heard from, and two series of one name would
// fail the whole scrape.
func TestAClientsLastRenewalIsItsMostRecentOne(t *testing.T) {
	p := newFakeProc(t)
	p.renewal(5, worker3Name, 40)
	p.renewal(6, worker3Name, 2)
	p.renewal(7, "Linux NFSv4.2 worker-4", 11)
	p.write("fs/nfsd/clients/8/info", "clientid: 0x8\nname: \"no renewal\"\n")
	wantMetric(t, guestMetrics(t, p), renewMetric,
		`simplyblock_pnfs_mds_client_last_renew_seconds{client="Linux NFSv4.2 worker-3.ocp.simplyblock.ai"} 2
simplyblock_pnfs_mds_client_last_renew_seconds{client="Linux NFSv4.2 worker-4"} 11`)
}
