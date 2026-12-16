// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a steady-state pass learns of the control plane's local storage
// driver: the nodes holding volumes without a size limit, the plugin as a
// component, and the removal of PVs whose node is gone. Scenarios U-61 to
// U-69 of test-plan-controlplane-storage.md.

package controlplane

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// driverPV is a PV of driver on node, with backing in its volume context.
func driverPV(name, driver, node, backing string, phase corev1.PersistentVolumePhase) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{provisionerFinalizer}},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
				Driver: driver, VolumeHandle: name,
				VolumeAttributes: map[string]string{localStorageBackingAttribute: backing},
			}},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key: localStorageTopologyKey, Operator: corev1.NodeSelectorOpIn, Values: []string{node},
				}}}},
			}},
		},
		Status: corev1.PersistentVolumeStatus{Phase: phase},
	}
}

func readyNode(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}},
	}
}

func report(t *testing.T, r *ControlPlaneReconciler, cp *simplyblockv1alpha2.ControlPlane) localStorageReport {
	t.Helper()
	got, err := r.observeLocalStorage(context.Background(), cp)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestUnboundedNodesAreTheDirectoryVolumesNodes(t *testing.T) { // U-61 to U-64
	for _, tc := range []struct {
		id   string
		pvs  []client.Object
		want []string
	}{
		{"U-61", nil, nil},
		{"U-62", []client.Object{
			driverPV("pv-1", LocalStorageDriverName, "b", "Directory", corev1.VolumeBound),
			driverPV("pv-2", LocalStorageDriverName, "a", "LoopFile", corev1.VolumeBound),
		}, []string{"b"}},
		{"U-63", []client.Object{
			driverPV("pv-1", LocalStorageDriverName, "c", "Directory", corev1.VolumeBound),
			driverPV("pv-2", LocalStorageDriverName, "b", "Directory", corev1.VolumeBound),
			driverPV("pv-3", LocalStorageDriverName, "b", "Directory", corev1.VolumeBound),
		}, []string{"b", "c"}},
		{"U-64", []client.Object{
			driverPV("pv-1", "other.csi.example.com", "b", "Directory", corev1.VolumeBound),
		}, nil},
	} {
		t.Run(tc.id, func(t *testing.T) {
			cp := localClassControlPlane()
			r, _ := storageReconciler(t, append([]client.Object{cp, readyNode("a", corev1.ConditionTrue),
				readyNode("b", corev1.ConditionTrue), readyNode("c", corev1.ConditionTrue)}, tc.pvs...)...)
			got := report(t, r, cp).status.UnboundedNodes
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("unboundedNodes = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAPluginAtZeroDegradesTheControlPlane(t *testing.T) { // U-65
	cp := localClassControlPlane()
	r, _ := storageReconciler(t, cp, pluginDaemonSet(3, 0))
	comp := report(t, r, cp).component
	if comp.Name != ComponentLocalStorage || comp.Essential || comp.Desired != 3 || comp.Ready != 0 {
		t.Fatalf("component = %+v", comp)
	}
	phase, _ := derivePhase(true, "", []simplyblockv1alpha2.ControlPlaneComponentStatus{comp})
	if phase != simplyblockv1alpha2.ControlPlanePhaseDegraded {
		t.Fatalf("phase = %s, want Degraded", phase)
	}
}

func TestAReleasedVolumeOfAGoneNodeIsRemoved(t *testing.T) { // U-66
	cp := localClassControlPlane()
	pv := driverPV("pv-1", LocalStorageDriverName, "gone", "LoopFile", corev1.VolumeReleased)
	r, _ := storageReconciler(t, cp, pv)
	report(t, r, cp)
	var after corev1.PersistentVolume
	if err := r.Get(context.Background(), client.ObjectKey{Name: "pv-1"}, &after); err == nil {
		t.Fatalf("the PV is still there: finalizers %v", after.Finalizers)
	}
	if r.Recorder.(*recordingRecorder).count(ControlPlaneVolumeOrphanRemoved) != 1 {
		t.Fatal("no ControlPlaneVolumeOrphanRemoved event")
	}
}

func TestVolumesThatMayStillServeAreLeftAlone(t *testing.T) { // U-67 to U-69
	for _, tc := range []struct {
		id   string
		objs []client.Object
	}{
		{"U-67 node NotReady", []client.Object{readyNode("n", corev1.ConditionFalse),
			driverPV("pv-1", LocalStorageDriverName, "n", "LoopFile", corev1.VolumeReleased)}},
		{"U-68 still bound", []client.Object{
			driverPV("pv-1", LocalStorageDriverName, "gone", "LoopFile", corev1.VolumeBound)}},
		{"U-69 another driver", []client.Object{
			driverPV("pv-1", "other.csi.example.com", "gone", "LoopFile", corev1.VolumeReleased)}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			cp := localClassControlPlane()
			r, tr := storageReconciler(t, append([]client.Object{cp}, tc.objs...)...)
			report(t, r, cp)
			if n := tr.wrote("PersistentVolume"); n != 0 {
				t.Fatalf("%d PV writes", n)
			}
			var pv corev1.PersistentVolume
			if err := r.Get(context.Background(), client.ObjectKey{Name: "pv-1"}, &pv); err != nil {
				t.Fatalf("the PV is gone: %v", err)
			}
		})
	}
}

func TestAnUnboundedVolumeIsAnnouncedOncePerProcess(t *testing.T) {
	cp := localClassControlPlane()
	r, _ := storageReconciler(t, cp, readyNode("b", corev1.ConditionTrue),
		driverPV("pv-1", LocalStorageDriverName, "b", "Directory", corev1.VolumeBound))
	for range 3 {
		report(t, r, cp)
	}
	if n := r.Recorder.(*recordingRecorder).count(ControlPlaneVolumeUnbounded); n != 1 {
		t.Fatalf("%d ControlPlaneVolumeUnbounded events, want 1", n)
	}
}

// The steady state publishes the driver's part of the status while its class
// is in use, and none otherwise.
func TestSteadyStatePublishesLocalStorage(t *testing.T) {
	mountedCA(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		class string
		want  bool
	}{
		{"local class", LocalStorageClassName, true},
		{"platform class", gkeClass, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := localControlPlane()
			cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseAvailable
			cp.Status.StorageClassName = tc.class
			r, _ := storageReconciler(t, cp, vanillaNode, readyNode("b", corev1.ConditionTrue),
				driverPV("pv-1", LocalStorageDriverName, "b", "Directory", corev1.VolumeBound))
			r.Prober = &stubProber{ready: true}
			if _, err := r.steadyState(ctx, cp, tasksHold{}); err != nil {
				t.Fatal(err)
			}
			var got simplyblockv1alpha2.ControlPlane
			if err := r.Get(ctx, client.ObjectKeyFromObject(cp), &got); err != nil {
				t.Fatal(err)
			}
			hasComponent := slices.ContainsFunc(got.Status.Components,
				func(c simplyblockv1alpha2.ControlPlaneComponentStatus) bool { return c.Name == ComponentLocalStorage })
			if (got.Status.LocalStorage != nil) != tc.want || hasComponent != tc.want {
				t.Fatalf("localStorage = %+v, component listed %v, want both %v",
					got.Status.LocalStorage, hasComponent, tc.want)
			}
			if tc.want && !reflect.DeepEqual(got.Status.LocalStorage.UnboundedNodes, []string{"b"}) {
				t.Fatalf("unboundedNodes = %v", got.Status.LocalStorage.UnboundedNodes)
			}
		})
	}
}

func TestTheDriversMetricsCarryTheirLabels(t *testing.T) {
	cp := localClassControlPlane()
	r, _ := storageReconciler(t, cp, readyNode("b", corev1.ConditionTrue), capacityOn("b", "20G"),
		driverPV("pv-1", LocalStorageDriverName, "b", "Directory", corev1.VolumeBound),
		driverPV("pv-2", LocalStorageDriverName, "b", "LoopFile", corev1.VolumeBound),
		driverPV("pv-3", LocalStorageDriverName, "gone", "LoopFile", corev1.VolumeReleased))
	before := testutil.ToFloat64(localStorageOrphansRemoved.WithLabelValues(cp.Namespace))
	report(t, r, cp)

	for backing, want := range map[string]float64{"Directory": 1, "LoopFile": 1} {
		if got := testutil.ToFloat64(localStorageVolumes.WithLabelValues(cp.Namespace, "b", backing)); got != want {
			t.Errorf("volumes{node=b,backing=%s} = %v, want %v", backing, got, want)
		}
	}
	if got := testutil.ToFloat64(localStorageAvailable.WithLabelValues(cp.Namespace, "b")); got != 20e9 {
		t.Errorf("available_bytes{node=b} = %v, want 2e10", got)
	}
	if got := testutil.ToFloat64(localStorageOrphansRemoved.WithLabelValues(cp.Namespace)) - before; got != 1 {
		t.Errorf("orphans_removed_total grew by %v, want 1", got)
	}
}
