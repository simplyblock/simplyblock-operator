// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image list reconciler against a real API server
// (design-image-list.md §8.1–§8.4, §11, §12).

package imagelist

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	"github.com/simplyblock/atlas/crdtypes"
	"github.com/simplyblock/atlas/inventory"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

const digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// fixture is one test's namespace, resolver, and reconciler.
type fixture struct {
	t         *testing.T
	c         client.Client
	namespace string
	recorder  *events.FakeRecorder
	r         *Reconciler
}

// newFixture creates a namespace and a reconciler for it. edit adjusts the
// resolver's configuration after the overrides reader is set.
func newFixture(t *testing.T, edit ...func(*images.Config)) *fixture {
	t.Helper()
	c := apiServer(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "imagelist-"}}
	if err := c.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, c: c, namespace: ns.Name, recorder: events.NewFakeRecorder(100)}
	f.r = f.reconciler(edit...)
	return f
}

// reconciler builds a reconciler as a newly started operator would.
func (f *fixture) reconciler(edit ...func(*images.Config)) *Reconciler {
	resolver := imagestest.Resolver(f.t, append([]func(*images.Config){func(c *images.Config) {
		c.Overrides = &images.ConfigMapOverrides{Reader: f.c, Namespace: f.namespace}
	}}, edit...)...)
	return &Reconciler{Client: f.c, Images: resolver, Namespace: f.namespace, Recorder: f.recorder}
}

func (f *fixture) reconcile(r *Reconciler) {
	f.t.Helper()
	req := reconcile.Request{NamespacedName: client.ObjectKey{Namespace: f.namespace, Name: images.ImagesConfigMap}}
	if _, err := r.Reconcile(f.t.Context(), req); err != nil {
		f.t.Fatalf("Reconcile: %v", err)
	}
}

// configMap reads a ConfigMap of the namespace, nil where it does not exist.
func (f *fixture) configMap(name string) *corev1.ConfigMap {
	f.t.Helper()
	cm := &corev1.ConfigMap{}
	err := f.c.Get(f.t.Context(), client.ObjectKey{Namespace: f.namespace, Name: name}, cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return cm
}

func (f *fixture) createOverrides(data map[string]string) *corev1.ConfigMap {
	f.t.Helper()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: images.OverridesConfigMap},
		Data:       data,
	}
	if err := f.c.Create(f.t.Context(), cm); err != nil {
		f.t.Fatal(err)
	}
	return cm
}

// events drains the recorded events.
func (f *fixture) events() []string {
	var out []string
	for {
		select {
		case e := <-f.recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func countReason(recorded []string, reason string) int {
	n := 0
	for _, e := range recorded {
		if strings.Contains(e, " "+reason+" ") {
			n++
		}
	}
	return n
}

// resolved parses resolved.yaml.
func (f *fixture) resolved() resolvedRecord {
	f.t.Helper()
	cm := f.configMap(images.ImagesConfigMap)
	if cm == nil {
		f.t.Fatal("simplyblock-images does not exist")
	}
	var out resolvedRecord
	if err := yaml.Unmarshal([]byte(cm.Data[images.ResolvedKey]), &out); err != nil {
		f.t.Fatalf("resolved.yaml: %v", err)
	}
	return out
}

func TestTheOperatorCreatesItsConfigMapAndNotTheOverrides(t *testing.T) { // I-01
	f := newFixture(t)
	f.reconcile(f.r)
	cm := f.configMap(images.ImagesConfigMap)
	if cm == nil || cm.Labels["app.kubernetes.io/managed-by"] != "simplyblock-operator" {
		t.Fatalf("simplyblock-images = %+v", cm)
	}
	if res := f.resolved().Images[images.CSIProvisioner]; res.Image == "" || res.From != images.SourceDefault {
		t.Errorf("resolved csi-provisioner = %+v", res)
	}
	if cm.Data[images.DefaultsKey] == "" {
		t.Error("no defaults.yaml")
	}
	if f.configMap(images.OverridesConfigMap) != nil {
		t.Error("the operator created simplyblock-image-overrides")
	}
}

func TestTheInstallationsConfigMapIsLeftAsWritten(t *testing.T) { // I-02
	f := newFixture(t)
	before := f.createOverrides(map[string]string{
		images.OverridesKey: "images:\n  csi-provisioner: registry.example.com/csi-provisioner:v9@" + digestA + "\n",
	})
	f.reconcile(f.r)
	if after := f.configMap(images.OverridesConfigMap); after.ResourceVersion != before.ResourceVersion {
		t.Error("simplyblock-image-overrides was written")
	}
	if res := f.resolved().Images[images.CSIProvisioner]; res.From != images.SourceOverride {
		t.Errorf("resolved csi-provisioner = %+v, want the override", res)
	}
}

func TestADeletedConfigMapIsRecreated(t *testing.T) { // I-03
	f := newFixture(t)
	f.reconcile(f.r)
	if err := f.c.Delete(t.Context(), f.configMap(images.ImagesConfigMap)); err != nil {
		t.Fatal(err)
	}
	f.reconcile(f.r)
	if f.configMap(images.ImagesConfigMap) == nil {
		t.Error("simplyblock-images was not recreated")
	}
}

func TestAnEditedRecordIsRestored(t *testing.T) { // I-04
	f := newFixture(t)
	f.reconcile(f.r)
	cm := f.configMap(images.ImagesConfigMap)
	written := cm.Data[images.ResolvedKey]
	cm.Data[images.ResolvedKey] = "edited: true\n"
	cm.Data[images.DefaultsKey] = "edited: true\n"
	if err := f.c.Update(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	f.events()
	f.reconcile(f.r)
	if got := f.configMap(images.ImagesConfigMap).Data[images.ResolvedKey]; got != written {
		t.Errorf("resolved.yaml was not restored:\n%s", got)
	}
	if n := countReason(f.events(), "ImageResolutionRestored"); n != 1 {
		t.Errorf("%d ImageResolutionRestored events, want one", n)
	}
}

func TestOnlyTheOperatorsNamespaceIsRead(t *testing.T) { // I-05
	f := newFixture(t)
	other := newFixture(t)
	other.createOverrides(map[string]string{
		images.OverridesKey: "images:\n  csi-provisioner: registry.example.com/csi-provisioner:v9@" + digestA + "\n",
	})
	f.reconcile(f.r)
	if res := f.resolved().Images[images.CSIProvisioner]; res.From != images.SourceDefault {
		t.Errorf("another namespace's override applied: %+v", res)
	}
	if other.configMap(images.ImagesConfigMap) != nil {
		t.Error("simplyblock-images was created in another namespace")
	}
}

func TestAReleaseOnTheBaseFileWarns(t *testing.T) { // I-13 (event)
	f := newFixture(t) // the base file under a release operator image
	f.reconcile(f.r)
	if n := countReason(f.events(), "ImageListUnsealed"); n != 1 {
		t.Errorf("%d ImageListUnsealed events, want one", n)
	}
	dev := newFixture(t, func(c *images.Config) {
		c.OperatorImage = "registry.simplyblock.ai/simplyblock/simplyblock-operator:main"
	})
	dev.reconcile(dev.r)
	if n := countReason(dev.events(), "ImageListUnsealed"); n != 0 {
		t.Errorf("a development build warned %d times", n)
	}
}

func TestARestartRewritesNothing(t *testing.T) { // I-31, I-36
	f := newFixture(t)
	f.reconcile(f.r)
	before := f.configMap(images.ImagesConfigMap).ResourceVersion
	f.events()
	f.reconcile(f.reconciler())
	if after := f.configMap(images.ImagesConfigMap).ResourceVersion; after != before {
		t.Error("a restart on the same release wrote simplyblock-images")
	}
	if n := countReason(f.events(), "ImageDefaultChanged"); n != 0 {
		t.Errorf("%d ImageDefaultChanged events on a restart", n)
	}
}

// previousDefaults writes defaults.yaml as the given release wrote it, with
// the named entries at another image.
func (f *fixture) previousDefaults(release string, moved ...images.Name) {
	f.t.Helper()
	f.reconcile(f.reconciler())
	cm := f.configMap(images.ImagesConfigMap)
	var record defaultsRecord
	if err := yaml.Unmarshal([]byte(cm.Data[images.DefaultsKey]), &record); err != nil {
		f.t.Fatal(err)
	}
	record.Release = release
	for _, name := range moved {
		res := record.Images[name]
		res.Image, res.Digest = "quay.io/simplyblock-io/"+string(name)+":old@"+digestA, digestA
		record.Images[name] = res
	}
	raw, err := yaml.Marshal(record)
	if err != nil {
		f.t.Fatal(err)
	}
	cm.Data[images.DefaultsKey] = string(raw)
	if err := f.c.Update(f.t.Context(), cm); err != nil {
		f.t.Fatal(err)
	}
	f.events()
}

func TestAFirstStartComparesNothing(t *testing.T) { // I-38
	f := newFixture(t)
	f.reconcile(f.r)
	if n := countReason(f.events(), "ImageDefaultChanged"); n != 0 {
		t.Errorf("%d ImageDefaultChanged events without a previous defaults.yaml", n)
	}
}

func TestAnUpgradeReportsTheDefaultsItMoved(t *testing.T) { // I-33, I-35 (events)
	f := newFixture(t)
	f.previousDefaults("v26.3.0", images.CSIProvisioner, images.CSIAttacher)
	f.createOverrides(map[string]string{
		images.OverridesKey: "images:\n  csi-attacher: registry.example.com/csi-attacher:v9@" + digestA + "\n",
	})
	f.reconcile(f.reconciler())
	got := f.events()
	if n := countReason(got, "ImageDefaultChanged"); n != 2 {
		t.Fatalf("%d ImageDefaultChanged events, want one per moved entry: %v", n, got)
	}
	for _, e := range got {
		switch {
		case strings.Contains(e, "csi-provisioner") && !strings.Contains(e, "roll"):
			t.Errorf("the moved default does not say it rolls: %s", e)
		case strings.Contains(e, "csi-attacher") && !strings.Contains(e, "override"):
			t.Errorf("the overridden entry does not name the override: %s", e)
		}
	}
	var record defaultsRecord
	if err := yaml.Unmarshal([]byte(f.configMap(images.ImagesConfigMap).Data[images.DefaultsKey]), &record); err != nil {
		t.Fatal(err)
	}
	if record.Release == "v26.3.0" {
		t.Error("defaults.yaml still names the previous release")
	}
}

func TestTheEnvironmentVariablesMoveIntoTheOverridesConfigMap(t *testing.T) { // I-47
	numa := "registry.example.com/numa-resource-plugin:v9@" + digestA
	f := newFixture(t, func(c *images.Config) { c.EnvOverrides = map[images.Name]string{images.NUMAPlugin: numa} })
	f.reconcile(f.r)
	cm := f.configMap(images.OverridesConfigMap)
	if cm == nil || !strings.Contains(cm.Data[images.OverridesKey], numa) {
		t.Fatalf("simplyblock-image-overrides = %+v", cm)
	}
	if res := f.resolved().Images[images.NUMAPlugin]; res.From != images.SourceOverride || res.Digest != digestA {
		t.Errorf("resolved numa-plugin = %+v", res)
	}
	plain := newFixture(t)
	plain.reconcile(plain.r)
	if plain.configMap(images.OverridesConfigMap) != nil {
		t.Error("simplyblock-image-overrides was created without a variable set")
	}
}

func TestIgnoredOverridesAreReportedOnce(t *testing.T) { // I-17, I-26, U-41, U-42 (events)
	f := newFixture(t, func(c *images.Config) { c.Distribution = inventory.DistributionOpenShift })
	f.createOverrides(map[string]string{
		images.OverridesKey: "images:\n" +
			"  no-such-entry: registry.example.com/x:v1@" + digestA + "\n" +
			"  csi-provisioner: registry.example.com/csi-provisioner:v9\n" +
			"  snapshot-controller: registry.example.com/snapshot-controller:v9@" + digestA + "\n",
		"storage.production-overrides.yaml": "images:\n  ultra: registry.example.com/ultra:v9@" + digestA + "\n",
	})
	f.reconcile(f.r)
	got := f.events()
	if countReason(got, "ImageOverrideIgnored") != 2 || countReason(got, "ImageOverrideUnpinned") != 1 ||
		countReason(got, "ImageOverrideUnused") != 1 {
		t.Errorf("events = %v, want the unknown entry and the rejected one ignored, the tag-only one unpinned, "+
			"and the key of a cluster that does not exist unused", got)
	}
	if res := f.resolved().Images[images.SnapshotController]; !res.Rejected {
		t.Errorf("an override of a rejected entry applied: %+v", res)
	}
	if v := testutil.ToFloat64(overridesIgnored); v != 2 {
		t.Errorf("simplyblock_images_overrides_ignored_count = %v, want 2", v)
	}
	f.reconcile(f.r)
	if again := f.events(); len(again) != 0 {
		t.Errorf("a second pass reported again: %v", again)
	}
	cm := f.configMap(images.OverridesConfigMap)
	cm.Data = map[string]string{images.OverridesKey: "images: {}\n"}
	if err := f.c.Update(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	f.reconcile(f.r)
	if v := testutil.ToFloat64(overridesIgnored); v != 0 {
		t.Errorf("simplyblock_images_overrides_ignored_count = %v once fixed, want 0", v)
	}
}

// driver is a SimplyblockDriver pinning the provisioner sidecar.
func driver(namespace, provisioner string) *simplyblockv1alpha2.SimplyblockDriver {
	d := &simplyblockv1alpha2.SimplyblockDriver{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "simplyblock"}}
	d.Spec.SidecarImages.Provisioner = crdtypes.ImageReference(provisioner)
	return d
}

func TestSpecImagesAreRecordedPerObject(t *testing.T) { // I-29, I-30, I-32
	f := newFixture(t)
	other := newFixture(t)
	d := driver(f.namespace, "registry.example.com/csi-provisioner:v9@"+digestA)
	if err := f.c.Create(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Create(t.Context(), driver(other.namespace, "registry.example.com/csi-provisioner:v8@"+digestA)); err != nil {
		t.Fatal(err)
	}
	f.reconcile(f.r)
	objects := f.resolved().Objects
	mine := "SimplyblockDriver/" + f.namespace + "/simplyblock"
	if res := objects[mine][images.CSIProvisioner]; res.From != images.SourceSpec {
		t.Errorf("objects[%s] = %+v", mine, objects[mine])
	}
	if _, ok := objects["SimplyblockDriver/"+other.namespace+"/simplyblock"]; !ok {
		t.Error("the driver of the other namespace is not recorded under its own key")
	}
	d.Spec.SidecarImages.Provisioner = ""
	if err := f.c.Update(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	f.reconcile(f.r)
	if _, ok := f.resolved().Objects[mine]; ok {
		t.Error("a driver whose spec sets no image is still recorded")
	}

	other2 := driver(f.namespace, "registry.example.com/csi-provisioner:v7@"+digestA)
	other2.Name = "second"
	if err := f.c.Create(t.Context(), other2); err != nil {
		t.Fatal(err)
	}
	f.reconcile(f.r)
	second := "SimplyblockDriver/" + f.namespace + "/second"
	if _, ok := f.resolved().Objects[second]; !ok {
		t.Fatal("the second driver is not recorded")
	}
	if err := f.c.Delete(t.Context(), other2); err != nil {
		t.Fatal(err)
	}
	f.reconcile(f.r)
	if _, ok := f.resolved().Objects[second]; ok {
		t.Error("a deleted driver is still recorded")
	}
}

func TestTheImagesInfoMetric(t *testing.T) { // I-16
	f := newFixture(t)
	f.reconcile(f.r)
	res := f.resolved().Images[images.CSIProvisioner]
	if v := testutil.ToFloat64(imagesInfo.WithLabelValues(string(images.CSIProvisioner), "", "", res.Image, "Default")); v != 1 {
		t.Errorf("simplyblock_images_info for csi-provisioner = %v, want 1", v)
	}
}

// The chart sets SB_NUMA_PLUGIN_IMAGE on every installation, to the release's
// own image. A variable naming the release's default is no override, and is
// neither applied nor moved into the ConfigMap.
func TestAVariableNamingTheDefaultIsNoOverride(t *testing.T) {
	f := newFixture(t, func(c *images.Config) {
		c.EnvOverrides = map[images.Name]string{images.NUMAPlugin: "quay.io/simplyblock-io/numa-resource-plugin:v1.0.0"}
	})
	f.reconcile(f.r)
	if f.configMap(images.OverridesConfigMap) != nil {
		t.Error("a variable naming the release's default was moved into simplyblock-image-overrides")
	}
	if res := f.resolved().Images[images.NUMAPlugin]; res.From != images.SourceDefault {
		t.Errorf("numa-plugin = %+v, want the release's", res)
	}
}

// The variables are read until Phase 3 has first run. Deleting the overrides
// ConfigMap afterward returns to the release defaults, and a restart does not
// create it again (§8.2).
func TestTheMigrationRunsOnceAndDeletionSticks(t *testing.T) { // I-53
	numa := "registry.example.com/numa-resource-plugin:v9@" + digestA
	env := func(c *images.Config) { c.EnvOverrides = map[images.Name]string{images.NUMAPlugin: numa} }
	f := newFixture(t, env)
	f.reconcile(f.r)
	if err := f.c.Delete(t.Context(), f.configMap(images.OverridesConfigMap)); err != nil {
		t.Fatal(err)
	}
	f.reconcile(f.reconciler(env))
	if f.configMap(images.OverridesConfigMap) != nil {
		t.Error("a restart created simplyblock-image-overrides again")
	}
	if res := f.resolved().Images[images.NUMAPlugin]; res.From != images.SourceDefault {
		t.Errorf("numa-plugin = %+v, want the release default once the ConfigMap is gone", res)
	}
}

func TestAnInvalidVariableIsReported(t *testing.T) {
	f := newFixture(t, func(c *images.Config) {
		c.EnvOverrides = map[images.Name]string{images.NUMAPlugin: "Not A Reference"}
	})
	f.reconcile(f.r)
	if n := countReason(f.events(), "ImageOverrideIgnored"); n != 1 {
		t.Errorf("%d ImageOverrideIgnored events for the invalid variable, want one", n)
	}
}

func TestAProblemReturningIsReportedAgain(t *testing.T) {
	f := newFixture(t)
	bad := map[string]string{images.OverridesKey: "images:\n  no-such-entry: registry.example.com/x:v1@" + digestA + "\n"}
	f.createOverrides(bad)
	f.reconcile(f.r)
	for _, data := range []map[string]string{{images.OverridesKey: "images: {}\n"}, bad} {
		cm := f.configMap(images.OverridesConfigMap)
		cm.Data = data
		if err := f.c.Update(t.Context(), cm); err != nil {
			t.Fatal(err)
		}
		f.reconcile(f.r)
	}
	if n := countReason(f.events(), "ImageOverrideIgnored"); n != 2 {
		t.Errorf("%d ImageOverrideIgnored events, want the problem reported, cleared, and reported again", n)
	}
}
