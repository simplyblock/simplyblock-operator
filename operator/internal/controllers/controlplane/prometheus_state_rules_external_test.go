// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node controller imports this package, so a test that reads both lives
// outside it.

package controlplane_test

import (
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/node"
)

// Where a cluster sets no capacity warning, the DeviceNearlyFull event falls
// back to node.DefaultNearlyFullPercent, and the alert must fall back to the
// same.
func TestTheDeviceAlertFallsBackToTheEventsDefault(t *testing.T) {
	if want := float64(node.DefaultNearlyFullPercent) / 100; controlplane.DeviceNearlyFullDefaultRatio != want {
		t.Errorf("the alert falls back to %g, the event to %g", controlplane.DeviceNearlyFullDefaultRatio, want)
	}
}
