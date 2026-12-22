// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The driver binds the roles the install ships and writes none of its own (#183).

package driver

import (
	"testing"

	"k8s.io/utils/ptr"

	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac/workloadrbactest"
)

// Regression: #183. The driver wrote its own ClusterRoles and Roles, which
// needed escalate on every role. Every feature that adds RBAC is on here.
func TestTheDriverBindsShippedRolesAndWritesNone(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.EnableCSIAddons = ptr.To(true)
	d.Spec.EnableSnapshotMetadata = ptr.To(true)
	r := &SimplyblockDriverReconciler{Scheme: reconcilerScheme(t), Snapshots: servingCluster}

	objects := append(desiredSet(t, r, d), mdsProxySCCBinding(d))
	workloadrbactest.AssertBindsOnlyShippedRoles(t, objects)
}
