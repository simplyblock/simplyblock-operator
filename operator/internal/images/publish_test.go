// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The forms published from a sealed file (design-image-list.md §5.4): the
// CSV's relatedImages and an entry's image under a channel.

package images

import (
	"reflect"
	"strings"
	"testing"

	"github.com/simplyblock/atlas/inventory"
)

// digest returns a digest made of one repeated hex character.
func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// sealedList is a sealed file over every case the related images cover.
var sealedList = strings.NewReplacer("D1", digest("1"), "D2", digest("2"), "D3", digest("3"),
	"D4", digest("4"), "D5", digest("5"), "D6", digest("6"), "D7", digest("7")).Replace(`version: 1
release: v26.4.0
channels:
  OpenShiftCertified:
    environment: OpenShift
    registries: [registry.connect.redhat.com, registry.redhat.io]
    mirror: false
images:
  csi-snapshotter:
    image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0@D1
    alternatives:
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/csi-snapshotter:v8.7.0@D2
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-snapshotter
  csi-provisioner:
    image: quay.io/simplyblock-io/csi-provisioner:v5.1.0@D3
    alternatives:
      - channel: OpenShiftCertified
        image: registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9:v4.22@D4
  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0@D5
    alternatives:
      - environment: OpenShift
        reject: true
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/snapshot-controller
  ebs-csi-driver:
    environment: EKS
    image: public.ecr.aws/ebs-csi-driver/aws-ebs-csi-driver:v1.40.0@D6
  simplyblock:
    image: quay.io/simplyblock-io/simplyblock:26.4.0@D7
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/simplyblock
`)

func parsedSealed(t *testing.T) *List {
	t.Helper()
	l, err := Parse([]byte(sealedList))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestTheCertifiedRelatedImages(t *testing.T) { // U-55, U-57, U-161
	got, err := parsedSealed(t).RelatedImages(inventory.DistributionOpenShift, "OpenShiftCertified")
	if err != nil {
		t.Fatal(err)
	}
	want := []RelatedImage{
		{Name: "csi-provisioner-v4.22", Image: "registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9@" + digest("4")},
		// Every served state: the default with no v1 served, the alternative with it.
		{Name: "csi-snapshotter-v8.2.0", Image: "registry.connect.redhat.com/simplyblock/csi-snapshotter@" + digest("1")},
		{Name: "csi-snapshotter-v8.7.0", Image: "registry.connect.redhat.com/simplyblock/csi-snapshotter@" + digest("2")},
		{Name: "simplyblock-26.4.0", Image: "registry.connect.redhat.com/simplyblock/simplyblock@" + digest("7")},
		// Neither the EKS-only entry nor the snapshot controller OpenShift rejects.
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("related images =\n%v\nwant\n%v", got, want)
	}
}

func TestTheUpstreamRelatedImages(t *testing.T) { // U-55
	got, err := parsedSealed(t).RelatedImages(inventory.DistributionOpenShift, ChannelUpstream)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got {
		if !strings.HasPrefix(r.Image, "quay.io/simplyblock-io/") {
			t.Errorf("%s = %s, not the upstream image", r.Name, r.Image)
		}
	}
	if len(got) != 4 {
		t.Errorf("related images = %v, want the provisioner, two snapshotters, and simplyblock", got)
	}
}

func TestRelatedImagesNeedASealedFile(t *testing.T) {
	l := parsedSealed(t)
	e := l.Images["simplyblock"]
	e.Image = "quay.io/simplyblock-io/simplyblock:26.4.0"
	l.Images["simplyblock"] = e
	if _, err := l.RelatedImages(inventory.DistributionOpenShift, ChannelUpstream); err == nil ||
		!strings.Contains(err.Error(), "simplyblock") {
		t.Errorf("err = %v, want one naming the entry without a digest", err)
	}
}

func TestTheDefaultImageUnderAChannel(t *testing.T) {
	l := parsedSealed(t)
	for _, tc := range []struct {
		name    Name
		channel Channel
		want    string
	}{
		{"simplyblock", ChannelUpstream, "quay.io/simplyblock-io/simplyblock:26.4.0@" + digest("7")},
		{"simplyblock", "OpenShiftCertified", "registry.connect.redhat.com/simplyblock/simplyblock@" + digest("7")},
		{"csi-provisioner", "OpenShiftCertified", "registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9:v4.22@" + digest("4")},
	} {
		got, err := l.DefaultImage(tc.name, inventory.DistributionOpenShift, tc.channel)
		if err != nil || got != tc.want {
			t.Errorf("%s under %s = %q, %v, want %s", tc.name, tc.channel, got, err, tc.want)
		}
	}
	if _, err := l.DefaultImage("snapshot-controller", inventory.DistributionOpenShift, ChannelUpstream); err == nil {
		t.Error("the default of an entry OpenShift rejects was returned")
	}
}

// A misspelled channel or distribution is refused, rather than answered with
// nothing or with the upstream images.
func TestAnUnknownChannelOrDistributionIsRefused(t *testing.T) {
	l := parsedSealed(t)
	if _, err := l.RelatedImages(inventory.DistributionOpenShift, "OpenshiftCertified"); err == nil {
		t.Error("RelatedImages accepted an undeclared channel")
	}
	if _, err := l.RelatedImages("Openshift", ChannelUpstream); err == nil {
		t.Error("RelatedImages accepted an unknown distribution")
	}
	if _, err := l.DefaultImage("simplyblock", inventory.DistributionOpenShift, "OpenshiftCertified"); err == nil {
		t.Error("DefaultImage accepted an undeclared channel")
	}
}

// An image whose tag already carries the entry's name is named by its tag.
func TestARelatedImageNameDoesNotRepeatTheEntry(t *testing.T) {
	l, err := Parse([]byte(`version: 1
release: v26.4.0
images:
  pnfs-mds:
    image: quay.io/simplyblock-io/spdkcsi:pnfs-mds-v26.4.0@` + digest("8") + `
`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := l.RelatedImages(inventory.DistributionOpenShift, ChannelUpstream)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "pnfs-mds-v26.4.0" {
		t.Errorf("related images = %v, want the one named pnfs-mds-v26.4.0", got)
	}
}
