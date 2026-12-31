// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that the Certificates the control-plane reconciler issues outside the
// shared serving builder, the FoundationDB peer and the Prometheus client,
// request ML-DSA keys.

package controlplane

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestControlPlaneCertificatesRequestMLDSAKeys(t *testing.T) {
	peers := fdbPeerCertificate(aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{}))
	if len(peers) != 1 {
		t.Fatalf("%d peer certificates issued", len(peers))
	}
	for _, cert := range []*unstructured.Unstructured{
		peers[0].(*unstructured.Unstructured),
		prometheusClientCertificateObject("simplyblock"),
	} {
		algorithm, _, _ := unstructured.NestedString(cert.Object, "spec", "privateKey", "algorithm")
		if algorithm != "MLDSA" {
			t.Errorf("Certificate %s privateKey.algorithm = %q, want MLDSA", cert.GetName(), algorithm)
		}
	}
}
