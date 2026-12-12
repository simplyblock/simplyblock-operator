// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Matching an entry's alternatives against a cluster (design-image-list.md
// §4.3).

package images

import (
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/simplyblock/atlas/inventory"
)

// servedSet answers from a fixed set of group versions, and counts the
// questions.
type servedSet struct {
	versions map[string]bool
	err      error
	asked    int
}

// newest is served.NewestVersion over the fixed set: the first of versions
// the set serves.
func (s *servedSet) newest(_ context.Context, group string, versions ...string) (string, error) {
	s.asked++
	if s.err != nil {
		return "", s.err
	}
	for _, v := range versions {
		if s.versions[schema.GroupVersion{Group: group, Version: v}.String()] {
			return v, nil
		}
	}
	return "", nil
}

func serving(versions ...string) *servedSet {
	s := &servedSet{versions: map[string]bool{}}
	for _, v := range versions {
		s.versions[v] = true
	}
	return s
}

const snapshotterList = `version: 1` + certifiedChannel + `images:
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
  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0
    alternatives:
      - environment: OpenShift
        reject: true
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/snapshot-controller
  ebs-csi-provisioner:
    image: public.ecr.aws/csi-components/csi-provisioner:v6.4.0-eksbuild.2
    environment: EKS
  node-probe:
    image: quay.io/simplyblock-io/simplyblock-operator:v26.4.0
    alternatives:
      - environment: Talos
        image: quay.io/simplyblock-io/simplyblock-operator:v26.4.0-talos
      - environment: Talos
        channel: Upstream
        image: quay.io/simplyblock-io/simplyblock-operator:v26.4.0-talos-upstream
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/operator
`

func match(t *testing.T, name Name, env Environment, s *servedSet) Matched {
	t.Helper()
	l := parse(t, snapshotterList)
	m, err := l.Images[name].Match(t.Context(), env, s.newest, nil)
	if err != nil {
		t.Fatalf("Match(%s, %+v): %v", name, env, err)
	}
	return m
}

var (
	vanilla   = Environment{Distribution: inventory.DistributionVanilla, Channel: ChannelUpstream}
	openshift = Environment{Distribution: inventory.DistributionOpenShift, Channel: ChannelUpstream}
	certified = Environment{Distribution: inventory.DistributionOpenShift, Channel: ChannelOpenShiftCertified}
	talos     = Environment{Distribution: inventory.DistributionTalos, Channel: ChannelUpstream}
)

func TestNoAlternativeMatches(t *testing.T) { // U-16
	m := match(t, "csi-snapshotter", vanilla, serving())
	if m.Image != "quay.io/simplyblock-io/csi-snapshotter:v8.2.0" || m.Alternative != nil {
		t.Errorf("got %+v, want the entry's image", m)
	}
}

func TestOnlyAnEnvironmentAlternativeMatches(t *testing.T) { // U-17
	m := match(t, "node-probe", Environment{Distribution: inventory.DistributionTalos, Channel: ChannelOpenShiftCertified}, serving())
	if m.Image != "quay.io/simplyblock-io/simplyblock-operator:v26.4.0-talos" {
		t.Errorf("got %q, want the Talos alternative", m.Image)
	}
	if m.Alternative == nil || m.Alternative.Matchers() != "environment=Talos" {
		t.Errorf("winning alternative %+v, want environment=Talos", m.Alternative)
	}
}

func TestOnlyAnAPIVersionAlternativeMatches(t *testing.T) { // U-18
	m := match(t, "csi-snapshotter", vanilla, serving("groupsnapshot.storage.k8s.io/v1"))
	if m.Image != "quay.io/simplyblock-io/csi-snapshotter:v8.7.0" {
		t.Errorf("got %q, want v8.7.0", m.Image)
	}
}

func TestTwoMatchersBeatOne(t *testing.T) { // U-19, U-170
	m := match(t, "node-probe", talos, serving())
	if m.Image != "quay.io/simplyblock-io/simplyblock-operator:v26.4.0-talos-upstream" {
		t.Errorf("got %q, want the alternative naming environment and channel", m.Image)
	}
	if got := m.Alternative.Matchers(); got != "environment=Talos,channel=Upstream" {
		t.Errorf("matchers %q", got)
	}
}

func TestAnAlternativeWhereOnlyOneMatcherHoldsDoesNotMatch(t *testing.T) { // U-20
	// channel=OpenShiftCertified with v1beta2 holds on the version only.
	m := match(t, "csi-snapshotter", openshift, serving("groupsnapshot.storage.k8s.io/v1beta2"))
	if m.Image != "quay.io/simplyblock-io/csi-snapshotter:v8.4.0" {
		t.Errorf("got %q, want the apiVersion alternative alone", m.Image)
	}
}

func TestTheSnapshotterTable(t *testing.T) { // U-21 (design §4.3, before the repository move)
	for _, row := range []struct {
		name   string
		env    Environment
		served []string
		want   string
	}{
		{"vanilla, none served", vanilla, nil, "quay.io/simplyblock-io/csi-snapshotter:v8.2.0"},
		{"vanilla, v1beta2", vanilla, []string{"groupsnapshot.storage.k8s.io/v1beta2"}, "quay.io/simplyblock-io/csi-snapshotter:v8.4.0"},
		{"certified, v1beta2", certified, []string{"groupsnapshot.storage.k8s.io/v1beta2"}, "registry.redhat.io/openshift4/ose-csi-external-snapshotter-rhel9:v4.18"},
		{"certified, v1", certified, []string{"groupsnapshot.storage.k8s.io/v1"}, "quay.io/simplyblock-io/csi-snapshotter:v8.7.0"},
		{"certified, none served", certified, nil, "quay.io/simplyblock-io/csi-snapshotter:v8.2.0"},
		{"OpenShift by Helm, v1beta2", openshift, []string{"groupsnapshot.storage.k8s.io/v1beta2"}, "quay.io/simplyblock-io/csi-snapshotter:v8.4.0"},
	} {
		t.Run(row.name, func(t *testing.T) {
			if m := match(t, "csi-snapshotter", row.env, serving(row.served...)); m.Image != row.want {
				t.Errorf("got %q, want %q", m.Image, row.want)
			}
		})
	}
}

func TestTheNewestServedVersionMatches(t *testing.T) { // U-178
	m := match(t, "csi-snapshotter", vanilla, serving("groupsnapshot.storage.k8s.io/v1beta2", "groupsnapshot.storage.k8s.io/v1"))
	if m.Image != "quay.io/simplyblock-io/csi-snapshotter:v8.7.0" {
		t.Errorf("got %q, want v8.7.0 for the newest served version", m.Image)
	}
	if got := m.Alternative.Matchers(); got != "apiVersion=groupsnapshot.storage.k8s.io/v1" {
		t.Errorf("matchers %q", got)
	}
}

func TestOneQuestionPerGroup(t *testing.T) {
	s := serving("groupsnapshot.storage.k8s.io/v1")
	match(t, "csi-snapshotter", vanilla, s)
	if s.asked != 1 {
		t.Errorf("asked %d times, want one question for the group", s.asked)
	}
}

func TestAnotherVersionOfTheGroupDoesNotMatch(t *testing.T) { // U-22
	m := match(t, "csi-snapshotter", vanilla, serving("groupsnapshot.storage.k8s.io/v1beta1"))
	if m.Image != "quay.io/simplyblock-io/csi-snapshotter:v8.2.0" {
		t.Errorf("got %q, want the default", m.Image)
	}
}

func TestAnEntryForOneEnvironmentIsNotDeployedElsewhere(t *testing.T) { // U-23
	l := parse(t, snapshotterList)
	if l.Images["ebs-csi-provisioner"].DeployedOn(inventory.DistributionVanilla) {
		t.Error("an EKS-only entry is deployed on Vanilla")
	}
	if !l.Images["ebs-csi-provisioner"].DeployedOn(inventory.DistributionEKS) {
		t.Error("an EKS-only entry is not deployed on EKS")
	}
}

func TestARejection(t *testing.T) { // U-93 (matching)
	if m := match(t, "snapshot-controller", openshift, serving()); !m.Rejected || m.Image != "" {
		t.Errorf("OpenShift: %+v, want a rejection", m)
	}
	for _, d := range []inventory.Distribution{inventory.DistributionVanilla, inventory.DistributionEKS, inventory.DistributionTalos} {
		env := Environment{Distribution: d, Channel: ChannelUpstream}
		if m := match(t, "snapshot-controller", env, serving()); m.Rejected || m.Image == "" {
			t.Errorf("%s: %+v, want the default", d, m)
		}
	}
}

// A rejection that holds wins over every image alternative, however many
// matchers that one names: the platform owns the component there.
// Validation refuses such an entry (TestAnImageARejectionAlwaysShadowsIsRefused),
// so the entry is built here without it.
func TestARejectionBeatsAMoreSpecificImage(t *testing.T) { // U-96
	e := Entry{Image: "quay.io/simplyblock-io/snapshot-controller:v8.2.0", Alternatives: []Alternative{
		{Environment: inventory.DistributionOpenShift, Reject: true},
		{Environment: inventory.DistributionOpenShift, APIVersion: "snapshot.storage.k8s.io/v1beta1",
			Image: "quay.io/simplyblock-io/snapshot-controller:v6.3.0"},
	}}
	m, err := e.match(openshift, map[string]string{"snapshot.storage.k8s.io": "v1beta1"})
	if err != nil || !m.Rejected || m.Image != "" {
		t.Errorf("got %+v, %v, want the rejection", m, err)
	}
}

func TestServedVersionsAreAskedOnlyWhenAnAlternativeNamesOne(t *testing.T) { // U-29 (matching)
	s := serving()
	match(t, "node-probe", talos, s)
	if s.asked != 0 {
		t.Errorf("asked %d times for an entry without an apiVersion alternative", s.asked)
	}
}

func TestATieErrorNamesItsEntryOnlyWhereItKnowsIt(t *testing.T) {
	if got := (&TieError{A: "environment=OpenShift", B: "channel=Upstream"}).Error(); strings.Contains(got, "entry :") {
		t.Errorf("message %q names an empty entry", got)
	}
}

func TestAServedErrorIsReturned(t *testing.T) { // U-30 (matching)
	l := parse(t, snapshotterList)
	boom := errors.New("connection refused")
	if _, err := l.Images["csi-snapshotter"].Match(t.Context(), vanilla, (&servedSet{err: boom}).newest, nil); !errors.Is(err, boom) {
		t.Errorf("err = %v, want the served error", err)
	}
}
