// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The cloud a cluster's nodes run in, read from the providerID each cloud's
// node controller writes. It sits beside the distribution because the two are
// independent: OpenShift runs on AWS, Google Cloud, Azure, and bare metal, and
// what storage a cluster has comes from the pair.

package inventory

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// Provider is the cloud a cluster's nodes run in. The values are the
// providerID schemes the clouds' node controllers write, without the
// scheme separator.
type Provider string

const (
	// ProviderNone is a cluster whose nodes name no known cloud, or name
	// more than one.
	ProviderNone Provider = ""

	// ProviderAWS, ProviderGCE, ProviderAzure, and ProviderOCI are Amazon Web
	// Services, Google Cloud, Microsoft Azure, and Oracle Cloud.
	ProviderAWS   Provider = "aws"
	ProviderGCE   Provider = "gce"
	ProviderAzure Provider = "azure"
	ProviderOCI   Provider = "oci"
)

// knownProviders are the schemes this recognizes.
var knownProviders = map[string]Provider{
	string(ProviderAWS):   ProviderAWS,
	string(ProviderGCE):   ProviderGCE,
	string(ProviderAzure): ProviderAzure,
	string(ProviderOCI):   ProviderOCI,
}

// providerOf concludes the provider from the nodes' spec.providerID. A node
// without one, such as a node joined by hand, says nothing either way. Every
// node that does carry one has to name the same known cloud: a cluster mixing
// clouds, or carrying a scheme this does not know, has no provider, because a
// caller choosing storage by provider would choose for nodes it cannot serve.
func providerOf(nodes []corev1.Node) Provider {
	found := ProviderNone
	for _, n := range nodes {
		id := n.Spec.ProviderID
		if id == "" {
			continue
		}
		scheme, _, ok := strings.Cut(id, "://")
		provider, known := knownProviders[scheme]
		if !ok || !known {
			return ProviderNone
		}
		if found != ProviderNone && found != provider {
			return ProviderNone
		}
		found = provider
	}
	return found
}
