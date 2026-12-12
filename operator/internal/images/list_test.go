// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The base file's format and its validation (design-image-list.md §4.1, §4.2,
// §4.4), against fixture files.

package images

import (
	"strings"
	"testing"

	"github.com/simplyblock/atlas/inventory"
)

// parse parses and validates a fixture, failing the test on an error.
func parse(t *testing.T, doc string) *List {
	t.Helper()
	l, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return l
}

// refused asserts that the fixture fails Parse with an error naming every
// fragment given.
func refused(t *testing.T, doc string, fragments ...string) {
	t.Helper()
	_, err := Parse([]byte(doc))
	if err == nil {
		t.Fatalf("Parse accepted the fixture; want an error naming %q", fragments)
	}
	for _, f := range fragments {
		if !strings.Contains(err.Error(), f) {
			t.Errorf("error %q does not name %q", err, f)
		}
	}
}

const certifiedChannel = `
channels:
  OpenShiftCertified:
    environment: OpenShift
    registries: [registry.connect.redhat.com, registry.redhat.io]
    mirror: false
`

func TestAnAlternativeWithoutAMatcherIsRefused(t *testing.T) { // U-06
	refused(t, `version: 1
images:
  csi-provisioner:
    image: quay.io/simplyblock-io/csi-provisioner:v5.1.0
    alternatives:
      - image: quay.io/simplyblock-io/csi-provisioner:v5.2.0
`, "csi-provisioner", "matcher")
}

func TestTwoAlternativesWithTheSameMatchersAreRefused(t *testing.T) { // U-07
	refused(t, `version: 1
images:
  csi-snapshotter:
    image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0
    alternatives:
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/csi-snapshotter:v8.7.0
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/csi-snapshotter:v8.6.0
`, "csi-snapshotter", "same matchers")
}

func TestAnEntryWithoutAlternativesIsValid(t *testing.T) { // U-08
	l := parse(t, `version: 1
images:
  busybox:
    image: quay.io/simplyblock-io/busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec
`)
	if got := l.Images["busybox"].Image; !strings.HasPrefix(got, "quay.io/simplyblock-io/busybox:1.37.0@sha256:") {
		t.Errorf("image = %q", got)
	}
}

func TestAnUnknownFieldIsRefused(t *testing.T) { // U-09
	refused(t, `version: 1
images:
  busybox:
    image: quay.io/simplyblock-io/busybox:1.37.0
    pullByTag: true
`, "pullByTag")
}

func TestAVersionOtherThanOneIsRefused(t *testing.T) { // U-10
	refused(t, `version: 2
images:
  busybox:
    image: quay.io/simplyblock-io/busybox:1.37.0
`, "version")
}

func TestTheReferenceRules(t *testing.T) { // U-153
	for _, ok := range []string{
		"quay.io/simplyblock-io/spdkcsi:v26.4.0",
		"quay.io/simplyblock-io/busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec",
		"quay.io/simplyblock-io/spdkcsi:${release}",
		"quay.io/simplyblock-io/ultra:${version}",
		"quay.io/simplyblock-io/ultra:${version}-latest",
	} {
		parse(t, "version: 1\nimages:\n  e:\n    image: "+ok+"\n")
	}
	for image, fragment := range map[string]string{
		"quay.io/simplyblock-io/busybox":                      "tag",
		"quay.io/simplyblock-io/busybox@sha256:" + hex64("a"): "tag",
		"quay.io/simplyblock-io/${release}:v1":                "placeholder",
		"quay.io/simplyblock-io/spdkcsi:${build}":             "${build}",
		"quay.io/simplyblock-io/spdkcsi:v1@sha256:abc":        "digest",
		"Quay.io/Simplyblock/spdkcsi:v1":                      "repository",
	} {
		refused(t, "version: 1\nimages:\n  e:\n    image: "+image+"\n", fragment)
	}
}

func TestImageRejectAndMirrorExcludeEachOther(t *testing.T) { // U-98
	for alt, fragment := range map[string]string{
		"environment: OpenShift\n        image: quay.io/x/y:v1\n        reject: true": "both",
		"environment: OpenShift": "neither",
		"environment: OpenShift\n        reject: true\n        mirror: false": "mirror",
	} {
		refused(t, `version: 1
images:
  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0
    alternatives:
      - `+alt+"\n", "snapshot-controller", fragment)
	}
}

func TestAnEntryRejectedEverywhereIsRefused(t *testing.T) { // U-99
	refused(t, `version: 1
images:
  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0
    environment: OpenShift
    alternatives:
      - environment: OpenShift
        reject: true
`, "snapshot-controller", "rejected")
}

func TestUndeclaredChannelsAreRefused(t *testing.T) { // U-168
	refused(t, `version: 1
images:
  spdkcsi:
    image: quay.io/simplyblock-io/spdkcsi:v26.4.0
    alternatives:
      - channel: RancherCertified
        image: registry.rancher.com/simplyblock/spdkcsi:v26.4.0
`, "RancherCertified")
	refused(t, `version: 1
images:
  spdkcsi:
    image: quay.io/simplyblock-io/spdkcsi:v26.4.0
    repositories:
      RancherCertified: registry.rancher.com/simplyblock/spdkcsi
`, "RancherCertified")
	// Upstream needs no declaration.
	parse(t, `version: 1
images:
  spdkcsi:
    image: quay.io/simplyblock-io/spdkcsi:v26.4.0
    alternatives:
      - channel: Upstream
        environment: Talos
        image: quay.io/simplyblock-io/spdkcsi:v26.4.0-talos
`)
}

func TestATieIsRefusedAndNamesBothAlternatives(t *testing.T) { // U-12
	refused(t, `version: 1
images:
  csi-snapshotter:
    image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0
    alternatives:
      - environment: OpenShift
        image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0-ocp
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/csi-snapshotter:v8.7.0
`, "csi-snapshotter", "environment=OpenShift", "apiVersion=groupsnapshot.storage.k8s.io/v1")
}

func TestAMoreSpecificAlternativeBreaksTheTie(t *testing.T) { // U-13
	parse(t, `version: 1
images:
  csi-snapshotter:
    image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0
    alternatives:
      - environment: OpenShift
        image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0-ocp
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/csi-snapshotter:v8.7.0
      - environment: OpenShift
        apiVersion: groupsnapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/csi-snapshotter:v8.7.0-ocp
`)
}

// A rejection and an image of equal specificity that both hold are no tie,
// because the rejection wins.
func TestARejectionBesideAnImageOfEqualSpecificityIsNoTie(t *testing.T) { // U-97
	l := parse(t, `version: 1
images:
  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0
    alternatives:
      - environment: OpenShift
        reject: true
      - apiVersion: snapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/snapshot-controller:v8.7.0
`)
	served := map[string]string{"snapshot.storage.k8s.io": "v1"}
	m, err := l.Images["snapshot-controller"].match(openshift, served)
	if err != nil || !m.Rejected {
		t.Errorf("OpenShift serving v1: %+v, %v, want the rejection", m, err)
	}
	m, err = l.Images["snapshot-controller"].match(vanilla, served)
	if err != nil || m.Rejected || !strings.HasSuffix(m.Image, ":v8.7.0") {
		t.Errorf("Vanilla serving v1: %+v, %v, want v8.7.0", m, err)
	}
}

func TestTheTieCheckEnumeratesEveryCombination(t *testing.T) { // U-14, U-15, U-150, U-178
	l := parse(t, `version: 1`+certifiedChannel+`images:
  csi-snapshotter:
    image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0
    alternatives:
      - apiVersion: groupsnapshot.storage.k8s.io/v1beta2
        image: quay.io/simplyblock-io/csi-snapshotter:v8.4.0
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/csi-snapshotter:v8.7.0
      - channel: OpenShiftCertified
        apiVersion: groupsnapshot.storage.k8s.io/v1beta2
        image: registry.redhat.io/openshift4/ose-csi-external-snapshotter-rhel9:v4.18
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-snapshotter
`)
	combos := l.Combinations("csi-snapshotter")
	want := len(inventory.Distributions()) * 2 * 3
	if len(combos) != want {
		t.Fatalf("%d combinations, want %d (every distribution, both channels, three served states)", len(combos), want)
	}
	var noneServed, distributions = 0, map[inventory.Distribution]bool{}
	for _, c := range combos {
		distributions[c.Environment.Distribution] = true
		newest, named := c.Newest["groupsnapshot.storage.k8s.io"]
		if named && newest == "" {
			noneServed++
		}
	}
	if noneServed != len(inventory.Distributions())*2 {
		t.Errorf("%d combinations serve no version, want one per distribution and channel", noneServed)
	}
	for _, d := range inventory.Distributions() {
		if !distributions[d] {
			t.Errorf("distribution %s is not enumerated", d)
		}
	}
}

func TestCompletenessUnderADeclaredChannel(t *testing.T) { // U-148
	refused(t, `version: 1`+certifiedChannel+`images:
  spdkcsi:
    image: quay.io/simplyblock-io/spdkcsi:v26.4.0
`, "spdkcsi", "OpenShiftCertified")

	// A rejected entry needs nothing on the channel's registries where it is
	// rejected, and a repository covers it everywhere else.
	parse(t, `version: 1`+certifiedChannel+`images:
  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0
    alternatives:
      - environment: OpenShift
        reject: true
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/snapshot-controller
`)
}

func TestCompletenessReadsTheChannelsEnvironmentOnly(t *testing.T) { // U-179
	// Deployed on EKS only: no certified bundle runs it, so it needs no
	// certified repository.
	parse(t, `version: 1`+certifiedChannel+`images:
  ebs-csi-provisioner:
    image: public.ecr.aws/csi-components/csi-provisioner:v6.4.0-eksbuild.2
    environment: EKS
`)
	// Deployed on OpenShift too: it needs one.
	refused(t, `version: 1`+certifiedChannel+`images:
  ebs-csi-provisioner:
    image: public.ecr.aws/csi-components/csi-provisioner:v6.4.0-eksbuild.2
`, "ebs-csi-provisioner", "OpenShiftCertified")
}

func TestAChannelDeclaresItsEnvironment(t *testing.T) {
	refused(t, `version: 1
channels:
  OpenShiftCertified:
    registries: [registry.connect.redhat.com]
images:
  busybox:
    image: quay.io/simplyblock-io/busybox:1.37.0
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/busybox
`, "OpenShiftCertified", "environment")
}

func TestNoUpstreamImageOnACertifiedRegistry(t *testing.T) { // U-149
	refused(t, `version: 1`+certifiedChannel+`images:
  csi-provisioner:
    image: registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9:v4.18
`, "csi-provisioner", "Upstream", "registry.redhat.io")
}

func TestASecondChannelChecksItsOwnRegistries(t *testing.T) { // U-169
	const channels = `
channels:
  OpenShiftCertified:
    environment: OpenShift
    registries: [registry.connect.redhat.com, registry.redhat.io]
  RancherCertified:
    environment: Rancher
    registries: [registry.rancher.com]
`
	parse(t, `version: 1`+channels+`images:
  spdkcsi:
    image: quay.io/simplyblock-io/spdkcsi:v26.4.0
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-driver
      RancherCertified: registry.rancher.com/simplyblock/csi-driver
`)
	refused(t, `version: 1`+channels+`images:
  spdkcsi:
    image: quay.io/simplyblock-io/spdkcsi:v26.4.0
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-driver
      RancherCertified: registry.connect.redhat.com/simplyblock/csi-driver
`, "spdkcsi", "RancherCertified")
}

func TestTheFoundationDBMonitorTagIsTheDatabaseVersion(t *testing.T) { // U-172
	l := parse(t, `version: 1
images:
  fdb-kubernetes-monitor:
    image: quay.io/simplyblock-io/fdb-kubernetes-monitor:7.3.62
`)
	if err := l.CheckFoundationDBVersion("7.3.63"); err == nil {
		t.Error("a monitor tagged 7.3.62 passed against database version 7.3.63")
	}
	if err := l.CheckFoundationDBVersion("7.3.62"); err != nil {
		t.Errorf("matching versions: %v", err)
	}
}

func hex64(c string) string { return strings.Repeat(c, 64) }

// An image alternative naming every matcher a rejection names holds only where
// the rejection holds too, so it can never be chosen, and is refused.
func TestAnImageARejectionAlwaysShadowsIsRefused(t *testing.T) {
	refused(t, `version: 1
images:
  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0
    alternatives:
      - environment: OpenShift
        reject: true
      - environment: OpenShift
        apiVersion: snapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/snapshot-controller:v8.7.0
`, "snapshot-controller", "environment=OpenShift,apiVersion=snapshot.storage.k8s.io/v1", "never")
}
