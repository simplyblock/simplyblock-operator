// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that no Certificate the control plane issues requests key
// encipherment. Nothing negotiates RSA key transport, and ML-DSA keys reject
// the usage (RFC 9881), so requesting it blocks the move to post-quantum keys.

package controlplane

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestNoControlPlaneCertificateRequestsKeyEncipherment(t *testing.T) {
	cp := aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})
	objects := slices.Concat(
		managementAPIObjects(cp),
		foundationDBObjects(cp, fdbSpread{}),
		servingCertificateObjects(cp),
	)

	seen := 0
	for _, obj := range objects {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok || u.GetKind() != certificateKind {
			continue
		}
		seen++
		usages, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "usages")
		if slices.Contains(usages, "key encipherment") {
			t.Errorf("Certificate %s requests key encipherment: %v", u.GetName(), usages)
		}
	}
	if seen == 0 {
		t.Fatal("the install issues no Certificate")
	}
}
