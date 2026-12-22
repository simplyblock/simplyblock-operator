// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The key-encryption key of encrypted control-plane volumes: the Secret the
// reconciler creates once, the plugin's arguments that name it, and the one
// grant the plugin has on it. Scenarios U-170 to U-174 of
// test-plan-controlplane-storage.md.

package controlplane

import (
	"bytes"
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func encryptedControlPlane() *simplyblockv1alpha2.ControlPlane {
	cp := localControlPlane()
	cp.Spec.Source.Local.LocalStorage = &simplyblockv1alpha2.ControlPlaneLocalStorage{
		Encryption: &simplyblockv1alpha2.ControlPlaneLocalStorageEncryption{
			KeyStore: simplyblockv1alpha2.ControlPlaneKeyStoreSecret,
		},
	}
	return cp
}

func kekSecret(t *testing.T, c client.Client) (*corev1.Secret, bool) {
	t.Helper()
	var s corev1.Secret
	err := c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: localStorageKEKSecret}, &s)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return &s, true
}

// U-170, U-171.
func TestTheKEKSecretIsCreatedOnce(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	cp := encryptedControlPlane()
	if err := ensureLocalStorageKEK(context.Background(), c, cp); err != nil {
		t.Fatalf("ensureLocalStorageKEK: %v", err)
	}
	s, found := kekSecret(t, c)
	if !found {
		t.Fatal("no KEK Secret was created")
	}
	if len(s.Data) != 1 {
		t.Fatalf("the Secret holds %d entries, want 1", len(s.Data))
	}
	for id, kek := range s.Data {
		if !regexp.MustCompile(`^1-[0-9a-f]{8}$`).MatchString(id) || len(kek) != 32 {
			t.Fatalf("entry %q of %d bytes, want ID 1-<8 hex digits> and 32 bytes", id, len(kek))
		}
		if bytes.Equal(kek, make([]byte, 32)) {
			t.Fatal("the KEK is all zeros")
		}
	}
	// U-181: the Secret carries the storage driver's labels, and not the
	// label that marks an object as the operator's to delete.
	if mayDelete(s) {
		t.Fatalf("labels %v mark the KEK Secret as the operator's to delete", s.Labels)
	}
	if s.Labels["app.kubernetes.io/part-of"] != localStorageName ||
		s.Labels["app.kubernetes.io/managed-by"] != "simplyblock-operator" {
		t.Fatalf("labels %v lack the storage labels", s.Labels)
	}
	if len(s.OwnerReferences) != 0 {
		t.Fatalf("owner references %v, want none, so the ControlPlane's deletion keeps the key", s.OwnerReferences)
	}

	// An existing Secret is never changed, whatever it holds.
	s.Data = map[string][]byte{"7-0badc0de": bytes.Repeat([]byte{7}, 32)}
	if err := c.Update(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if err := ensureLocalStorageKEK(context.Background(), c, cp); err != nil {
		t.Fatalf("ensureLocalStorageKEK on an existing Secret: %v", err)
	}
	after, _ := kekSecret(t, c)
	if len(after.Data) != 1 || !bytes.Equal(after.Data["7-0badc0de"], bytes.Repeat([]byte{7}, 32)) {
		t.Fatalf("the existing Secret was changed to %v", after.Data)
	}
}

// U-172.
func TestNoKEKSecretWithoutEncryption(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	if err := ensureLocalStorageKEK(context.Background(), c, localControlPlane()); err != nil {
		t.Fatalf("ensureLocalStorageKEK: %v", err)
	}
	if _, found := kekSecret(t, c); found {
		t.Fatal("a KEK Secret was created without encryption")
	}
}

// U-173.
func TestThePluginArgsCarryTheKeyStore(t *testing.T) {
	plain := containerNamed(t, storageDaemonSetFor(t, localControlPlane()), localStoragePluginContainer).Args
	encrypted := containerNamed(t, storageDaemonSetFor(t, encryptedControlPlane()), localStoragePluginContainer).Args

	kek := "--kek-secret=" + localStorageKEKSecret
	if !slices.Contains(plain, kek) || !slices.Contains(encrypted, kek) {
		t.Fatalf("args %q and %q, want %s in both", plain, encrypted, kek)
	}
	if !slices.Contains(encrypted, "--key-store=Secret") {
		t.Fatalf("args %q lack --key-store=Secret", encrypted)
	}
	if slices.ContainsFunc(plain, func(a string) bool { return strings.HasPrefix(a, "--key-store") }) {
		t.Fatalf("args %q carry a key store without encryption", plain)
	}
}

// U-174.
func TestThePluginReadsOnlyTheKeySecrets(t *testing.T) {
	var secretRules []string
	rules := append(localStorageRole(testNamespace).Rules, localStorageClusterRole().Rules...)
	for _, r := range rules {
		if slices.Contains(r.Resources, "secrets") {
			secretRules = append(secretRules, strings.Join(r.Verbs, ",")+" "+strings.Join(r.ResourceNames, ","))
		}
	}
	want := []string{"get " + localStorageKEKSecret + "," + localStorageRecoverySecret}
	if !slices.Equal(secretRules, want) {
		t.Fatalf("rules on secrets %q, want %q", secretRules, want)
	}
}

// U-201: the plugin is told the recovery key when one is configured, and the
// recovery Secret's name always.
func TestThePluginArgsCarryTheRecoveryKey(t *testing.T) {
	withKey := encryptedControlPlane()
	withKey.Spec.Source.Local.LocalStorage.Encryption.RecoveryKey = "AAAA"
	plain := containerNamed(t, storageDaemonSetFor(t, encryptedControlPlane()), localStoragePluginContainer).Args
	keyed := containerNamed(t, storageDaemonSetFor(t, withKey), localStoragePluginContainer).Args

	secret := "--recovery-secret=" + localStorageRecoverySecret
	if !slices.Contains(plain, secret) || !slices.Contains(keyed, secret) {
		t.Fatalf("args %q and %q, want %s in both", plain, keyed, secret)
	}
	if !slices.Contains(keyed, "--recovery-key=AAAA") {
		t.Fatalf("args %q lack --recovery-key=AAAA", keyed)
	}
	if slices.ContainsFunc(plain, func(a string) bool { return strings.HasPrefix(a, "--recovery-key") }) {
		t.Fatalf("args %q carry a recovery key none was configured", plain)
	}
}

// kmipControlPlane encrypts with the KMIP store, or with the Secret store and
// kmip kept for the volumes the KMIP store wrapped.
func kmipControlPlane(keyStore simplyblockv1alpha2.ControlPlaneKeyStore) *simplyblockv1alpha2.ControlPlane {
	cp := encryptedControlPlane()
	cp.Spec.Source.Local.LocalStorage.Encryption.KeyStore = keyStore
	cp.Spec.Source.Local.LocalStorage.Encryption.KMIP = &simplyblockv1alpha2.ControlPlaneKMIPKeyStore{
		Endpoint:             "kmip.example.com:5696",
		KeyName:              "cp-kek",
		CredentialsSecretRef: corev1.LocalObjectReference{Name: "kmip-client"},
		KeyExchange:          simplyblockv1alpha2.ControlPlaneKMIPKeyExchangePostQuantumRequired,
	}
	return cp
}

// U-218: the KMIP flags and the credentials mount follow kmip, whichever
// store new volumes use.
func TestThePluginMountsTheKMIPCredentials(t *testing.T) {
	for _, keyStore := range []simplyblockv1alpha2.ControlPlaneKeyStore{
		simplyblockv1alpha2.ControlPlaneKeyStoreKMIP, simplyblockv1alpha2.ControlPlaneKeyStoreSecret,
	} {
		t.Run(string(keyStore), func(t *testing.T) {
			ds := storageDaemonSetFor(t, kmipControlPlane(keyStore))
			plugin := containerNamed(t, ds, localStoragePluginContainer)
			for _, arg := range []string{
				"--key-store=" + string(keyStore),
				"--kmip-endpoint=kmip.example.com:5696",
				"--kmip-key-name=cp-kek",
				"--kmip-credentials=" + localStorageKMIPCredentials,
				"--kmip-key-exchange=PostQuantumRequired",
			} {
				if !slices.Contains(plugin.Args, arg) {
					t.Errorf("args %q lack %s", plugin.Args, arg)
				}
			}
			mount := slices.IndexFunc(plugin.VolumeMounts, func(m corev1.VolumeMount) bool {
				return m.MountPath == localStorageKMIPCredentials
			})
			if mount < 0 || !plugin.VolumeMounts[mount].ReadOnly {
				t.Fatalf("mounts %v lack %s read-only", plugin.VolumeMounts, localStorageKMIPCredentials)
			}
			vol := slices.IndexFunc(ds.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
				return v.Name == plugin.VolumeMounts[mount].Name
			})
			if vol < 0 {
				t.Fatalf("no volume %s", plugin.VolumeMounts[mount].Name)
			}
			src := ds.Spec.Template.Spec.Volumes[vol].Secret
			if src == nil || src.SecretName != "kmip-client" || src.DefaultMode == nil || *src.DefaultMode != 0o400 {
				t.Fatalf("volume %+v, want Secret kmip-client with mode 0400", ds.Spec.Template.Spec.Volumes[vol])
			}
		})
	}

	plugin := containerNamed(t, storageDaemonSetFor(t, encryptedControlPlane()), localStoragePluginContainer)
	if slices.ContainsFunc(plugin.Args, func(a string) bool { return strings.HasPrefix(a, "--kmip-") }) {
		t.Fatalf("args %q carry KMIP flags without kmip", plugin.Args)
	}
	if slices.ContainsFunc(plugin.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.MountPath == localStorageKMIPCredentials
	}) {
		t.Fatal("the credentials are mounted without kmip")
	}
}
