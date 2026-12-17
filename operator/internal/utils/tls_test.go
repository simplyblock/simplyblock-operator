// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the TLS helpers in tls.go: how a provider string from the chart or
// from a CR is recognized, whatever its spelling, and the usages a Service's
// serving Certificate requests.

package utils

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// cert-manager is the only issuer, so a provider is recognized exactly when it
// is cert-manager, whatever its case.
func TestTLSProviderIsRecognizedInAnyCase(t *testing.T) {
	for _, provider := range []string{"cert-manager", "Cert-Manager"} {
		if !TLSProviderSupported(provider) {
			t.Errorf("TLSProviderSupported(%q) = false", provider)
		}
		if !IsCertManagerTLSProvider(provider) {
			t.Errorf("IsCertManagerTLSProvider(%q) = false", provider)
		}
		if got := NormalizeTLSProvider(provider); got != TLSProviderCertManager {
			t.Errorf("NormalizeTLSProvider(%q) = %q, want %q", provider, got, TLSProviderCertManager)
		}
	}
	for _, provider := range []string{"vault", "openshift"} {
		if TLSProviderSupported(provider) {
			t.Errorf("TLSProviderSupported(%q) = true", provider)
		}
	}
}

// A serving Certificate states its usages: left unset, cert-manager requests
// key encipherment, which nothing negotiates and ML-DSA keys reject (RFC 9881).
func TestServingCertificateRequestsNoKeyEncipherment(t *testing.T) {
	cert := BuildServiceServingCertificate("simplyblock", "svc", "svc-tls")
	usages, found, _ := unstructured.NestedStringSlice(cert.Object, "spec", "usages")
	if !found {
		t.Fatal("usages unset, so cert-manager defaults to key encipherment")
	}
	if slices.Contains(usages, "key encipherment") {
		t.Errorf("usages = %v, want no key encipherment", usages)
	}
}

// A serving Certificate requests an ML-DSA-65 key, so its chain is signed with
// a post-quantum algorithm.
func TestServingCertificateRequestsAnMLDSAKey(t *testing.T) {
	cert := BuildServiceServingCertificate("simplyblock", "svc", "svc-tls")
	algorithm, _, _ := unstructured.NestedString(cert.Object, "spec", "privateKey", "algorithm")
	size, _, _ := unstructured.NestedInt64(cert.Object, "spec", "privateKey", "size")
	if algorithm != "MLDSA" || size != 65 {
		t.Errorf("privateKey = %s/%d, want MLDSA/65", algorithm, size)
	}
}

// Every caller gets a map of its own: the unstructured objects that embed it
// are mutated after they are built.
func TestCertificatePrivateKeyIsNotShared(t *testing.T) {
	CertificatePrivateKey()["algorithm"] = "RSA"
	if got := CertificatePrivateKey()["algorithm"]; got != "MLDSA" {
		t.Errorf("algorithm = %v after a caller edited its copy, want MLDSA", got)
	}
}
