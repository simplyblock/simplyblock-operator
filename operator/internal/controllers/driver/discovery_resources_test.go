// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which group snapshot version the driver reads as served: the newest at which
// every group snapshot resource is served, the same answer the image list's
// csi-snapshotter and snapshot-controller entries reach.

package driver

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"

	"github.com/simplyblock/atlas/kube/served"
)

// resourceDiscovery serves, per group version, the resources given.
type resourceDiscovery struct {
	discovery.DiscoveryInterface
	resources map[string][]string
}

func (r *resourceDiscovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	names, ok := r.resources[gv]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, gv)
	}
	list := &metav1.APIResourceList{GroupVersion: gv}
	for _, n := range names {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: n})
	}
	return list, nil
}

func groupSnapshotVersion(t *testing.T, resources map[string][]string) string {
	t.Helper()
	api := &DiscoveredSnapshotAPI{Served: &served.Cache{Discovery: &resourceDiscovery{resources: resources}}}
	v, err := api.GroupSnapshotAPIVersion(t.Context())
	if err != nil {
		t.Fatalf("GroupSnapshotAPIVersion: %v", err)
	}
	return v
}

var allGroupSnapshotResources = []string{"volumegroupsnapshots", "volumegroupsnapshotcontents", "volumegroupsnapshotclasses"}

func TestAVersionServingEveryGroupSnapshotResourceIsTheVersion(t *testing.T) {
	if v := groupSnapshotVersion(t, map[string][]string{
		"groupsnapshot.storage.k8s.io/v1": allGroupSnapshotResources,
	}); v != "v1" {
		t.Errorf("version = %q, want v1", v)
	}
}

// Regression: the Talos lab kept volumegroupsnapshotclasses alone at v1 from an
// earlier release, and v1 was read as served.
func TestAVersionServingOnlyTheClassIsNotServed(t *testing.T) {
	if v := groupSnapshotVersion(t, map[string][]string{
		"groupsnapshot.storage.k8s.io/v1": {"volumegroupsnapshotclasses"},
	}); v != "" {
		t.Errorf("version = %q, want none", v)
	}
	if v := groupSnapshotVersion(t, map[string][]string{
		"groupsnapshot.storage.k8s.io/v1":      {"volumegroupsnapshotclasses"},
		"groupsnapshot.storage.k8s.io/v1beta2": allGroupSnapshotResources,
	}); v != "v1beta2" {
		t.Errorf("version = %q, want the complete v1beta2", v)
	}
}
