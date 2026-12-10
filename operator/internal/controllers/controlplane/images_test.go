// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that the images the control-plane install deploys are mirrorable:
// pinned by digest in the image list where the consumer allows it, and moved
// to the mirror registry when one is configured.

package controlplane

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

// testMirror is the mirror registry the mirror tests rewrite to.
const testMirror = "mirror.example:5000"

// testMonitorImage is the FoundationDB monitor the image list names.
const testMonitorImage = "quay.io/simplyblock-io/fdb-kubernetes-monitor:7.3.63@" +
	"sha256:348929437e4203dcf38f7788b85b86723c4250c2a5981213a73b8c6fe238fcd2"

// withResolver installs a resolver for one test and restores the default after.
func withResolver(t *testing.T, edit ...func(*images.Config)) {
	t.Helper()
	if err := SetImageResolver(context.Background(), imagestest.Resolver(t, edit...)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := SetImageResolver(context.Background(), imagestest.Resolver(t)); err != nil {
			t.Error(err)
		}
	})
}

// The FoundationDB operator, its monitor, and Prometheus are pinned by digest
// in the image list, the list a disconnected installation mirrors from.
func TestControlPlaneImagesArePinnedInTheList(t *testing.T) {
	for _, name := range []images.Name{images.FDBKubernetesOperator, images.FDBKubernetesMonitor, images.Prometheus} {
		if got := image(name); !strings.Contains(got, "@sha256:") {
			t.Errorf("%s is %q, not pinned by digest", name, got)
		}
	}
}

// With a mirror registry set, the FoundationDB operator and the database's base
// image are pulled from it.
func TestControlPlaneImagesFollowTheMirrorRegistry(t *testing.T) {
	withResolver(t, func(c *images.Config) { c.MirrorRegistry = testMirror })
	cp := localControlPlane()
	const want = "mirror.example:5000/simplyblock-io/"

	if img := fdbOperatorDeployment(cp).Spec.Template.Spec.Containers[0].Image; !strings.HasPrefix(img, want) {
		t.Errorf("FoundationDB operator image = %s", img)
	}
	configs, _, _ := unstructured.NestedSlice(foundationDBCluster(cp, fdbSpread{}).Object, "spec", "mainContainer", "imageConfigs")
	if len(configs) == 0 || !strings.HasPrefix(configs[0].(map[string]any)["baseImage"].(string), want) {
		t.Errorf("FoundationDB baseImage = %v", configs)
	}
}

// The NUMA plugin, which this install also deploys, follows the mirror registry.
func TestTheNUMAPluginFollowsTheMirrorRegistry(t *testing.T) {
	withResolver(t, func(c *images.Config) {
		c.MirrorRegistry = testMirror
		c.EnvOverrides = map[images.Name]string{
			images.NUMAPlugin: "quay.io/simplyblock-io/numa-resource-plugin:v1@sha256:" + strings.Repeat("a", 64),
		}
	})
	r := &ControlPlaneReconciler{Images: imagestest.Resolver(t)}
	objs, err := r.numaPluginObjects(localControlPlane())
	if err != nil {
		t.Fatal(err)
	}
	ds := objs[1].(*appsv1.DaemonSet)
	if img := ds.Spec.Template.Spec.Containers[0].Image; !strings.HasPrefix(img, "mirror.example:5000/simplyblock-io/numa-resource-plugin:v1@sha256:") {
		t.Errorf("NUMA plugin image = %s", img)
	}
}

// Every image the install deploys beside the control plane is the simplyblock
// copy on quay.io, so one mirror rule covers a disconnected installation.
func TestTheInstallImagesComeFromTheSimplyblockOrganization(t *testing.T) {
	for _, name := range installEntries {
		if got := image(name); !strings.HasPrefix(got, "quay.io/simplyblock-io/") {
			t.Errorf("%s = %q, not under quay.io/simplyblock-io", name, got)
		}
	}
}

// The FoundationDB exporter follows the mirror registry like the rest of the
// install. Before the image list it was the one install image the rewrite
// skipped, so this test could not be red against the change that moved it.
func TestTheExporterFollowsTheMirrorRegistry(t *testing.T) {
	withResolver(t, func(c *images.Config) { c.MirrorRegistry = testMirror })
	img := fdbExporterDeployment(localControlPlane()).Spec.Template.Spec.Containers[0].Image
	if !strings.HasPrefix(img, "mirror.example:5000/simplyblock-io/foundationdb-exporter:") {
		t.Errorf("exporter image = %s", img)
	}
}

// The FoundationDB monitor's tag is the database version this package writes
// (test plan U-172).
func TestTheMonitorTagIsTheDatabaseVersion(t *testing.T) {
	if err := imagestest.Resolver(t).List().CheckFoundationDBVersion(fdbVersionString); err != nil {
		t.Error(err)
	}
}
