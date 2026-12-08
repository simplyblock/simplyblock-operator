// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// On OpenShift the provisioner, attacher, resizer, and node-driver-registrar
// run as Red Hat's builds from registry.redhat.io, which OpenShift CSI
// certification accepts without certifying a build of our own, and every other
// cluster keeps the upstream builds mirrored under quay.io/simplyblock-io,
// because registry.redhat.io needs a pull secret only OpenShift has. The newer
// sidecar releases those builds carry need RBAC the older ones did not, and the
// OLM bundle has to list the images so a disconnected cluster mirrors them.

package driver

import (
	"os"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/simplyblock/atlas/inventory"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// redHatSidecarRepositories is the registry.redhat.io repository each of the
// four sidecars runs from on OpenShift, by container name.
var redHatSidecarRepositories = map[string]string{
	"csi-provisioner": "registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9",
	"csi-attacher":    "registry.redhat.io/openshift4/ose-csi-external-attacher-rhel9",
	"csi-resizer":     "registry.redhat.io/openshift4/ose-csi-external-resizer-rhel9",
	"csi-registrar":   "registry.redhat.io/openshift4/ose-csi-node-driver-registrar-rhel9",
}

// sidecarImagesOn builds the driver's workloads on a cluster of the given
// distribution and returns the image of every container, by container name.
func sidecarImagesOn(
	t *testing.T, distribution inventory.Distribution, d *simplyblockv1alpha2.SimplyblockDriver,
) map[string]string {
	t.Helper()
	r := &SimplyblockDriverReconciler{
		Snapshots:    fixedSnapshotAPI{served: true},
		Distribution: distribution,
	}
	objects, err := r.desired(t.Context(), d, testImage)
	if err != nil {
		t.Fatalf("building the object set: %v", err)
	}

	images := map[string]string{}
	record := func(containers []corev1.Container) {
		for _, c := range containers {
			images[c.Name] = c.Image
		}
	}
	for _, obj := range objects {
		switch o := obj.(type) {
		case *appsv1.StatefulSet:
			record(o.Spec.Template.Spec.Containers)
		case *appsv1.DaemonSet:
			record(o.Spec.Template.Spec.Containers)
		}
	}
	return images
}

// On OpenShift the four sidecars run as Red Hat's builds, each pinned by
// digest so that a rebuild Red Hat pushes under the same tag is not a driver
// rollout nobody made.
func TestOpenShiftRunsRedHatsBuildsOfFourSidecars(t *testing.T) {
	images := sidecarImagesOn(t, inventory.DistributionOpenShift, testDriver("simplyblock"))

	for container, repository := range redHatSidecarRepositories {
		image := images[container]
		if !strings.HasPrefix(image, repository+"@sha256:") {
			t.Errorf("%s runs %q on OpenShift, want Red Hat's build %s pinned by digest",
				container, image, repository)
		}
	}
}

// The sidecars Red Hat publishes no build of, or that were not moved, keep
// their upstream images on OpenShift.
func TestOpenShiftKeepsTheUpstreamBuildsOfTheOtherSidecars(t *testing.T) {
	images := sidecarImagesOn(t, inventory.DistributionOpenShift, testDriver("simplyblock"))

	for container, want := range map[string]string{
		"csi-snapshotter":    defaultSnapshotterImage,
		"csi-health-monitor": defaultHealthMonitorImage,
	} {
		if images[container] != want {
			t.Errorf("%s runs %q on OpenShift, want %q", container, images[container], want)
		}
	}
}

// Every other cluster runs the upstream builds: registry.redhat.io needs a
// pull secret that only OpenShift has, so a Red Hat image there never starts.
func TestOtherDistributionsRunTheUpstreamSidecars(t *testing.T) {
	want := map[string]string{
		"csi-provisioner": defaultProvisionerImage,
		"csi-attacher":    defaultAttacherImage,
		"csi-resizer":     defaultResizerImage,
		"csi-registrar":   defaultNodeDriverRegistrarImage,
	}
	for _, distribution := range []inventory.Distribution{
		inventory.DistributionVanilla, inventory.DistributionTalos, inventory.DistributionEKS, "",
	} {
		images := sidecarImagesOn(t, distribution, testDriver("simplyblock"))
		for container, image := range want {
			if images[container] != image {
				t.Errorf("%s runs %q on %q, want %q", container, images[container], distribution, image)
			}
		}
	}
}

// An image the deployment set in spec.sidecarImages is the deployment's
// choice, on OpenShift as anywhere else.
func TestASidecarImageTheDeploymentSetWinsOnOpenShift(t *testing.T) {
	const pinned = "registry.example.com/csi-provisioner:v9.9.9"
	d := testDriver("simplyblock")
	d.Spec.SidecarImages = simplyblockv1alpha2.SidecarImages{Provisioner: pinned}

	images := sidecarImagesOn(t, inventory.DistributionOpenShift, d)

	if images["csi-provisioner"] != pinned {
		t.Errorf("csi-provisioner runs %q, want the deployment's %q", images["csi-provisioner"], pinned)
	}
	if !strings.HasPrefix(images["csi-attacher"], redHatSidecarRepositories["csi-attacher"]+"@") {
		t.Errorf("csi-attacher runs %q: one override moved a sidecar it does not name",
			images["csi-attacher"])
	}
}

// grants reports whether the rules allow every verb on the resource.
func grants(rules []rbacv1.PolicyRule, group, resource string, verbs ...string) bool {
	for _, verb := range verbs {
		allowed := slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool {
			return slices.Contains(r.APIGroups, group) &&
				slices.Contains(r.Resources, resource) &&
				slices.Contains(r.Verbs, verb)
		})
		if !allowed {
			return false
		}
	}
	return true
}

// csi-provisioner 6 and csi-resizer 2 watch VolumeAttributesClass wherever
// storage.k8s.io/v1 serves it (Kubernetes 1.34 and later), and csi-provisioner
// 6.2 puts a protection finalizer on a VolumeSnapshot a volume is restored
// from. Without these rules the watch fails on every retry and the finalizer
// is never written.
func TestTheNewerSidecarsHaveTheRulesTheyNeed(t *testing.T) {
	for _, component := range []string{"provisioner", "resizer"} {
		if !grants(clusterRoleRules[component], "storage.k8s.io", "volumeattributesclasses",
			"get", "list", "watch") {
			t.Errorf("the %s cannot watch VolumeAttributesClasses", component)
		}
	}
	if !grants(clusterRoleRules["provisioner"], "snapshot.storage.k8s.io", "volumesnapshots",
		"get", "list", "watch", "update", "patch") {
		t.Error("the provisioner cannot keep its protection finalizer on a source VolumeSnapshot")
	}
}

// operatorMakefile is the operator's Makefile, which writes the CSV.
const operatorMakefile = "../../../Makefile"

// The bundle lists every image the operator deploys on OpenShift in the CSV's
// relatedImages, which is what a disconnected cluster mirrors. A sidecar
// image missing there is one such a cluster cannot pull.
func TestTheBundleListsTheOpenShiftSidecarImages(t *testing.T) {
	raw, err := os.ReadFile(operatorMakefile)
	if err != nil {
		t.Fatalf("reading %s: %v", operatorMakefile, err)
	}
	images := sidecarImagesOn(t, inventory.DistributionOpenShift, testDriver("simplyblock"))

	for container := range redHatSidecarRepositories {
		if !strings.Contains(string(raw), `"image": "`+images[container]+`"`) {
			t.Errorf("the CSV's relatedImages in %s do not list %s's image %q",
				operatorMakefile, container, images[container])
		}
	}
}
