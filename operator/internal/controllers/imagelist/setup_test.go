// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image list reconciler's watch filters (design-image-list.md §9.2).

package imagelist

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

func TestTheConfigMapWatchPassesTheTwoImageConfigMapsOfTheNamespace(t *testing.T) {
	r := &Reconciler{Namespace: "simplyblock"}
	p := r.imageConfigMaps()
	for _, tc := range []struct {
		namespace, name string
		want            bool
	}{
		{"simplyblock", images.ImagesConfigMap, true},
		{"simplyblock", images.OverridesConfigMap, true},
		{"simplyblock", "kube-root-ca.crt", false},
		{"elsewhere", images.OverridesConfigMap, false},
	} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: tc.namespace, Name: tc.name}}
		if got := p.Create(event.CreateEvent{Object: cm}); got != tc.want {
			t.Errorf("%s/%s: %v, want %v", tc.namespace, tc.name, got, tc.want)
		}
	}
}

func TestTheSpecWatchPassesSpecChangesAndDeletions(t *testing.T) {
	p := specChanges()
	before := &simplyblockv1alpha2.SimplyblockDriver{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
	status := before.DeepCopy()
	status.ResourceVersion = "2"
	spec := before.DeepCopy()
	spec.Generation = 2
	if p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: status}) {
		t.Error("a status change passed")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: spec}) {
		t.Error("a spec change did not pass")
	}
	if !p.Delete(event.DeleteEvent{Object: before}) || !p.Create(event.CreateEvent{Object: before}) {
		t.Error("a creation or deletion did not pass")
	}
}

func TestTheStorageClusterWatchPassesCreationAndDeletionOnly(t *testing.T) {
	p := creationAndDeletion()
	sc := &simplyblockv1alpha2.StorageCluster{}
	if !p.Create(event.CreateEvent{Object: sc}) || !p.Delete(event.DeleteEvent{Object: sc}) {
		t.Error("a creation or deletion did not pass")
	}
	if p.Update(event.UpdateEvent{ObjectOld: sc, ObjectNew: sc}) {
		t.Error("an update passed")
	}
}

// Run under a manager, the reconciler creates simplyblock-images at startup,
// where no watched object exists yet, and follows an override written later.
func TestTheReconcilerRunsAtStartupAndFollowsTheOverrides(t *testing.T) {
	f := newFixture(t)
	mgr, err := ctrl.NewManager(sharedEnvConfig, ctrl.Options{
		Scheme:  scheme.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		Cache:   cache.Options{DefaultNamespaces: map[string]cache.Config{f.namespace: {}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := f.reconciler()
	r.Client = mgr.GetClient()
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = mgr.Start(ctx) }()

	eventually(t, func() bool { return f.configMap(images.ImagesConfigMap) != nil })
	f.createOverrides(map[string]string{
		images.OverridesKey: "images:\n  csi-provisioner: registry.example.com/csi-provisioner:v9@" + digestA + "\n",
	})
	eventually(t, func() bool { return f.resolved().Images[images.CSIProvisioner].From == images.SourceOverride })
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("the condition did not hold within 30 seconds")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestTheStorageNodeWatchPassesAChangedReportedImage(t *testing.T) {
	p := reportedImageChanges()
	before := &simplyblockv1alpha2.StorageNode{}
	before.Status.SpdkImage = "a"
	other := before.DeepCopy()
	other.Status.Health = true
	moved := before.DeepCopy()
	moved.Status.SpdkImage = "b"
	if p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: other}) {
		t.Error("a change of another status field passed")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: moved}) {
		t.Error("a changed SPDK image did not pass")
	}
	if !p.Create(event.CreateEvent{Object: before}) || !p.Delete(event.DeleteEvent{Object: before}) {
		t.Error("a node created or deleted did not pass")
	}
}

// The control plane's Deployments wake the reconciler as their rollout moves,
// so simplyblock's pending clears when the rollout completes; other
// Deployments do not.
func TestTheDeploymentWatchPassesTheControlPlanesDeployments(t *testing.T) {
	p := controlPlaneRollouts()
	webapi := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "simplyblock-webappapi"}}
	rolled := webapi.DeepCopy()
	rolled.Status.UpdatedReplicas = 2
	other := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "something-else"}}
	if !p.Update(event.UpdateEvent{ObjectOld: webapi, ObjectNew: rolled}) {
		t.Error("a rollout step of the webappapi Deployment did not pass")
	}
	if p.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: other}) || p.Create(event.CreateEvent{Object: other}) {
		t.Error("another Deployment passed")
	}
}
