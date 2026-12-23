// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A test for the guest's state as metrics, against a /proc tree in a temporary
// directory and fixed answers from the role, watchdog, and paths.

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

// One export lost a path, one was not looked at yet, and one client has the
// entry of its old connection beside the current one.
func TestTheGuestsStateIsReported(t *testing.T) {
	p := newFakeProc(t)
	for id, age := range map[int]int{5: 40, 6: 2} {
		p.write(fmt.Sprintf("fs/nfsd/clients/%d/info", id), fmt.Sprintf(
			"seconds from last renew: %d\nname: \"worker-3\"\npnfs mds read bytes: 0\npnfs mds write bytes: 0\n", age))
	}
	m := &GuestMetrics{
		ProcRoot: p.root,
		Role:     func() nfsexportrpc.Role { return nfsexportrpc.RoleActive },
		StuckFor: func() time.Duration { return 90 * time.Second },
		Paths: func() map[string]nvmeof.PathState {
			return map[string]nvmeof.PathState{"/a": {Expected: 2, Live: 1}, "/new": {}}
		},
	}
	want := `# HELP simplyblock_pnfs_mds_client_last_renew_seconds Seconds since an NFS client last renewed its lease.
# TYPE simplyblock_pnfs_mds_client_last_renew_seconds gauge
simplyblock_pnfs_mds_client_last_renew_seconds{client="worker-3"} 2
# HELP simplyblock_pnfs_mds_export_paths_count NVMe-oF paths of an export's volume, expected and live.
# TYPE simplyblock_pnfs_mds_export_paths_count gauge
simplyblock_pnfs_mds_export_paths_count{export="/a",state="expected"} 2
simplyblock_pnfs_mds_export_paths_count{export="/a",state="live"} 1
# HELP simplyblock_pnfs_mds_nfsd_stuck_seconds How long nfsd has completed no request while it had work.
# TYPE simplyblock_pnfs_mds_nfsd_stuck_seconds gauge
simplyblock_pnfs_mds_nfsd_stuck_seconds 90
# HELP simplyblock_pnfs_mds_role_state 1 for the role the guest has, and 0 for the others.
# TYPE simplyblock_pnfs_mds_role_state gauge
simplyblock_pnfs_mds_role_state{role="Active"} 1
simplyblock_pnfs_mds_role_state{role="Promoting"} 0
simplyblock_pnfs_mds_role_state{role="Standby"} 0
`
	if err := testutil.CollectAndCompare(m, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}
