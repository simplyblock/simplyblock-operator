// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// certReadiness reports the self-signed webhook certificate ready as soon as it
// is usable, rather than when cert-controller next looks. It lives beside
// cert.go, which wires it to the rotator, because it answers the same question
// the rotator's IsReady answers, on a schedule this package chooses.

package webhook

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// certReadinessInterval is how often the pod looks. One second is what a
// readiness probe and the webhook gate already poll at.
const certReadinessInterval = time.Second

// certReadiness closes ready once the serving certificate is on disk and every
// webhook of both configurations carries the CA from the rotator's Secret, the
// two conditions cert-controller's IsReady waits for.
//
// cert-controller looks for the mounted file with an exponential backoff whose
// steps double from one second with up to 100% jitter, so a certificate the
// kubelet mounts a little after the first minute is not seen until somewhere
// between two and four minutes after start. Readiness gates the webhook
// Service's endpoints and, through them, every controller, so that wait is the
// pod's start-up time. Polling at a fixed interval makes it the kubelet's.
//
// It runs on every replica (NeedLeaderElection is false): each pod serves the
// webhook with its own mounted copy, whichever replica rotates the Secret.
// cert-controller reporting ready first is honored as well.
type certReadiness struct {
	reader    client.Reader
	namespace string
	certDir   string
	interval  time.Duration

	// rotatorReady is cert-controller's IsReady.
	rotatorReady <-chan struct{}

	ready chan struct{}
	once  sync.Once
}

func (r *certReadiness) NeedLeaderElection() bool { return false }

func (r *certReadiness) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("webhook-cert-readiness")
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		if r.usable(ctx) {
			log.Info("the webhook serving certificate is mounted and its CA trusted")
			r.once.Do(func() { close(r.ready) })
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-r.rotatorReady:
			r.once.Do(func() { close(r.ready) })
			return nil
		case <-ticker.C:
		}
	}
}

// usable reports whether the mounted certificate exists and both configurations
// trust the CA it was issued by. A read that fails is a no for this poll, and
// the next one asks again.
func (r *certReadiness) usable(ctx context.Context) bool {
	if _, err := os.Stat(filepath.Join(r.certDir, tlsCertFileName)); err != nil {
		return false
	}

	var secret corev1.Secret
	key := types.NamespacedName{Namespace: r.namespace, Name: utils.WebhookServerCertSecret}
	if err := r.reader.Get(ctx, key, &secret); err != nil {
		return false
	}
	ca := secret.Data[caCrtKey]
	if len(ca) == 0 {
		return false
	}

	var mutating admissionregistrationv1.MutatingWebhookConfiguration
	if err := r.reader.Get(ctx, types.NamespacedName{Name: utils.WebhookConfigurationName}, &mutating); err != nil {
		return false
	}
	for _, w := range mutating.Webhooks {
		if !bytes.Equal(w.ClientConfig.CABundle, ca) {
			return false
		}
	}

	var validating admissionregistrationv1.ValidatingWebhookConfiguration
	if err := r.reader.Get(ctx, types.NamespacedName{Name: utils.WebhookValidatingConfigurationName}, &validating); err != nil {
		return false
	}
	for _, w := range validating.Webhooks {
		if !bytes.Equal(w.ClientConfig.CABundle, ca) {
			return false
		}
	}
	return true
}
