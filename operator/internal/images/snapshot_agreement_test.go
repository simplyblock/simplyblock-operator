// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The shipped list's csi-snapshotter and snapshot-controller agree on the
// group snapshot API: both move between external-snapshotter releases at the
// same served versions, and only where every group snapshot resource is served.

package images_test

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/simplyblock/simplyblock-operator/internal/groupsnapshot"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

// snapshotRelease resolves name on a cluster serving the group snapshot
// versions given, each with the resources given, and returns its tag.
func snapshotRelease(t *testing.T, name images.Name, versions map[string][]string) string {
	t.Helper()
	r := imagestest.Resolver(t, func(c *images.Config) {
		c.Newest = func(_ context.Context, group string, vs ...string) (string, error) {
			for _, v := range vs {
				if _, ok := versions[v]; ok && group == groupsnapshot.Group {
					return v, nil
				}
			}
			return "", nil
		}
		c.Served = func(_ context.Context, gvr schema.GroupVersionResource) (bool, error) {
			return gvr.Group == groupsnapshot.Group && slices.Contains(versions[gvr.Version], gvr.Resource), nil
		}
	})
	res, err := r.Resolve(t.Context(), name)
	if err != nil {
		t.Fatalf("resolve %s: %v", name, err)
	}
	_, tag, _ := strings.Cut(res.Image[strings.LastIndex(res.Image, "/")+1:], ":")
	tag, _, _ = strings.Cut(tag, "@")
	return tag
}

func TestTheSnapshotterAndTheSnapshotControllerAgreeOnTheGroupSnapshotAPI(t *testing.T) {
	for _, tc := range []struct {
		name     string
		versions map[string][]string
	}{
		{"none", nil},
		{"v1beta1", map[string][]string{"v1beta1": groupsnapshot.Resources}},
		{"v1beta2", map[string][]string{"v1beta2": groupsnapshot.Resources}},
		{"v1", map[string][]string{"v1": groupsnapshot.Resources}},
		{"the class alone at v1", map[string][]string{"v1": {"volumegroupsnapshotclasses"}}},
		{"the class alone at v1 over v1beta2", map[string][]string{
			"v1": {"volumegroupsnapshotclasses"}, "v1beta2": groupsnapshot.Resources,
		}},
	} {
		snapshotter := snapshotRelease(t, "csi-snapshotter", tc.versions)
		controller := snapshotRelease(t, "snapshot-controller", tc.versions)
		if snapshotter != controller {
			t.Errorf("%s: csi-snapshotter %s and snapshot-controller %s disagree", tc.name, snapshotter, controller)
		}
	}
}

// The class left behind at v1 does not move either entry to v1's release.
func TestAGroupSnapshotVersionServingOnlyTheClassMovesNeitherEntry(t *testing.T) {
	versions := map[string][]string{"v1": {"volumegroupsnapshotclasses"}}
	for _, name := range []images.Name{"csi-snapshotter", "snapshot-controller"} {
		if got := snapshotRelease(t, name, versions); got != "v8.2.0" {
			t.Errorf("%s = %s, want the default v8.2.0", name, got)
		}
	}
}

// Every group snapshot alternative names the resources the driver's gate asks
// about, so the two never reach different versions.
func TestTheSnapshotAlternativesNameTheDriversResources(t *testing.T) {
	data, err := os.ReadFile(imagestest.BaseFile())
	if err != nil {
		t.Fatal(err)
	}
	l, err := images.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []images.Name{"csi-snapshotter", "snapshot-controller"} {
		for _, a := range l.Images[name].Alternatives {
			if !strings.HasPrefix(a.APIVersion, groupsnapshot.Group+"/") {
				continue
			}
			if !slices.Equal(slices.Sorted(slices.Values(a.Resources)), slices.Sorted(slices.Values(groupsnapshot.Resources))) {
				t.Errorf("%s at %s names %v, want %v", name, a.APIVersion, a.Resources, groupsnapshot.Resources)
			}
		}
	}
}
