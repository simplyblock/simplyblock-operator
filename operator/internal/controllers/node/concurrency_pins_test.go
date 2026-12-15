// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that the controllers of this package which depend on running one
// reconcile at a time keep one worker when the operator raises the
// controller-wide default (--max-concurrent-reconciles), and that the others
// take the raised default.

package node

import (
	"testing"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"

	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

func TestNodeControllersUnderARaisedDefault(t *testing.T) {
	scheme := testsupport.NewScheme(t, clientgoscheme.AddToScheme)
	raised := config.Controller{MaxConcurrentReconciles: 4}

	cases := []struct {
		controller string
		setup      func(ctrl.Manager) error
		want       int
	}{
		// The HostMaintenance gate counts the windows in flight from the cache
		// and then admits one, guarded only by this process's memory of what
		// it admitted.
		{"storagenodeops", (&StorageNodeOpsReconciler{}).SetupWithManager, 1},
		// A CheckHealth action calls StorageDeviceHealthMonitor.CheckHealth,
		// which writes its smartFail map without a lock.
		{"storagedeviceops", (&StorageDeviceOpsReconciler{}).SetupWithManager, 1},
		// No state shared between clusters: the raised default applies.
		{"storagenode-remote", (&RemoteNodeReconciler{}).SetupWithManager, 4},
	}
	for _, tc := range cases {
		t.Run(tc.controller, func(t *testing.T) {
			workers := testsupport.Workers(t, scheme, raised, tc.setup)
			got, ok := workers[tc.controller]
			if !ok {
				t.Fatalf("no controller %q among %v", tc.controller, workers)
			}
			if got != tc.want {
				t.Errorf("%s runs %d workers under a default of %d, want %d",
					tc.controller, got, raised.MaxConcurrentReconciles, tc.want)
			}
		})
	}
}
