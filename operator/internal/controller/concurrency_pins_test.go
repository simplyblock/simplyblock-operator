// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that the controllers of this package which depend on running one
// reconcile at a time keep one worker when the operator raises the
// controller-wide default (--max-concurrent-reconciles), and that the ones with
// a deliberate value of their own keep it.

package controller

import (
	"testing"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	workv1 "open-cluster-management.io/api/work/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"

	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

// raisedDefault is a controller-wide default above one, as the operator sets it.
var raisedDefault = config.Controller{MaxConcurrentReconciles: 4}

func TestControllersThatMustRunSeriallyKeepOneWorker(t *testing.T) {
	scheme := testsupport.NewScheme(t, clientgoscheme.AddToScheme, workv1.Install)

	cases := []struct {
		controller string
		setup      func(ctrl.Manager) error
		want       int
	}{
		// Lock release reads the holder from the cache and patches without a
		// resourceVersion precondition.
		{"replicationops", (&ReplicationOpsReconciler{}).SetupWithManager, 1},
		// The shared bubble namespace work is deleted after a cache list finds no
		// other live drill.
		{"testfailover", (&TestFailoverReconciler{}).SetupWithManager, 1},
		// One per StorageCluster, and kept at one on purpose.
		{"volumerebalancer", (&VolumeRebalancerReconciler{}).SetupWithManager, 1},
		{"storagenodelatency", (&StorageNodeLatencyReconciler{}).SetupWithManager, 1},
		// Its own value, raised for a metadata server restart.
		{"nfsexport", (&NFSExportReconciler{}).SetupWithManager, nfsExportConcurrency},
	}
	for _, tc := range cases {
		t.Run(tc.controller, func(t *testing.T) {
			workers := testsupport.Workers(t, scheme, raisedDefault, tc.setup)
			got, ok := workers[tc.controller]
			if !ok {
				t.Fatalf("no controller %q among %v", tc.controller, workers)
			}
			if got != tc.want {
				t.Errorf("%s runs %d workers under a default of %d, want %d",
					tc.controller, got, raisedDefault.MaxConcurrentReconciles, tc.want)
			}
		})
	}
}
