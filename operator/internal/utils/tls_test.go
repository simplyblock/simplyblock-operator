// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the TLS provider helpers in tls.go: how a provider string from the
// chart or from a CR is recognized, whatever its spelling.

package utils

import "testing"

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
