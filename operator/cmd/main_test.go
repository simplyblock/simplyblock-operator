// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/simplyblock/atlas/inventory"
	"github.com/simplyblock/atlas/kube/served"

	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

type fakeServerGroupsGetter struct {
	groups []string
}

func (f fakeServerGroupsGetter) ServerGroups() (*metav1.APIGroupList, error) {
	list := &metav1.APIGroupList{Groups: make([]metav1.APIGroup, 0, len(f.groups))}
	for _, group := range f.groups {
		list.Groups = append(list.Groups, metav1.APIGroup{Name: group})
	}
	return list, nil
}

type fakeServerResourcesGetter struct {
	// groupVersion -> resource names served. A missing key means the server does
	// not serve that group/version at all (discovery returns NotFound).
	resources map[string][]string
}

func (f fakeServerResourcesGetter) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	names, ok := f.resources[gv]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: gv}, "")
	}
	list := &metav1.APIResourceList{GroupVersion: gv}
	for _, n := range names {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: n})
	}
	return list, nil
}

// Regression: 2026-10-01 — the operator crashed at startup on every cluster
// outside the hub. The TestFailover controller unconditionally watched OCM's
// ManifestWork (.Owns(&workv1.ManifestWork{})), but ManifestWork is served only
// on the hub — managed clusters serve the same group/version for
// AppliedManifestWork (the work-agent's local record) yet never serve
// ManifestWork. The controller's cache never syncs and the manager exits
// ("failed to wait for testfailover caches to sync ... *v1.ManifestWork"),
// taking every other controller (replication, storagecluster, …) down with it.
// Registration must be gated on the ManifestWork RESOURCE being served, not the
// work API group — a group-level check sees the group as served wherever
// AppliedManifestWork exists and so does not skip the controller (live 2026-10-01).
func TestServerHasManifestWork(t *testing.T) {
	tests := []struct {
		name      string
		resources map[string][]string
		want      bool
	}{
		{
			name:      "hub serves ManifestWork",
			resources: map[string][]string{ocmManifestWorks.GroupVersion().String(): {"manifestworks", "appliedmanifestworks"}},
			want:      true,
		},
		{
			name:      "managed cluster serves only AppliedManifestWork",
			resources: map[string][]string{ocmManifestWorks.GroupVersion().String(): {"appliedmanifestworks"}},
			want:      false,
		},
		{
			name:      "cluster without OCM at all",
			resources: map[string][]string{},
			want:      false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := served.ResourceServed(
				t.Context(), fakeServerResourcesGetter{resources: tc.resources}, ocmManifestWorks)
			if err != nil {
				t.Fatalf("ResourceServed returned error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("ResourceServed = %v, want %v", got, tc.want)
			}
		})
	}
}

// The TLS provider is accepted only where the cluster serves its API group.
func TestServerHasGroup(t *testing.T) {
	tests := []struct {
		name   string
		groups []string
		want   bool
	}{
		{name: "an OpenShift cluster", groups: []string{"apps", openShiftConfigAPIGroup}, want: true},
		{name: "any other cluster", groups: []string{"apps", certManagerAPIGroup}, want: false},
		{name: "a group that only starts the same", groups: []string{openShiftConfigAPIGroup + ".example"}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := served.GroupServed(t.Context(), fakeServerGroupsGetter{groups: tc.groups}, openShiftConfigAPIGroup)
			if err != nil {
				t.Fatalf("GroupServed returned error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("GroupServed = %v, want %v", got, tc.want)
			}
		})
	}
}

// discoveryServing is a discovery client whose server serves the given group
// versions.
func discoveryServing(groupVersions ...string) *fakediscovery.FakeDiscovery {
	fake := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	for _, gv := range groupVersions {
		fake.Resources = append(fake.Resources, &metav1.APIResourceList{GroupVersion: gv})
	}
	return fake
}

// The distribution is atlas-lib's conclusion from the API groups the server
// serves, so OpenShift is recognized by any of its own groups, and a
// distribution other than OpenShift is named rather than counted as just not
// being OpenShift.
func TestClusterDistribution(t *testing.T) {
	tests := []struct {
		name          string
		groupVersions []string
		want          inventory.Distribution
	}{
		{
			name:          "OpenShift by its config group",
			groupVersions: []string{"apps/v1", "config.openshift.io/v1"},
			want:          inventory.DistributionOpenShift,
		},
		{
			name:          "OpenShift by its security group alone",
			groupVersions: []string{"apps/v1", "security.openshift.io/v1"},
			want:          inventory.DistributionOpenShift,
		},
		{
			name:          "Talos",
			groupVersions: []string{"apps/v1", "talos.dev/v1alpha1"},
			want:          inventory.DistributionTalos,
		},
		{
			name:          "upstream Kubernetes",
			groupVersions: []string{"apps/v1", "cert-manager.io/v1"},
			want:          inventory.DistributionVanilla,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := clusterDistribution(t.Context(), discoveryServing(tc.groupVersions...), nil)
			if err != nil {
				t.Fatalf("clusterDistribution returned error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("clusterDistribution = %q, want %q", got, tc.want)
			}
		})
	}
}

// A server whose groups cannot be read is an error rather than upstream
// Kubernetes: guessing wrong gives OpenShift workloads security contexts it does
// not admit, or images it cannot pull.
func TestClusterDistributionFailsWhenTheGroupsCannotBeRead(t *testing.T) {
	fake := discoveryServing("config.openshift.io/v1")
	fake.PrependReactor("get", "group", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if _, err := clusterDistribution(t.Context(), fake, nil); err == nil {
		t.Fatal("clusterDistribution returned no error for a server whose groups could not be read")
	}
}

// The managed services leave no API group of their own, so their nodes say
// which one runs the cluster: an EKS cluster is told from its kubelet version.
func TestClusterDistributionReadsTheNodes(t *testing.T) {
	nodes := []corev1.Node{{Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{
		KubeletVersion: "v1.33.5-eks-113cf36",
	}}}}
	got, err := clusterDistribution(t.Context(), discoveryServing("apps/v1"),
		func(context.Context) ([]corev1.Node, error) { return nodes, nil })
	if err != nil {
		t.Fatal(err)
	}
	if got != inventory.DistributionEKS {
		t.Errorf("clusterDistribution = %q on an EKS node, want EKS", got)
	}

	// Nodes that cannot be read leave the API groups to decide.
	got, err = clusterDistribution(t.Context(), discoveryServing("config.openshift.io/v1"),
		func(context.Context) ([]corev1.Node, error) { return nil, errors.New("forbidden") })
	if err != nil || got != inventory.DistributionOpenShift {
		t.Errorf("clusterDistribution = %q, %v with unreadable nodes, want OpenShift from the groups", got, err)
	}
}

func TestValidateTLSConfiguration(t *testing.T) {
	tests := []struct {
		name        string
		tlsEnabled  bool
		tlsProvider string
		groups      []string
		wantErr     string
	}{
		{
			name:        "tls disabled skips validation",
			tlsEnabled:  false,
			tlsProvider: "vault",
		},
		{
			name:        "cert-manager provider accepts cert-manager api group",
			tlsEnabled:  true,
			tlsProvider: utils.TLSProviderCertManager,
			groups:      []string{certManagerAPIGroup},
		},
		{
			name:        "unsupported provider rejected",
			tlsEnabled:  true,
			tlsProvider: "vault",
			wantErr:     `unsupported SB_TLS_PROVIDER "vault"`,
		},
		{
			name:        "cert-manager provider requires cert-manager api group",
			tlsEnabled:  true,
			tlsProvider: utils.TLSProviderCertManager,
			groups:      []string{"some-other-group"},
			wantErr:     certManagerAPIGroup,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTLSConfiguration(
				t.Context(), fakeServerGroupsGetter{groups: tc.groups}, tc.tlsEnabled, tc.tlsProvider)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateTLSConfiguration returned error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
