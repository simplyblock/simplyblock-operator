// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node controller imports this package, so a test that reads both lives
// outside it.

package controlplane_test

import (
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/driver"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/node"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// Where a cluster sets no capacity warning, the DeviceNearlyFull event falls
// back to node.DefaultNearlyFullPercent, and the alert must fall back to the
// same.
func TestTheDeviceAlertFallsBackToTheEventsDefault(t *testing.T) {
	if want := float64(node.DefaultNearlyFullPercent) / 100; controlplane.DeviceNearlyFullDefaultRatio != want {
		t.Errorf("the alert falls back to %g, the event to %g", controlplane.DeviceNearlyFullDefaultRatio, want)
	}
}

// A monitor whose label or port the pods do not have scrapes nothing.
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
	spec := fmt.Sprint(controlplane.MDSMonitor("simplyblock").Object["spec"])
	if _, ok := sts.Spec.Template.Labels[utils.LabelMDSClusterID]; !ok || !strings.Contains(spec, utils.LabelMDSClusterID) {
		t.Errorf("the monitor and the pods do not share the label %s: %s", utils.LabelMDSClusterID, spec)
	}
	for _, p := range sts.Spec.Template.Spec.Containers[0].Ports {
		if strings.Contains(spec, "port:"+p.Name+" ") {
			return
		}
	}
	t.Errorf("the monitor scrapes a port the pods do not name: %s", spec)
}

// U-126 in test-plan-simplyblockdriver.md: the monitor selects the pods the
// driver controller applies, and scrapes the port of every sidecar.
func TestTheCSISidecarMonitorFindsEverySidecar(t *testing.T) {
	u := controlplane.CSISidecarMonitor("simplyblock")
	app, _, _ := unstructured.NestedString(u.Object, "spec", "selector", "matchLabels", "app")
	if app != utils.CSIControllerAppLabel {
		t.Errorf("the monitor selects app=%q, the pods carry %q", app, utils.CSIControllerAppLabel)
	}
	endpoints, _, err := unstructured.NestedSlice(u.Object, "spec", "podMetricsEndpoints")
	if err != nil {
		t.Fatal(err)
	}
	scraped := map[any]bool{}
	for _, e := range endpoints {
		scraped[e.(map[string]any)["port"]] = true
	}
	for _, m := range utils.CSISidecarMetricsPorts {
		if !scraped[m.PortName] {
			t.Errorf("the monitor does not scrape %s of %s", m.PortName, m.Container)
		}
	}
}
