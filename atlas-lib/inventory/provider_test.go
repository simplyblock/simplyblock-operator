// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which cloud provider the detection concludes from the nodes' providerIDs.
// Scenarios L-07 to L-09 of test-plan-controlplane-storage.md.

package inventory

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func providerID(id string) func(*corev1.Node) {
	return func(n *corev1.Node) { n.Spec.ProviderID = id }
}

func TestDetectEnvironmentReadsTheProviderFromTheProviderID(t *testing.T) { // L-07
	for _, tc := range []struct {
		id   string
		want Provider
	}{
		{"aws:///eu-central-1a/i-0123456789abcdef0", ProviderAWS},
		{"gce://my-project/europe-west3-a/gke-pool-1-abcd", ProviderGCE},
		{"azure:///subscriptions/0000/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/vm-0", ProviderAzure},
		{"oci://ocid1.instance.oc1.eu-frankfurt-1.abcd", ProviderOCI},
	} {
		env := DetectEnvironment(nil, []corev1.Node{node("a", providerID(tc.id)), node("b", providerID(tc.id))})
		if env.Provider != tc.want {
			t.Errorf("%s: Provider = %q, want %q", tc.id, env.Provider, tc.want)
		}
	}
}

func TestDetectEnvironmentHasNoProviderWithoutAKnownProviderID(t *testing.T) { // L-08
	for name, nodes := range map[string][]corev1.Node{
		"no providerID":   {node("a"), node("b")},
		"unknown prefix":  {node("a", providerID("kind://docker/kind/kind-worker"))},
		"no nodes at all": nil,
		"an empty string": {node("a", providerID(""))},
	} {
		if got := DetectEnvironment(nil, nodes).Provider; got != ProviderNone {
			t.Errorf("%s: Provider = %q, want none", name, got)
		}
	}
}

func TestDetectEnvironmentNeedsEveryNodeToNameTheSameProvider(t *testing.T) { // L-09
	mixed := []corev1.Node{node("a", providerID("aws:///x/i-1")), node("b", providerID("gce://p/z/n"))}
	if got := DetectEnvironment(nil, mixed).Provider; got != ProviderNone {
		t.Errorf("mixed providers: Provider = %q, want none", got)
	}
	// A node without a providerID, such as one joined by hand, says nothing
	// against the others.
	partial := []corev1.Node{node("a", providerID("aws:///x/i-1")), node("b")}
	if got := DetectEnvironment(nil, partial).Provider; got != ProviderAWS {
		t.Errorf("one node without a providerID: Provider = %q, want aws", got)
	}
	// An unknown prefix beside a known one is a cluster this cannot vouch for.
	unknown := []corev1.Node{node("a", providerID("aws:///x/i-1")), node("b", providerID("kind://d/k/w"))}
	if got := DetectEnvironment(nil, unknown).Provider; got != ProviderNone {
		t.Errorf("a known and an unknown prefix: Provider = %q, want none", got)
	}
}
