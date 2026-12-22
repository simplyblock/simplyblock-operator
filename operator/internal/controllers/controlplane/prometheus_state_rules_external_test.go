// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node controller imports this package, and the driver's is another
// controller's, so a test that reads either beside this one lives outside it.

package controlplane_test

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/driver"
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

// A monitor whose label or port the pods do not have scrapes nothing, and the
// alert over it never fires.
func TestTheMDSMonitorFindsTheMDSPods(t *testing.T) {
	d := &simplyblockv1alpha2.SimplyblockDriver{
		ObjectMeta: metav1.ObjectMeta{Name: "simplyblock", Namespace: "simplyblock"},
		Spec: simplyblockv1alpha2.SimplyblockDriverSpec{
			Image: "registry.example/spdkcsi:v1",
			PNFS:  simplyblockv1alpha2.DriverPNFS{MDS: &simplyblockv1alpha2.DriverPNFSMDS{Image: "registry.example/mds:v1"}},
		},
	}
	_, sts, err := driver.MDSObjects(d, "11111111-2222-3333-4444-555555555555", nil)
	if err != nil {
		t.Fatal(err)
	}
	label, port := controlplane.MDSMetricsMonitorSpec()
	if _, ok := sts.Spec.Template.Labels[label]; !ok {
		t.Errorf("the monitor selects pods by the label %q, which the metadata server's do not carry", label)
	}
	for _, p := range sts.Spec.Template.Spec.Containers[0].Ports {
		if p.Name == port {
			return
		}
	}
	t.Errorf("the monitor scrapes the port %q, which the metadata server's pods do not name", port)
}
