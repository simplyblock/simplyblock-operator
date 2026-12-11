// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that the plugins' client certificates do not request key
// encipherment, which ML-DSA keys reject (RFC 9881).

package driver

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestClientCertificatesDoNotRequestKeyEncipherment(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.TLS = simplyblockv1alpha2.DriverTLS{EnableTLS: ptr.To(true), EnableMutualTLS: ptr.To(true)}

	certs := clientCertificates(d)
	if len(certs) == 0 {
		t.Fatal("mutual TLS issues no client Certificate")
	}
	for _, obj := range certs {
		u := obj.(*unstructured.Unstructured)
		usages, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "usages")
		if slices.Contains(usages, "key encipherment") {
			t.Errorf("Certificate %s requests key encipherment: %v", u.GetName(), usages)
		}
	}
}
