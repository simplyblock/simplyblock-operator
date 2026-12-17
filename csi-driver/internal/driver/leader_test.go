// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the lease the controller plugin holds around the work no sidecar
// elects for: with leader election on, the consistency-group label watcher
// runs on one replica only.

package driver

import (
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/simplyblock/csi-driver/internal/config"
)

func TestLabelWatcherLeaseIsPerDriverAndNamespace(t *testing.T) {
	client := fake.NewClientset()
	conf := &config.Config{
		DriverName:              "csi.simplyblock.io",
		PodName:                 "simplyblock-csi-controller-7d9f-abcde",
		LeaderElection:          true,
		LeaderElectionNamespace: "simplyblock",
	}

	lease := labelWatcherLease(conf, client)

	if lease.Client == nil {
		t.Fatal("leader election is on, and the watcher runs unguarded")
	}
	if lease.Namespace != "simplyblock" {
		t.Errorf("lease namespace = %q, want simplyblock", lease.Namespace)
	}
	// A Lease name is a DNS subdomain, and two drivers in one namespace must
	// not share one.
	if lease.Name != "spdkcsi-cg-membership-csi-simplyblock-io" {
		t.Errorf("lease name = %q, want spdkcsi-cg-membership-csi-simplyblock-io", lease.Name)
	}
	if lease.Identity != conf.PodName {
		t.Errorf("lease identity = %q, want the pod name %q", lease.Identity, conf.PodName)
	}
}

// Leader election off is today's single replica: the watcher runs without a
// lease and needs no lease permissions.
func TestLabelWatcherRunsUnguardedWithLeaderElectionOff(t *testing.T) {
	conf := &config.Config{DriverName: "csi.simplyblock.io", PodName: "p"}

	if lease := labelWatcherLease(conf, fake.NewClientset()); lease.Client != nil {
		t.Error("leader election is off, and the watcher still waits for a lease")
	}
}
