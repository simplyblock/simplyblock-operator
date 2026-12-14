// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"fmt"

	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// RBAC needed to provision the webhook serving certificate at runtime.
//
// Self-signed mode (cert-controller): manage the webhook-server-cert Secret and
// inject the CA bundle into the MutatingWebhookConfiguration.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingwebhookconfigurations,verbs=get;list;watch;update;patch
//
// cert-manager mode: create a Certificate whose Secret cert-manager fills in.
// (Also declared on the StorageNodeSet reconciler for storage-node TLS.)
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete

// SetupWebhookCertificate provisions the mutating-webhook serving certificate at
// runtime and returns a channel that is closed once the certificate is present on
// disk (utils.WebhookCertDir) and the CA bundle has been injected into the webhook
// configuration. Callers must defer registering webhook handlers until the channel
// is closed, so controller-runtime's webhook server only starts its certwatcher
// after the cert files exist (certwatcher.New fails on a missing file).
//
// The source of the certificate is selected by SB_TLS_PROVIDER (via tlsProvider):
//   - cert-manager: the operator creates a cert-manager Certificate and consumes
//     the Secret it issues (see certManagerProvisioner).
//   - unset (the default): a self-signed cert is generated and rotated by
//     open-policy-agent/cert-controller, so the raw install.yaml/OLM bundle can
//     start without cert-manager installed.
func SetupWebhookCertificate(mgr ctrl.Manager, namespace, tlsProvider string) (chan struct{}, error) {
	ready := make(chan struct{})

	// Both configurations are served by the same webhook server (same DNS name),
	// so they share one serving certificate and CA — only the CA-bundle injection
	// targets differ. The converting CRDs are not here: conversion runs as its own
	// Deployment with its own certificate (design-api-upgrade.md §6.1), and this
	// operator neither serves it nor injects its trust.
	webhooks := []rotator.WebhookInfo{
		{Name: utils.WebhookConfigurationName, Type: rotator.Mutating},
		{Name: utils.WebhookValidatingConfigurationName, Type: rotator.Validating},
	}
	dnsName := fmt.Sprintf("%s.%s.svc", utils.WebhookServiceName, namespace)

	if utils.IsCertManagerTLSProvider(tlsProvider) {
		if err := mgr.Add(&certManagerProvisioner{
			client:    mgr.GetClient(),
			apiReader: mgr.GetAPIReader(),
			namespace: namespace,
			dnsName:   dnsName,
			certDir:   utils.WebhookCertDir,
			ready:     ready,
		}); err != nil {
			return nil, fmt.Errorf("add cert-manager webhook provisioner: %w", err)
		}
		return ready, nil
	}

	// The Cert-Controller Rotator requires an empty secret to exist
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      utils.WebhookServerCertSecret,
		},
	}
	if err := mgr.GetClient().Create(context.Background(), sec); err != nil &&
		!apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("pre-create webhook cert secret: %w", err)
	}

	// The rotator signals its own channel. certReadiness closes ready, on that
	// signal or sooner (see certReadiness for why sooner matters).
	rotatorReady := make(chan struct{})
	if err := rotator.AddRotator(mgr, &rotator.CertRotator{
		SecretKey:              types.NamespacedName{Namespace: namespace, Name: utils.WebhookServerCertSecret},
		CertDir:                utils.WebhookCertDir,
		CAName:                 "simplyblock-operator-webhook-ca",
		CAOrganization:         "simplyblock.io",
		DNSName:                dnsName,
		ExtraDNSNames:          []string{dnsName + "." + utils.ClusterDNSDomain()},
		IsReady:                rotatorReady,
		Webhooks:               webhooks,
		RestartOnSecretRefresh: false,
		RequireLeaderElection:  true,
	}); err != nil {
		return nil, fmt.Errorf("add webhook cert rotator: %w", err)
	}
	if err := mgr.Add(&certReadiness{
		reader:       mgr.GetAPIReader(),
		namespace:    namespace,
		certDir:      utils.WebhookCertDir,
		interval:     certReadinessInterval,
		rotatorReady: rotatorReady,
		ready:        ready,
	}); err != nil {
		return nil, fmt.Errorf("add webhook cert readiness: %w", err)
	}
	return ready, nil
}
