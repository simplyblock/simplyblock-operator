// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// An apiVersion matcher that names resources (design-image-list.md §4.3):
// the version holds only where the cluster serves every resource named at it,
// so a CRD left behind alone does not move an entry to that version.

package images

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// resourceSet serves the group versions and the resources given, a resource
// as group/version/resource.
type resourceSet struct {
	servedSet
	resources map[string]bool
}

func (s *resourceSet) served(_ context.Context, gvr schema.GroupVersionResource) (bool, error) {
	return s.resources[gvr.GroupVersion().String()+"/"+gvr.Resource], nil
}

func servingResources(versions []string, resources ...string) *resourceSet {
	s := &resourceSet{servedSet: *serving(versions...), resources: map[string]bool{}}
	for _, r := range resources {
		s.resources[r] = true
	}
	return s
}

const groupSnapshotResources = `[volumegroupsnapshots, volumegroupsnapshotcontents, volumegroupsnapshotclasses]`

const resourceList = `version: 1
images:
  csi-snapshotter:
    image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0
    alternatives:
      - apiVersion: groupsnapshot.storage.k8s.io/v1beta2
        resources: ` + groupSnapshotResources + `
        image: quay.io/simplyblock-io/csi-snapshotter:v8.4.0
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        resources: ` + groupSnapshotResources + `
        image: quay.io/simplyblock-io/csi-snapshotter:v8.7.0
`

func matchResources(t *testing.T, s *resourceSet) string {
	t.Helper()
	l := parse(t, resourceList)
	m, err := l.Images["csi-snapshotter"].Match(t.Context(), vanilla, s.newest, s.served)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	return m.Image
}

func TestAVersionServingEveryNamedResourceHolds(t *testing.T) {
	s := servingResources([]string{"groupsnapshot.storage.k8s.io/v1"},
		"groupsnapshot.storage.k8s.io/v1/volumegroupsnapshots",
		"groupsnapshot.storage.k8s.io/v1/volumegroupsnapshotcontents",
		"groupsnapshot.storage.k8s.io/v1/volumegroupsnapshotclasses")
	if got := matchResources(t, s); !strings.HasSuffix(got, ":v8.7.0") {
		t.Errorf("image = %s, want v8.7.0", got)
	}
}

// Regression: the Talos lab kept only volumegroupsnapshotclasses at v1 from an
// earlier release, and the snapshotter resolved to v8.7.0, which then found no
// VolumeGroupSnapshot CRDs and turned group snapshots off.
func TestAVersionServingOnlySomeNamedResourcesDoesNotHold(t *testing.T) {
	s := servingResources([]string{"groupsnapshot.storage.k8s.io/v1"},
		"groupsnapshot.storage.k8s.io/v1/volumegroupsnapshotclasses")
	if got := matchResources(t, s); !strings.HasSuffix(got, ":v8.2.0") {
		t.Errorf("image = %s, want the default v8.2.0", got)
	}
}

// A partial newest version gives way to an older version that is complete.
func TestAnIncompleteNewestVersionFallsBackToACompleteOlderOne(t *testing.T) {
	s := servingResources(
		[]string{"groupsnapshot.storage.k8s.io/v1", "groupsnapshot.storage.k8s.io/v1beta2"},
		"groupsnapshot.storage.k8s.io/v1/volumegroupsnapshotclasses",
		"groupsnapshot.storage.k8s.io/v1beta2/volumegroupsnapshots",
		"groupsnapshot.storage.k8s.io/v1beta2/volumegroupsnapshotcontents",
		"groupsnapshot.storage.k8s.io/v1beta2/volumegroupsnapshotclasses")
	if got := matchResources(t, s); !strings.HasSuffix(got, ":v8.4.0") {
		t.Errorf("image = %s, want v8.4.0 at v1beta2", got)
	}
}

func TestResourcesWithoutAnAPIVersionAreRefused(t *testing.T) {
	_, err := Parse([]byte(`version: 1
images:
  a:
    image: quay.io/simplyblock-io/a:v1
    alternatives:
      - environment: OpenShift
        resources: [things]
        image: quay.io/simplyblock-io/a:v2
`))
	if err == nil || !strings.Contains(err.Error(), "resources") {
		t.Errorf("Parse = %v, want resources without an apiVersion refused", err)
	}
}

// Whether a version holds is one answer per entry, so two alternatives naming
// one apiVersion name the same resources.
func TestOneAPIVersionNamingDifferentResourcesIsRefused(t *testing.T) {
	_, err := Parse([]byte(`version: 1
images:
  a:
    image: quay.io/simplyblock-io/a:v1
    alternatives:
      - apiVersion: example.com/v1
        resources: [things]
        image: quay.io/simplyblock-io/a:v2
      - environment: OpenShift
        apiVersion: example.com/v1
        image: quay.io/simplyblock-io/a:v3
`))
	if err == nil || !strings.Contains(err.Error(), "resources") {
		t.Errorf("Parse = %v, want differing resources for one apiVersion refused", err)
	}
}

// The resolver asks the cluster about the resources an alternative names, and
// refuses to start on a list that names them without a way to ask.
func TestTheResolverAsksAboutNamedResources(t *testing.T) {
	path := writeList(t, resourceList)
	if _, err := NewResolver(Config{ListPath: path, Distribution: vanilla.Distribution,
		Newest: serving().newest, OperatorImage: "quay.io/simplyblock-io/simplyblock-operator:v26.4.0"}); err == nil ||
		!strings.Contains(err.Error(), "resources") {
		t.Errorf("NewResolver without Served = %v, want it refused", err)
	}

	s := servingResources([]string{"groupsnapshot.storage.k8s.io/v1"},
		"groupsnapshot.storage.k8s.io/v1/volumegroupsnapshotclasses")
	r := newResolver(t, Config{ListPath: path, Newest: s.newest, Served: s.served})
	if got := resolve(t, r, "csi-snapshotter"); !strings.HasSuffix(got.Image, ":v8.2.0") {
		t.Errorf("csi-snapshotter = %s, want the default v8.2.0", got.Image)
	}
}
