// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for certReadiness: the self-signed webhook certificate is reported ready
// within a poll interval of being mounted and trusted, not when cert-controller's
// backoff next happens to look.

package webhook

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// readinessWait bounds how long a test waits for the ready channel. It is far
// above the poll interval the tests use and far below cert-controller's backoff
// after its first minute, whose next look can come four minutes later.
const readinessWait = 2 * time.Second

func newReadiness(t *testing.T, objs ...client.Object) (*certReadiness, chan struct{}) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
	rotatorReady := make(chan struct{})
	return &certReadiness{
		reader:       c,
		namespace:    "simplyblock-operator-system",
		certDir:      t.TempDir(),
		interval:     10 * time.Millisecond,
		rotatorReady: rotatorReady,
		ready:        make(chan struct{}),
	}, rotatorReady
}

// trustedConfigs are both webhook configurations with caBundle already injected.
func trustedConfigs(ca string) []client.Object {
	m := webhookConfig()
	m.Webhooks[0].ClientConfig.CABundle = []byte(ca)
	v := validatingWebhookConfig()
	v.Webhooks[0].ClientConfig.CABundle = []byte(ca)
	return []client.Object{m, v}
}

func mountCert(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, tlsCertFileName), []byte(testCertData), 0o600); err != nil {
		t.Fatalf("writing the mounted certificate: %v", err)
	}
}

func start(t *testing.T, r *certReadiness) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = r.Start(ctx) }()
}

func isClosed(ch <-chan struct{}, within time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(within):
		return false
	}
}

// The certificate the kubelet mounts a while after start, with the CA already
// trusted, makes the webhook ready on the next poll, although cert-controller
// itself never reports it.
func TestTheWebhookIsReadyOnceTheCertificateIsMountedAndTrusted(t *testing.T) {
	objs := append(trustedConfigs(testCAData), servingSecret(testCAData, testCertData, testKeyData))
	r, _ := newReadiness(t, objs...)
	start(t, r)

	if isClosed(r.ready, 50*time.Millisecond) {
		t.Fatal("ready before the certificate was mounted")
	}
	mountCert(t, r.certDir)
	if !isClosed(r.ready, readinessWait) {
		t.Fatalf("not ready %s after the certificate was mounted and the CA trusted", readinessWait)
	}
}

// A mounted certificate whose CA no webhook carries yet is not ready: the API
// server would refuse the serving certificate.
func TestAMountedCertificateIsNotReadyUntilEveryWebhookTrustsTheCA(t *testing.T) {
	objs := append(trustedConfigs(""), servingSecret(testCAData, testCertData, testKeyData))
	r, _ := newReadiness(t, objs...)
	mountCert(t, r.certDir)
	start(t, r)

	if isClosed(r.ready, 200*time.Millisecond) {
		t.Fatal("ready while no webhook carries the CA")
	}
}

// A CA that only one of the two configurations carries is not enough: both are
// served by the same server with the same certificate.
func TestOneTrustingConfigurationIsNotEnough(t *testing.T) {
	m := webhookConfig()
	m.Webhooks[0].ClientConfig.CABundle = []byte(testCAData)
	r, _ := newReadiness(t, m, validatingWebhookConfig(), servingSecret(testCAData, testCertData, testKeyData))
	mountCert(t, r.certDir)
	start(t, r)

	if isClosed(r.ready, 200*time.Millisecond) {
		t.Fatal("ready while the validating configuration does not carry the CA")
	}
}

// A secret the rotator has not filled yet (it is pre-created empty) is not ready,
// whatever the configurations carry.
func TestAnEmptySecretIsNotReady(t *testing.T) {
	empty := servingSecret("", "", "")
	empty.Data = nil
	objs := append(trustedConfigs(""), empty)
	r, _ := newReadiness(t, objs...)
	mountCert(t, r.certDir)
	start(t, r)

	if isClosed(r.ready, 200*time.Millisecond) {
		t.Fatal("ready while the secret carries no CA")
	}
}

// cert-controller reporting ready first is still honored.
func TestTheRotatorReportingReadyIsEnough(t *testing.T) {
	r, rotatorReady := newReadiness(t)
	start(t, r)
	close(rotatorReady)

	if !isClosed(r.ready, readinessWait) {
		t.Fatal("not ready after cert-controller reported ready")
	}
}
