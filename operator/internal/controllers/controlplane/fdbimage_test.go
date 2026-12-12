// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The FoundationDB processes' image (design-image-list.md §5.4): the monitor
// entry pinned by digest through mainContainer.imageConfigs, and the running
// version's pinned config kept through a version change.

package controlplane

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

// imageConfigs is the cluster's mainContainer.imageConfigs.
func imageConfigs(t *testing.T, cluster *unstructured.Unstructured) []map[string]any {
	t.Helper()
	raw, _, err := unstructured.NestedSlice(cluster.Object, "spec", "mainContainer", "imageConfigs")
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, c := range raw {
		out = append(out, c.(map[string]any))
	}
	return out
}

// fdbImage is the image the FoundationDB operator builds from one config, as
// its ImageConfig.Image() does when the config names a tag.
func fdbImage(config map[string]any) string {
	return config["baseImage"].(string) + ":" + config["tag"].(string)
}

func TestTheDatabaseIsPulledByTheMonitorsDigest(t *testing.T) { // U-171
	withResolver(t, func(c *images.Config) { c.MirrorRegistry = testMirror })
	configs := imageConfigs(t, foundationDBCluster(localControlPlane(), fdbSpread{}))
	hex := strings.TrimPrefix(testMonitorImage[strings.Index(testMonitorImage, "@"):], "@sha256:")
	want := map[string]any{
		"baseImage": testMirror + "/simplyblock-io/fdb-kubernetes-monitor@sha256",
		"version":   fdbVersionString,
		"tag":       hex,
	}
	if len(configs) != 1 || !reflect.DeepEqual(configs[0], want) {
		t.Fatalf("imageConfigs = %v, want [%v]", configs, want)
	}
	if got := fdbImage(configs[0]); got != testMirror+"/simplyblock-io/fdb-kubernetes-monitor@sha256:"+hex {
		t.Errorf("the processes run %s", got)
	}
}

func TestADatabaseImageWithoutADigestIsPulledByItsTag(t *testing.T) { // U-174
	withResolver(t, func(c *images.Config) {
		c.EnvOverrides = map[images.Name]string{
			images.FDBKubernetesMonitor: "registry.example.com/fdb-kubernetes-monitor:" + fdbVersionString,
		}
	})
	configs := imageConfigs(t, foundationDBCluster(localControlPlane(), fdbSpread{}))
	want := map[string]any{
		"baseImage": "registry.example.com/fdb-kubernetes-monitor",
		"version":   fdbVersionString,
		"tag":       fdbVersionString,
	}
	if len(configs) != 1 || !reflect.DeepEqual(configs[0], want) {
		t.Fatalf("imageConfigs = %v, want [%v]", configs, want)
	}
}

// liveFDBCluster is a FoundationDBCluster as the previous release applied it,
// running version with the given image configs.
func liveFDBCluster(version string, configs ...map[string]any) *unstructured.Unstructured {
	live := &unstructured.Unstructured{Object: map[string]any{}}
	raw := make([]any, 0, len(configs))
	for _, c := range configs {
		raw = append(raw, c)
	}
	_ = unstructured.SetNestedSlice(live.Object, raw, "spec", "mainContainer", "imageConfigs")
	_ = unstructured.SetNestedField(live.Object, version, "status", "runningVersion")
	return live
}

func TestAVersionChangeKeepsTheRunningVersionsPinnedImage(t *testing.T) { // U-182
	withResolver(t)
	previous := map[string]any{
		"baseImage": "quay.io/simplyblock-io/fdb-kubernetes-monitor@sha256",
		"version":   "7.3.43",
		"tag":       strings.Repeat("b", 64),
	}
	desired := foundationDBCluster(localControlPlane(), fdbSpread{})
	keepRunningVersionImage(desired, liveFDBCluster("7.3.43", previous))

	configs := imageConfigs(t, desired)
	if len(configs) != 2 || configs[0]["version"] != fdbVersionString || !reflect.DeepEqual(configs[1], previous) {
		t.Fatalf("imageConfigs = %v, want the new release's and the running version's", configs)
	}
	for _, c := range configs {
		if !strings.HasSuffix(c["baseImage"].(string), "@sha256") {
			t.Errorf("a config pulls by tag: %v", c)
		}
	}
}

func TestOnTheSameVersionOnlyTheNewReleasesImageIsKept(t *testing.T) { // U-182
	withResolver(t)
	desired := foundationDBCluster(localControlPlane(), fdbSpread{})
	keepRunningVersionImage(desired, liveFDBCluster(fdbVersionString, map[string]any{
		"baseImage": "quay.io/simplyblock-io/fdb-kubernetes-monitor@sha256",
		"version":   fdbVersionString,
		"tag":       strings.Repeat("b", 64),
	}))
	if configs := imageConfigs(t, desired); len(configs) != 1 || configs[0]["tag"] == strings.Repeat("b", 64) {
		t.Errorf("imageConfigs = %v, want the new release's alone", configs)
	}
	fresh := foundationDBCluster(localControlPlane(), fdbSpread{})
	keepRunningVersionImage(fresh, nil)
	if configs := imageConfigs(t, fresh); len(configs) != 1 {
		t.Errorf("a database not created yet: imageConfigs = %v", configs)
	}
}

// The reconciler applies the running version's pinned config it reads from the
// live cluster, at both places that build the database.
func TestTheReconcilerKeepsTheRunningVersionsImage(t *testing.T) { // U-182
	withResolver(t)
	cp := localControlPlane()
	previous := map[string]any{
		"baseImage": "quay.io/simplyblock-io/fdb-kubernetes-monitor@sha256",
		"version":   "7.3.43",
		"tag":       strings.Repeat("b", 64),
	}
	live := foundationDBCluster(cp, fdbSpread{})
	live.SetNamespace(testNamespace)
	_ = unstructured.SetNestedSlice(live.Object, []any{previous}, "spec", "mainContainer", "imageConfigs")
	_ = unstructured.SetNestedField(live.Object, "7.3.43", "status", "runningVersion")

	objects, err := desiredFoundationDBObjects(context.Background(), newClient(t, live), cp)
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range objects {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == fdbClusterGVK {
			if configs := imageConfigs(t, u); len(configs) != 2 || !reflect.DeepEqual(configs[1], previous) {
				t.Errorf("imageConfigs = %v, want the running version's kept", configs)
			}
			return
		}
	}
	t.Fatal("no FoundationDBCluster among the objects")
}

// A release before the image list wrote one config without a version, which
// applies to every version. Across a version change it is kept for the version
// running, named as such, so the running processes keep pulling the image that
// release shipped rather than the FoundationDB operator's own default.
func TestAVersionlessConfigOfAnEarlierReleaseIsKeptForTheRunningVersion(t *testing.T) { // U-182
	withResolver(t)
	desired := foundationDBCluster(localControlPlane(), fdbSpread{})
	keepRunningVersionImage(desired, liveFDBCluster("7.3.43", map[string]any{
		"baseImage": "quay.io/simplyblock-io/fdb-kubernetes-monitor",
	}))
	configs := imageConfigs(t, desired)
	want := map[string]any{"baseImage": "quay.io/simplyblock-io/fdb-kubernetes-monitor", "version": "7.3.43"}
	if len(configs) != 2 || !reflect.DeepEqual(configs[1], want) {
		t.Errorf("imageConfigs = %v, want the earlier release's config named for 7.3.43", configs)
	}
}

// The install step applies the running version's config it reads from the
// live cluster.
func TestTheInstallStepKeepsTheRunningVersionsImage(t *testing.T) { // U-182
	withResolver(t)
	ctx := context.Background()
	cp := localControlPlane()
	previous := map[string]any{
		"baseImage": "quay.io/simplyblock-io/fdb-kubernetes-monitor@sha256",
		"version":   "7.3.43",
		"tag":       strings.Repeat("b", 64),
	}
	live := foundationDBCluster(cp, fdbSpread{})
	live.SetNamespace(testNamespace)
	_ = unstructured.SetNestedSlice(live.Object, []any{previous}, "spec", "mainContainer", "imageConfigs")
	_ = unstructured.SetNestedField(live.Object, "7.3.43", "status", "runningVersion")
	c := newClient(t, cp, live)
	r := &ControlPlaneReconciler{Images: imagestest.Resolver(t), Client: c, Scheme: testScheme(t)}

	if _, _, err := r.performInstallStep(ctx, cp, stepApplyingFoundationDB, tasksHold{}); err != nil {
		t.Fatalf("performInstallStep: %v", err)
	}
	applied, err := liveFoundationDBCluster(ctx, c, testNamespace)
	if err != nil || applied == nil {
		t.Fatalf("read the applied cluster: %v", err)
	}
	if configs := imageConfigs(t, applied); len(configs) != 2 || !reflect.DeepEqual(configs[1], previous) {
		t.Errorf("applied imageConfigs = %v, want the running version's kept", configs)
	}
}
