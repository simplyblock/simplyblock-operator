// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that keep the add-on images mirrorable: pinned by digest, listed for
// mirroring, and rewritable to a mirror registry.

package prerequisites

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/atlas/inventory"

	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

var imageLine = regexp.MustCompile(`(?:image: "?|-image=)([^"\s]+)`)

// Every image a manifest names is fully qualified and pinned by digest, which
// is what an IDMS mirror rule and oc-mirror both key on.
func TestEveryImageIsPinnedByDigest(t *testing.T) {
	for _, p := range All() {
		raw, err := readManifest(p.file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range imageLine.FindAllStringSubmatch(string(raw), -1) {
			ref := m[1]
			if !strings.Contains(ref, "@sha256:") || !strings.Contains(strings.SplitN(ref, "/", 2)[0], ".") {
				t.Errorf("%s: %s is not a fully qualified, digest-pinned reference", p.Name, ref)
			}
		}
	}
}

// Every add-on image comes from quay.io/simplyblock-io. The EKS-only images
// stay on public.ecr.aws.
func TestEveryImageComesFromTheSimplyblockOrganization(t *testing.T) {
	for _, ref := range Images() {
		if strings.HasPrefix(ref, "public.ecr.aws/") {
			continue
		}
		if !strings.HasPrefix(ref, "quay.io/simplyblock-io/") {
			t.Errorf("%s is not under quay.io/simplyblock-io", ref)
		}
	}
}

// Every image a manifest names is the default of an entry of the image list,
// the list a disconnected installation mirrors from, the config reloader the
// prometheus-operator names in a flag included.
func TestEveryManifestImageHasAnEntry(t *testing.T) {
	table, err := ResolveImages(t.Context(), imagestest.Resolver(t))
	if err != nil {
		t.Fatalf("ResolveImages: %v", err)
	}
	refs := Images()
	if !slices.ContainsFunc(refs, func(r string) bool { return strings.Contains(r, "prometheus-config-reloader") }) {
		t.Error("Images() leaves out the config reloader the prometheus-operator names in a flag")
	}
	for _, ref := range refs {
		if got, ok := table.Images[ref]; !ok || got != ref {
			t.Errorf("%s resolves to %q, want itself on a cluster with no mirror and no override", ref, got)
		}
	}
}

// installWith installs p into a fake client with the images of a resolver
// built by edit.
func installWith(t *testing.T, p Prerequisite, edit ...func(*images.Config)) client.Client {
	t.Helper()
	table, err := ResolveImages(t.Context(), imagestest.Resolver(t, edit...))
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	if err := p.Install(t.Context(), c, InstallOptions{Images: table, Namespace: "simplyblock"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func mirrored(c *images.Config) { c.MirrorRegistry = "mirror.example:5000" }

// With a mirror registry set, every image is rewritten to it, path and digest
// kept, including the helper image inside the local-path ConfigMap.
func TestImagesAreRewrittenToTheMirrorRegistry(t *testing.T) {
	ctx := context.Background()
	c := installWith(t, LocalPathProvisioner, mirrored)
	var d appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: "simplyblock", Name: "local-path-provisioner"}, &d); err != nil {
		t.Fatal(err)
	}
	want := "mirror.example:5000/simplyblock-io/local-path-provisioner:v0.0.30@sha256:"
	if img := d.Spec.Template.Spec.Containers[0].Image; !strings.HasPrefix(img, want) {
		t.Errorf("provisioner image = %s, want prefix %s", img, want)
	}
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "simplyblock", Name: "local-path-config"}, &cm); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cm.Data["helperPod.yaml"], "mirror.example:5000/simplyblock-io/busybox:1.37.0@sha256:") {
		t.Errorf("helper pod image not rewritten:\n%s", cm.Data["helperPod.yaml"])
	}
}

// The config reloader the prometheus-operator runs is named in a flag, and is
// moved to the mirror with the rest.
func TestTheConfigReloaderFollowsTheMirrorRegistry(t *testing.T) {
	c := installWith(t, PrometheusOperatorOpenShift, mirrored)
	var list appsv1.DeploymentList
	if err := c.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range list.Items {
		for _, ct := range d.Spec.Template.Spec.Containers {
			for _, arg := range ct.Args {
				if strings.HasPrefix(arg, "--prometheus-config-reloader=") {
					found = true
					if !strings.HasPrefix(arg, "--prometheus-config-reloader=mirror.example:5000/") {
						t.Errorf("the config reloader is not mirrored: %s", arg)
					}
				}
			}
		}
	}
	if !found {
		t.Fatal("no --prometheus-config-reloader flag was installed")
	}
}

// A component the list rejects on the cluster is not installed: on OpenShift
// the platform runs its own snapshot controller (test plan U-100).
func TestARejectedPrerequisiteIsReportedRejected(t *testing.T) {
	openShift, err := ResolveImages(t.Context(), imagestest.Resolver(t, func(c *images.Config) {
		c.Distribution = inventory.DistributionOpenShift
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !SnapshotController.Rejected(openShift) {
		t.Error("the snapshot controller is not rejected on OpenShift")
	}
	if LocalPathProvisioner.Rejected(openShift) {
		t.Error("the local-path provisioner is rejected on OpenShift")
	}
	vanilla, err := ResolveImages(t.Context(), imagestest.Resolver(t))
	if err != nil {
		t.Fatal(err)
	}
	if SnapshotController.Rejected(vanilla) {
		t.Error("the snapshot controller is rejected on Vanilla")
	}
}

// A changed resolution reads as Outdated, as a changed mirror did.
func TestTheDigestFollowsTheImages(t *testing.T) {
	plain, err := ResolveImages(t.Context(), imagestest.Resolver(t))
	if err != nil {
		t.Fatal(err)
	}
	mirror, err := ResolveImages(t.Context(), imagestest.Resolver(t, mirrored))
	if err != nil {
		t.Fatal(err)
	}
	if LocalPathProvisioner.Digest(InstallOptions{Images: plain}) == LocalPathProvisioner.Digest(InstallOptions{Images: mirror}) {
		t.Error("a mirrored install has the digest of an unmirrored one")
	}
}

// A manifest image two entries name as their default would resolve through
// whichever the map yields first, so it is refused.
func TestAManifestImageTwoEntriesNameIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "images.yaml")
	list := "version: 1\nimages:\n"
	for i, ref := range Images() {
		list += fmt.Sprintf("  entry-%d:\n    image: %s\n", i, ref)
	}
	list += "  twin:\n    image: " + Images()[0] + "\n"
	if err := os.WriteFile(path, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := images.NewResolver(images.Config{ListPath: path, Distribution: inventory.DistributionVanilla,
		Newest: imagestest.NothingServed, Served: imagestest.EveryResourceServed})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveImages(t.Context(), r); err == nil || !strings.Contains(err.Error(), Images()[0]) {
		t.Errorf("err = %v, want one naming the image two entries share", err)
	}
}
