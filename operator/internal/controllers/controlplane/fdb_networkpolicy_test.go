// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the NetworkPolicy that confines the database to its namespace.

package controlplane

import (
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
)

// The FoundationDB pods accept connections only from pods in the control
// plane's namespace. The cluster ID is the only thing FoundationDB checks a
// client for, and it sits in a ConfigMap, so without the policy any pod in the
// Kubernetes cluster that learns it can read and write the database.
func TestOnlyTheControlPlaneNamespaceReachesTheDatabase(t *testing.T) {
	cp := localControlPlane()
	objects := foundationDBObjects(cp, fdbSpread{})

	var policy *networkingv1.NetworkPolicy
	policyAt, clusterAt := -1, -1
	for i, obj := range objects {
		if p, ok := obj.(*networkingv1.NetworkPolicy); ok {
			policy, policyAt = p, i
		}
		if obj.GetName() == ComponentFDBCluster && obj.GetObjectKind().GroupVersionKind() == fdbClusterGVK {
			clusterAt = i
		}
	}
	if policy == nil {
		t.Fatal("no NetworkPolicy among the FoundationDB objects: every namespace reaches the database")
	}
	if policyAt > clusterAt {
		t.Errorf("the NetworkPolicy is applied after the FoundationDBCluster, so the first " +
			"database pods start reachable from every namespace")
	}

	if policy.Namespace != cp.Namespace {
		t.Errorf("namespace = %q, want %q", policy.Namespace, cp.Namespace)
	}
	if got := policy.Spec.PodSelector.MatchLabels[fdbClusterNameLabel]; got != ComponentFDBCluster {
		t.Errorf("pod selector %s = %q, want %q: the policy selects no database pod",
			fdbClusterNameLabel, got, ComponentFDBCluster)
	}
	if len(policy.Spec.PolicyTypes) != 1 || policy.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
		t.Errorf("policy types = %v, want [Ingress]: egress stays open", policy.Spec.PolicyTypes)
	}

	if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].From) != 1 {
		t.Fatalf("ingress = %+v, want one rule with one peer", policy.Spec.Ingress)
	}
	rule := policy.Spec.Ingress[0]
	if len(rule.Ports) != 0 {
		t.Errorf("ports = %v, want none: every port of a database pod is for its peers and clients",
			rule.Ports)
	}
	peer := rule.From[0]
	if peer.PodSelector == nil || len(peer.PodSelector.MatchLabels) != 0 ||
		len(peer.PodSelector.MatchExpressions) != 0 {
		t.Errorf("peer pod selector = %+v, want empty: every pod of the namespace is a client",
			peer.PodSelector)
	}
	if peer.NamespaceSelector != nil || peer.IPBlock != nil {
		t.Errorf("peer = %+v, want a pod selector alone, which is confined to the policy's namespace",
			peer)
	}
}
