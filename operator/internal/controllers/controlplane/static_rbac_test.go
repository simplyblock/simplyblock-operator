// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The control plane binds the roles the install ships and writes none of its
// own (#183).

package controlplane

import (
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac/workloadrbactest"
)

// Regression: #183. The control plane, its Prometheus, and the FoundationDB
// operator each came with roles the operator wrote, which needed escalate.
func TestTheControlPlaneBindsShippedRolesAndWritesNone(t *testing.T) {
	cp := monitoredControlPlane()
	objects := managementAPIObjects(cp)
	objects = append(objects, prometheusObjects(cp)...)
	objects = append(objects, foundationDBObjects(cp, fdbSpread{})...)
	workloadrbactest.AssertBindsOnlyShippedRoles(t, objects)
}
