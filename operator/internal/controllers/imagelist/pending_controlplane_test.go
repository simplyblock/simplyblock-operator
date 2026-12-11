// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// When the control plane's image is pending (design-image-list.md §8.5): the
// ControlPlane's own resolution, its spec's image where it names one and the
// installation's otherwise, against the image its Deployments run once their
// rollout is complete.

package imagelist

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

const (
	cpKey     = "ControlPlane/simplyblock/simplyblock"
	cpMain    = "registry.simplyblock.ai/simplyblock/simplyblock:main"
	cpRelease = "quay.io/simplyblock-io/simplyblock:26.5.0"
)

func withSimplyblock(all *images.Resolutions, installation string, spec string) {
	all.Images[images.Simplyblock] = upgradeEntry(installation)
	if spec != "" {
		all.Objects = map[string]map[images.Name]images.Resolution{cpKey: {
			images.Simplyblock: {Image: spec, Rollout: images.RolloutUpgrade, From: images.SourceSpec},
		}}
	}
}

// Regression: on the Talos lab the installation's default named an image the
// Deployments did not run, while the ControlPlane's spec named the one they
// did. Only the ControlPlane's own resolution counts.
func TestTheControlPlaneSpecsImageDecidesWhetherSimplyblockIsPending(t *testing.T) {
	all := resolutions()
	withSimplyblock(&all, cpRelease, cpMain)
	markControlPlanePending(&all, []controlPlaneRun{{key: cpKey, images: []string{cpMain}}})
	if all.Objects[cpKey][images.Simplyblock].Pending || all.Images[images.Simplyblock].Pending {
		t.Error("simplyblock is pending although the Deployments run the ControlPlane's own image")
	}

	all = resolutions()
	withSimplyblock(&all, cpRelease, cpMain)
	pending := markControlPlanePending(&all, []controlPlaneRun{{key: cpKey, images: []string{cpRelease}}})
	if !all.Objects[cpKey][images.Simplyblock].Pending {
		t.Errorf("pending = %v: the ControlPlane's image is not pending although its Deployments run another", pending)
	}
}

// Without a spec image the installation's resolution is the ControlPlane's.
func TestTheInstallationsSimplyblockIsPendingWithoutASpecImage(t *testing.T) {
	all := resolutions()
	withSimplyblock(&all, cpRelease, "")
	markControlPlanePending(&all, []controlPlaneRun{{key: cpKey, images: []string{cpMain}}})
	if !all.Images[images.Simplyblock].Pending {
		t.Error("the installation's simplyblock is not pending although the Deployments run another image")
	}
}

// A rollout in progress is not an image the control plane runs yet.
func TestAControlPlaneRolloutInProgressIsNotObserved(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{appsv1.AddToScheme, simplyblockv1alpha2.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cp := &simplyblockv1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: "simplyblock"}}
	deployment := func(name, image string, complete bool) client.Object {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: name, Generation: 2}}
		d.Spec.Replicas = ptr.To(int32(2))
		d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Image: image}}
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2}
		if !complete {
			d.Status.UpdatedReplicas = 1
		}
		return d
	}
	objects := []client.Object{cp,
		deployment(controlplane.ComponentWebAPI, cpMain, true),
		deployment(controlplane.ComponentTasks, cpMain, true),
		deployment(controlplane.ComponentMonitoring, cpMain, true),
		deployment(controlplane.ComponentAdminControl, cpMain, true),
	}
	r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
	got, err := r.observeControlPlanes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].key != cpKey || len(got[0].images) != 4 {
		t.Fatalf("observed = %+v, want the ControlPlane's four Deployments", got)
	}

	objects[1] = deployment(controlplane.ComponentWebAPI, cpRelease, false)
	r.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	if got, err = r.observeControlPlanes(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("observed = %+v, %v, want nothing while a rollout is in progress", got, err)
	}
}

// A pass records the ControlPlane's own simplyblock pending in resolved.yaml
// and reports it once, where its Deployments run another image.
func TestAPassRecordsTheControlPlanesPendingImage(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, simplyblockv1alpha2.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cp := &simplyblockv1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: "simplyblock"}}
	cp.Spec.Source.Local = &simplyblockv1alpha2.LocalControlPlane{Image: cpRelease}
	objects := make([]client.Object, 0, 1+len(controlPlaneDeployments))
	objects = append(objects, cp)
	for _, name := range controlPlaneDeployments {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: name, Generation: 1}}
		d.Spec.Replicas = ptr.To(int32(1))
		d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Image: cpMain}}
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		objects = append(objects, d)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	recorder := events.NewFakeRecorder(100)
	resolver := imagestest.Resolver(t, func(cfg *images.Config) {
		cfg.Overrides = &images.ConfigMapOverrides{Reader: c, Namespace: "simplyblock"}
	})
	r := &Reconciler{Client: c, Images: resolver, Namespace: "simplyblock", Recorder: recorder}
	req := reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "simplyblock", Name: images.ImagesConfigMap}}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "simplyblock", Name: images.ImagesConfigMap}, cm); err != nil {
		t.Fatal(err)
	}
	var resolved resolvedRecord
	if err := yaml.Unmarshal([]byte(cm.Data[images.ResolvedKey]), &resolved); err != nil {
		t.Fatal(err)
	}
	if got := resolved.Objects[cpKey][images.Simplyblock]; !got.Pending || got.Image != cpRelease {
		t.Errorf("the ControlPlane's simplyblock = %+v, want %s pending", got, cpRelease)
	}
	var got []string
	for len(recorder.Events) > 0 {
		got = append(got, <-recorder.Events)
	}
	if countReason(got, "ImageChangePending") != 1 || !strings.Contains(strings.Join(got, "\n"), cpKey) {
		t.Errorf("events = %v, want ImageChangePending naming %s", got, cpKey)
	}
}
