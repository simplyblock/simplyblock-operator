// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the hand-over from cert-manager to the self-signed rotator, the
// two sources of the admission webhooks' serving certificate.

package webhook

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const retireNamespace = "simplyblock"

// webhookCertificate is the Certificate an operator in cert-manager mode
// created for its own webhook Service.
func webhookCertificate() *unstructured.Unstructured {
	cert := utils.BuildServiceServingCertificate(retireNamespace, utils.WebhookServiceName, utils.WebhookServerCertSecret)
	cert.SetUID("webhook-certificate-uid")
	return cert
}

// issuedSecret is the Secret cert-manager issued from it, owned by the
// Certificate when cert-manager runs with --enable-certificate-owner-ref.
func issuedSecret(ownedByCertificate bool) *corev1.Secret {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: retireNamespace, Name: utils.WebhookServerCertSecret},
		Data: map[string][]byte{
			"tls.crt": []byte(testCertData), "tls.key": []byte(testKeyData), "ca.crt": []byte(testCAData),
		},
	}
	if ownedByCertificate {
		s.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "cert-manager.io/v1", Kind: "Certificate",
			Name: utils.WebhookServiceName, UID: "webhook-certificate-uid",
		}}
	}
	return s
}

func certificateExists(t *testing.T, c client.Client) bool {
	t.Helper()
	cert := webhookCertificate()
	err := c.Get(context.Background(), client.ObjectKeyFromObject(cert), cert)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("reading the webhook Certificate: %v", err)
	}
	return err == nil
}

// Regression: #1161 — the chart picks the webhook certificate's source from
// whether the render sees cert-manager, so a render without
// `--api-versions cert-manager.io/v1` moves an operator that ran in
// cert-manager mode onto the self-signed rotator. The Certificate the
// cert-manager mode created stayed, and cert-manager and the rotator took turns
// rewriting webhook-server-cert, so the webhooks' CA bundle flapped.
func TestStartingSelfSignedRetiresTheCertManagerWebhookCertificate(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(webhookCertificate(), issuedSecret(false)).Build()

	if err := retireCertManagerCertificate(context.Background(), c, c, retireNamespace); err != nil {
		t.Fatalf("retireCertManagerCertificate: %v", err)
	}
	if certificateExists(t, c) {
		t.Error("the cert-manager Certificate for the webhook Service is still there, and keeps rewriting the rotator's Secret")
	}
}

// A Secret the Certificate owns is garbage-collected after it, possibly after
// the rotator found it, so it goes at once and the rotator starts from a Secret
// of its own.
func TestStartingSelfSignedRemovesTheSecretTheCertificateOwns(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(webhookCertificate(), issuedSecret(true)).Build()

	if err := retireCertManagerCertificate(context.Background(), c, c, retireNamespace); err != nil {
		t.Fatalf("retireCertManagerCertificate: %v", err)
	}
	s := &corev1.Secret{}
	err := c.Get(context.Background(), client.ObjectKey{Namespace: retireNamespace, Name: utils.WebhookServerCertSecret}, s)
	if !apierrors.IsNotFound(err) {
		t.Errorf("the Secret the Certificate owns is still there (err %v), and garbage collection takes it from the rotator", err)
	}
}

// A Secret nothing owns stays: the rotator replaces its content, and deleting
// it would only widen the window in which no serving certificate exists.
func TestStartingSelfSignedKeepsASecretTheCertificateDoesNotOwn(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(webhookCertificate(), issuedSecret(false)).Build()

	if err := retireCertManagerCertificate(context.Background(), c, c, retireNamespace); err != nil {
		t.Fatalf("retireCertManagerCertificate: %v", err)
	}
	s := &corev1.Secret{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: retireNamespace, Name: utils.WebhookServerCertSecret}, s); err != nil {
		t.Errorf("the unowned Secret was removed: %v", err)
	}
}

// A Certificate under the webhook Service's name that issues into another
// Secret is not the operator's and stays.
func TestStartingSelfSignedLeavesACertificateForAnotherSecret(t *testing.T) {
	cert := webhookCertificate()
	_ = unstructured.SetNestedField(cert.Object, "someone-elses-secret", "spec", "secretName")
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(cert).Build()

	if err := retireCertManagerCertificate(context.Background(), c, c, retireNamespace); err != nil {
		t.Fatalf("retireCertManagerCertificate: %v", err)
	}
	if !certificateExists(t, c) {
		t.Error("a Certificate issuing into another Secret was removed")
	}
}

// Without a Certificate there is nothing to do, and no error.
func TestStartingSelfSignedWithoutACertificateIsANoOp(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()

	if err := retireCertManagerCertificate(context.Background(), c, c, retireNamespace); err != nil {
		t.Fatalf("retireCertManagerCertificate: %v", err)
	}
}
