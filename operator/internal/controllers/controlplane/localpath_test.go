// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// local-path-provisioner after it left the prerequisites
// (design-controlplane-storage.md §4.3 and §11): one the operator installed is
// kept upgraded while a volume of it exists, and nothing is installed again.
// Scenarios U-71 to U-75 of test-plan-controlplane-storage.md.

package controlplane

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
)

const staleDigest = "an-earlier-release"

// localPathClass is the local-path marker class, labeled as the operator's
// when ours is set, at an earlier release's digest.
func localPathClass(ours bool) *storagev1.StorageClass {
	sc := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "local-path",
			Annotations: map[string]string{prerequisites.AnnotationDigest: staleDigest},
		},
		Provisioner: prerequisites.LocalPathProvisionerName,
	}
	if ours {
		sc.Labels = map[string]string{prerequisites.LabelInstalledBy: prerequisites.LocalPathProvisioner.Name}
	}
	return sc
}

func localPathPV(name string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{
		Name:        name,
		Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": prerequisites.LocalPathProvisionerName},
	}}
}

func markerDigest(t *testing.T, r *ControlPlaneReconciler) string {
	t.Helper()
	var sc storagev1.StorageClass
	if err := r.Get(context.Background(), client.ObjectKey{Name: "local-path"}, &sc); err != nil {
		t.Fatal(err)
	}
	return sc.Annotations[prerequisites.AnnotationDigest]
}

func maintain(t *testing.T, r *ControlPlaneReconciler, cp *simplyblockv1alpha2.ControlPlane) {
	t.Helper()
	opts := prerequisites.InstallOptions{Namespace: cp.Namespace}
	if err := r.maintainLocalPath(context.Background(), cp, opts); err != nil {
		t.Fatal(err)
	}
}

func TestAnInstalledLocalPathIsUpgradedWhileItHoldsVolumes(t *testing.T) { // U-71
	cp := localControlPlane()
	r, _ := storageReconciler(t, cp, localPathClass(true), localPathPV("pv-1"))
	maintain(t, r, cp)
	if markerDigest(t, r) == staleDigest {
		t.Fatal("local-path-provisioner was not upgraded")
	}
}

func TestLocalPathIsReleasedWithItsLastVolume(t *testing.T) { // U-72
	cp := localControlPlane()
	r, _ := storageReconciler(t, cp, localPathClass(true))
	for range 2 {
		maintain(t, r, cp)
	}
	if markerDigest(t, r) != staleDigest {
		t.Fatal("local-path-provisioner was upgraded with no volume of it left")
	}
	if n := r.Recorder.(*recordingRecorder).count(LocalPathProvisionerReleased); n != 1 {
		t.Fatalf("%d LocalPathProvisionerReleased events, want 1", n)
	}
}

func TestLocalPathIsLeftAloneWhenItIsNotOurs(t *testing.T) { // U-73, U-75
	off := localControlPlane()
	off.Spec.Source.Local.Prerequisites.InstallLocalPathProvisioner = ptr.To(false)
	for name, tc := range map[string]struct {
		cp *simplyblockv1alpha2.ControlPlane
		sc *storagev1.StorageClass
	}{
		"U-73 the flag off":     {off, localPathClass(true)},
		"U-75 not labeled ours": {localControlPlane(), localPathClass(false)},
	} {
		t.Run(name, func(t *testing.T) {
			r, tr := storageReconciler(t, tc.cp, tc.sc, localPathPV("pv-1"))
			maintain(t, r, tc.cp)
			if markerDigest(t, r) != staleDigest || tr.wrote("") != 0 {
				t.Fatalf("local-path-provisioner was touched: %v", tr.writes)
			}
		})
	}
}

func TestAMissingLocalPathIsReportedAndNotInstalled(t *testing.T) { // U-74
	database := &unstructured.Unstructured{}
	database.SetGroupVersionKind(fdbClusterGVK)
	database.SetNamespace(testNamespace)
	database.SetName(ComponentFDBCluster)
	cp := localControlPlane()
	r, tr := storageReconciler(t, cp, database)
	maintain(t, r, cp)
	if r.Recorder.(*recordingRecorder).count(LocalPathProvisionerMissing) != 1 {
		t.Fatal("no LocalPathProvisionerMissing event")
	}
	if n := tr.wrote(""); n != 0 {
		t.Fatalf("%d writes: %v", n, tr.writes)
	}
}
