// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	TLSProviderCertManager       = "cert-manager"
	CertManagerClusterIssuerName = "simplyblock-certificate-authority-issuer"
)

// NormalizeTLSProvider is the provider in the spelling sbcli's settings accept,
// which is lowercase: the chart passes it that way.
func NormalizeTLSProvider(provider string) string {
	return strings.ToLower(provider)
}

// TLSProviderSupported is whether an explicitly set SB_TLS_PROVIDER is one this
// operator understands. The only issuer for application TLS is cert-manager;
// an unset value takes the self-signed webhook-bootstrap path instead of
// naming a provider of its own, so it is never passed here.
func TLSProviderSupported(provider string) bool {
	return NormalizeTLSProvider(provider) == TLSProviderCertManager
}

func IsCertManagerTLSProvider(provider string) bool {
	return NormalizeTLSProvider(provider) == TLSProviderCertManager
}

func BuildServiceServingCertificate(namespace, serviceName, secretName string) *unstructured.Unstructured {
	names := ServiceCertificateNames(serviceName, namespace)
	dnsNames := make([]any, len(names))
	for i, name := range names {
		dnsNames[i] = name
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "cert-manager.io/v1",
			"kind":       "Certificate",
			"metadata": map[string]any{
				"name":      serviceName,
				"namespace": namespace,
			},
			"spec": map[string]any{
				"commonName": serviceName,
				"secretName": secretName,
				"issuerRef": map[string]any{
					"kind": "ClusterIssuer",
					"name": CertManagerClusterIssuerName,
				},
				"dnsNames": dnsNames,
				// Stated, because cert-manager's default adds key encipherment.
				"usages": []any{"digital signature"},
			},
		},
	}
}
