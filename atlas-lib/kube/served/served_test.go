// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The uncached questions against the fake discovery client and a static
// RESTMapper (test plan U-58 to U-73).

package served

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
)

// newDiscovery serves the given group versions, each with the resources named.
func newDiscovery(resources map[string][]string) *fakediscovery.FakeDiscovery {
	d := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	for gv, names := range resources {
		list := &metav1.APIResourceList{GroupVersion: gv}
		for _, n := range names {
			list.APIResources = append(list.APIResources, metav1.APIResource{Name: n})
		}
		d.Resources = append(d.Resources, list)
	}
	return d
}

// failing makes every discovery call of d fail with err.
func failing(d *fakediscovery.FakeDiscovery, err error) *fakediscovery.FakeDiscovery {
	d.PrependReactor("*", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, err
	})
	return d
}

// failingFor makes the discovery call for one group version fail with err, and
// leaves every other call to the fake's own answer.
type failingFor struct {
	*fakediscovery.FakeDiscovery
	groupVersion string
	err          error
}

func (f failingFor) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	if gv == f.groupVersion {
		_, _ = f.Invokes(clienttesting.ActionImpl{Verb: "get"}, nil)
		return nil, f.err
	}
	return f.FakeDiscovery.ServerResourcesForGroupVersion(gv)
}

func unavailable() error {
	return apierrors.NewGenericServerResponse(http.StatusServiceUnavailable, "get", schema.GroupResource{}, "", "", 0, false)
}

func TestGroupsAndGroupServed(t *testing.T) { // U-58
	d := newDiscovery(map[string][]string{"apps/v1": {"deployments"}, "config.openshift.io/v1": {"clusterversions"}})

	groups, err := Groups(t.Context(), d)
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if !slices.Contains(groups, "apps") || !slices.Contains(groups, "config.openshift.io") {
		t.Errorf("Groups = %v, want apps and config.openshift.io", groups)
	}

	for group, want := range map[string]bool{"config.openshift.io": true, "cert-manager.io": false, "config.openshift.io.example": false} {
		got, err := GroupServed(t.Context(), d, group)
		if err != nil {
			t.Fatalf("GroupServed(%s): %v", group, err)
		}
		if got != want {
			t.Errorf("GroupServed(%s) = %v, want %v", group, got, want)
		}
	}
}

func TestGroupServedReturnsTheDiscoveryError(t *testing.T) { // U-59
	d := failing(newDiscovery(nil), errors.New("connection refused"))
	if served, err := GroupServed(t.Context(), d, "apps"); err == nil || served {
		t.Errorf("GroupServed = %v, %v; want an error from an unreachable server", served, err)
	}
}

func TestGroupVersionServed(t *testing.T) { // U-60
	d := newDiscovery(map[string][]string{"snapshot.storage.k8s.io/v1": {"volumesnapshots"}})

	got, err := GroupVersionServed(t.Context(), d, schema.GroupVersion{Group: "snapshot.storage.k8s.io", Version: "v1"})
	if err != nil || !got {
		t.Errorf("served group version: %v, %v; want true", got, err)
	}
	got, err = GroupVersionServed(t.Context(), d, schema.GroupVersion{Group: "groupsnapshot.storage.k8s.io", Version: "v1"})
	if err != nil || got {
		t.Errorf("absent group version: %v, %v; want false without an error", got, err)
	}
}

func TestGroupVersionServedReturnsAnErrorOtherThanNotFound(t *testing.T) { // U-61
	gv := schema.GroupVersion{Group: "snapshot.storage.k8s.io", Version: "v1"}
	d := failingFor{FakeDiscovery: newDiscovery(nil), groupVersion: gv.String(), err: unavailable()}

	got, err := GroupVersionServed(t.Context(), d, gv)
	if err == nil || got {
		t.Fatalf("GroupVersionServed = %v, %v; want an error", got, err)
	}
	if !strings.Contains(err.Error(), gv.String()) {
		t.Errorf("error %q does not name the group version", err)
	}
	if !apierrors.IsServiceUnavailable(err) {
		t.Errorf("error %q does not wrap the 503", err)
	}
}

func TestResourceServed(t *testing.T) { // U-62, U-63, U-64
	work := schema.GroupVersionResource{Group: "work.open-cluster-management.io", Version: "v1", Resource: "manifestworks"}
	for _, tc := range []struct {
		name      string
		resources map[string][]string
		want      bool
	}{
		{name: "U-62 the hub lists manifestworks", resources: map[string][]string{work.GroupVersion().String(): {"manifestworks", "appliedmanifestworks"}}, want: true},
		{name: "U-63 a managed cluster lists only appliedmanifestworks", resources: map[string][]string{work.GroupVersion().String(): {"appliedmanifestworks"}}},
		{name: "U-64 the group version is not served", resources: map[string][]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResourceServed(t.Context(), newDiscovery(tc.resources), work)
			if err != nil {
				t.Fatalf("ResourceServed: %v", err)
			}
			if got != tc.want {
				t.Errorf("ResourceServed = %v, want %v", got, tc.want)
			}
		})
	}
}

var groupSnapshotVersions = []string{"v1", "v1beta2", "v1beta1"}

const groupSnapshotGroup = "groupsnapshot.storage.k8s.io"

func TestNewestVersion(t *testing.T) { // U-65
	d := newDiscovery(map[string][]string{groupSnapshotGroup + "/v1beta2": nil, groupSnapshotGroup + "/v1": nil})
	got, err := NewestVersion(t.Context(), d, groupSnapshotGroup, groupSnapshotVersions...)
	if err != nil || got != "v1" {
		t.Errorf("NewestVersion = %q, %v; want v1", got, err)
	}
}

func TestNewestVersionServingNone(t *testing.T) { // U-66
	got, err := NewestVersion(t.Context(), newDiscovery(nil), groupSnapshotGroup, groupSnapshotVersions...)
	if err != nil || got != "" {
		t.Errorf("NewestVersion = %q, %v; want the empty string without an error", got, err)
	}
}

func TestNewestVersionStopsAtTheFirstError(t *testing.T) { // U-67
	d := failingFor{
		FakeDiscovery: newDiscovery(map[string][]string{groupSnapshotGroup + "/v1beta2": nil}),
		groupVersion:  groupSnapshotGroup + "/v1",
		err:           unavailable(),
	}
	got, err := NewestVersion(t.Context(), d, groupSnapshotGroup, groupSnapshotVersions...)
	if err == nil {
		t.Fatalf("NewestVersion = %q; want the error of v1 rather than an older served version", got)
	}
}

func TestNewestVersionWithNoVersions(t *testing.T) { // U-68
	d := newDiscovery(nil)
	got, err := NewestVersion(t.Context(), d, groupSnapshotGroup)
	if err != nil || got != "" {
		t.Errorf("NewestVersion = %q, %v; want the empty string", got, err)
	}
	if n := len(d.Actions()); n != 0 {
		t.Errorf("discovery called %d times, want none", n)
	}
}

func staticMapper() meta.RESTMapper {
	m := meta.NewDefaultRESTMapper(nil)
	m.Add(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "Prometheus"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: groupSnapshotGroup, Version: "v1beta2", Kind: "VolumeGroupSnapshotClass"}, meta.RESTScopeRoot)
	return m
}

func TestKindServed(t *testing.T) { // U-69
	m := staticMapper()
	got, err := KindServed(m, schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "Prometheus"})
	if err != nil || !got {
		t.Errorf("served kind: %v, %v; want true", got, err)
	}
	got, err = KindServed(m, schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1alpha1", Kind: "ScrapeConfig"})
	if err != nil || got {
		t.Errorf("unmapped kind: %v, %v; want false without an error", got, err)
	}
}

// brokenMapper fails every lookup with an error that is not a NoMatch.
type brokenMapper struct{ meta.RESTMapper }

func (brokenMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, errors.New("discovery is unavailable")
}

func TestKindServedReturnsAMapperError(t *testing.T) { // U-70
	got, err := KindServed(brokenMapper{}, schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "Prometheus"})
	if err == nil || got {
		t.Errorf("KindServed = %v, %v; want the mapper's error", got, err)
	}
}

func TestKindMapping(t *testing.T) { // U-71
	mapping, err := KindMapping(staticMapper(), schema.GroupKind{Group: groupSnapshotGroup, Kind: "VolumeGroupSnapshotClass"}, groupSnapshotVersions...)
	if err != nil || mapping == nil {
		t.Fatalf("KindMapping = %v, %v; want a mapping", mapping, err)
	}
	if mapping.GroupVersionKind.Version != "v1beta2" {
		t.Errorf("version = %s, want v1beta2", mapping.GroupVersionKind.Version)
	}
	if mapping.Scope.Name() != meta.RESTScopeNameRoot {
		t.Errorf("scope = %s, want root", mapping.Scope.Name())
	}
}

func TestKindMappingServingNone(t *testing.T) { // U-72
	mapping, err := KindMapping(staticMapper(), schema.GroupKind{Group: groupSnapshotGroup, Kind: "VolumeGroupSnapshot"}, groupSnapshotVersions...)
	if err != nil || mapping != nil {
		t.Errorf("KindMapping = %v, %v; want nil without an error", mapping, err)
	}
}

func TestACanceledContextIsReturnedWithoutACall(t *testing.T) { // U-73
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d := newDiscovery(map[string][]string{"apps/v1": {"deployments"}})
	gv := schema.GroupVersion{Group: "apps", Version: "v1"}

	calls := map[string]func() error{
		"Groups":             func() error { _, err := Groups(ctx, d); return err },
		"GroupServed":        func() error { _, err := GroupServed(ctx, d, "apps"); return err },
		"GroupVersionServed": func() error { _, err := GroupVersionServed(ctx, d, gv); return err },
		"ResourceServed":     func() error { _, err := ResourceServed(ctx, d, gv.WithResource("deployments")); return err },
		"NewestVersion":      func() error { _, err := NewestVersion(ctx, d, "apps", "v1"); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s returned %v, want context.Canceled", name, err)
		}
	}
	if n := len(d.Actions()); n != 0 {
		t.Errorf("discovery called %d times under a canceled context, want none", n)
	}
}
