// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The schema the control-plane storage design adds to ControlPlane, checked
// against a real apiserver: the two install steps status.step admits, and the
// bounds of the free-space reserve. Scenarios I-13 and I-16 of
// test-plan-controlplane-storage.md.
//
// Both go through the API as plain values rather than through the Go types,
// because what is under test is the generated schema, and a schema that lost a
// value or a bound looks the same from the Go side.

package controlplane

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The two storage steps are statuses the machine records, so the API admits
// them, and the rule still refuses a step nothing declares (I-13).
func TestControlPlaneCELAdmitsTheStorageSteps(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		step       string
		wantDenied bool
	}{
		{step: "ApplyingStorage"},
		{step: "AwaitingStorage"},
		{step: "ApplyingFoundationDB"},
		{step: "WaitingForTheWeather", wantDenied: true},
	} {
		t.Run(tc.step, func(t *testing.T) {
			namespace := freshNamespace(t, apiClient)
			cp := &simplyblockv1alpha2.ControlPlane{}
			cp.Name, cp.Namespace = SingletonName, namespace
			cp.Spec.Source.Local = &simplyblockv1alpha2.LocalControlPlane{Image: testImage}
			if err := apiClient.Create(context.Background(), cp); err != nil {
				t.Fatalf("create: %v", err)
			}

			cp.Status.Step.State = tc.step
			err := apiClient.Status().Update(context.Background(), cp)
			switch {
			case tc.wantDenied && err == nil:
				t.Fatalf("status.step %q was admitted", tc.step)
			case !tc.wantDenied && err != nil:
				t.Fatalf("status.step %q was refused: %v", tc.step, err)
			}
		})
	}
}

// The reserve is a percentage of the filesystem the driver never hands out.
// Zero is a legal choice for a node whose eviction threshold is off, 90 is the
// ceiling, and anything outside is refused at admission rather than reaching
// the plugin's flag (I-16).
func TestControlPlaneCELBoundsTheReserve(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		percent    int64
		wantDenied bool
	}{
		{percent: 0},
		{percent: 90},
		{percent: 91, wantDenied: true},
		{percent: -1, wantDenied: true},
	} {
		t.Run("", func(t *testing.T) {
			namespace := freshNamespace(t, apiClient)
			cp := &unstructured.Unstructured{Object: map[string]any{
				"metadata": map[string]any{"name": SingletonName, "namespace": namespace},
				"spec": map[string]any{"source": map[string]any{"local": map[string]any{
					"image":        string(testImage),
					"localStorage": map[string]any{"reservePercent": tc.percent},
				}}},
			}}
			cp.SetGroupVersionKind(schema.GroupVersionKind{
				Group: simplyblockv1alpha2.GroupVersion.Group, Version: simplyblockv1alpha2.GroupVersion.Version,
				Kind: "ControlPlane",
			})
			err := apiClient.Create(context.Background(), cp)
			switch {
			case tc.wantDenied && err == nil:
				t.Fatalf("reservePercent %d was admitted", tc.percent)
			case !tc.wantDenied && err != nil:
				t.Fatalf("reservePercent %d was refused: %v", tc.percent, err)
			}
			if tc.wantDenied {
				return
			}
			got, found, _ := unstructured.NestedInt64(cp.Object, "spec", "source", "local", "localStorage", "reservePercent")
			if !found || got != tc.percent {
				t.Fatalf("reservePercent read back as %d (found %v), want %d: the schema pruned the field", got, found, tc.percent)
			}
		})
	}
}

// I-17: keyStore is required inside encryption and admits Secret only.
func TestControlPlaneCELValidatesTheKeyStore(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name       string
		encryption map[string]any
		wantDenied bool
	}{
		{name: "Secret", encryption: map[string]any{"keyStore": "Secret"}},
		{name: "no keyStore", encryption: map[string]any{}, wantDenied: true},
		{name: "Vault", encryption: map[string]any{"keyStore": "Vault"}, wantDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := freshNamespace(t, apiClient)
			cp := &unstructured.Unstructured{Object: map[string]any{
				"metadata": map[string]any{"name": SingletonName, "namespace": namespace},
				"spec": map[string]any{"source": map[string]any{"local": map[string]any{
					"image":        string(testImage),
					"localStorage": map[string]any{"encryption": tc.encryption},
				}}},
			}}
			cp.SetGroupVersionKind(schema.GroupVersionKind{
				Group: simplyblockv1alpha2.GroupVersion.Group, Version: simplyblockv1alpha2.GroupVersion.Version,
				Kind: "ControlPlane",
			})
			err := apiClient.Create(context.Background(), cp)
			switch {
			case tc.wantDenied && err == nil:
				t.Fatalf("encryption %v was admitted", tc.encryption)
			case !tc.wantDenied && err != nil:
				t.Fatalf("encryption %v was refused: %v", tc.encryption, err)
			}
			if tc.wantDenied {
				return
			}
			got, _, _ := unstructured.NestedString(cp.Object, "spec", "source", "local", "localStorage", "encryption", "keyStore")
			if got != "Secret" {
				t.Fatalf("keyStore read back as %q: the schema pruned the field", got)
			}
		})
	}
}

// I-18: recoveryKey admits base64 of exactly the 1624 characters of a
// public key, and nothing else.
func TestControlPlaneCELValidatesTheRecoveryKey(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name       string
		key        string
		wantDenied bool
	}{
		{name: "a public key's length", key: strings.Repeat("A", 1622) + "=="},
		{name: "short base64", key: "QUJDRA==", wantDenied: true},
		{name: "not base64", key: strings.Repeat("!", 1622) + "==", wantDenied: true},
		{name: "too long", key: strings.Repeat("A", 1626) + "==", wantDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := freshNamespace(t, apiClient)
			cp := &unstructured.Unstructured{Object: map[string]any{
				"metadata": map[string]any{"name": SingletonName, "namespace": namespace},
				"spec": map[string]any{"source": map[string]any{"local": map[string]any{
					"image": string(testImage),
					"localStorage": map[string]any{"encryption": map[string]any{
						"keyStore": "Secret", "recoveryKey": tc.key,
					}},
				}}},
			}}
			cp.SetGroupVersionKind(schema.GroupVersionKind{
				Group: simplyblockv1alpha2.GroupVersion.Group, Version: simplyblockv1alpha2.GroupVersion.Version,
				Kind: "ControlPlane",
			})
			err := apiClient.Create(context.Background(), cp)
			switch {
			case tc.wantDenied && err == nil:
				t.Fatal("admitted")
			case !tc.wantDenied && err != nil:
				t.Fatalf("refused: %v", err)
			}
			if tc.wantDenied {
				return
			}
			got, _, _ := unstructured.NestedString(cp.Object,
				"spec", "source", "local", "localStorage", "encryption", "recoveryKey")
			if got != tc.key {
				t.Fatalf("recoveryKey read back as %q: the schema pruned the field", got)
			}
		})
	}
}

// I-19: keyStore KMIP needs the kmip block, which the Secret store admits
// beside it, and kmip's fields are validated.
func TestControlPlaneCELValidatesTheKMIPKeyStore(t *testing.T) {
	apiClient := apiServer(t)
	kmipBlock := func(edit func(map[string]any)) map[string]any {
		b := map[string]any{
			"endpoint":             "kmip.example.com:5696",
			"credentialsSecretRef": map[string]any{"name": "kmip-client"},
		}
		if edit != nil {
			edit(b)
		}
		return b
	}
	for _, tc := range []struct {
		name         string
		encryption   map[string]any
		wantDenied   bool
		wantName     string
		wantExchange string
	}{
		{name: "KMIP", encryption: map[string]any{"keyStore": "KMIP", "kmip": kmipBlock(nil)},
			wantName: "simplyblock-controlplane-storage"},
		{name: "KMIP without kmip", encryption: map[string]any{"keyStore": "KMIP"}, wantDenied: true},
		{name: "kmip beside Secret", encryption: map[string]any{"keyStore": "Secret", "kmip": kmipBlock(nil)},
			wantName: "simplyblock-controlplane-storage"},
		{name: "an endpoint without a port", wantDenied: true, encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "kmip.example.com" }),
		}},
		{name: "an IPv6 endpoint", encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "[2001:db8::1]:5696" }),
		}, wantName: "simplyblock-controlplane-storage"},
		{name: "an IPv4 endpoint", encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "192.0.2.10:5696" }),
		}, wantName: "simplyblock-controlplane-storage"},
		{name: "the highest port", encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "kmip.example.com:65535" }),
		}, wantName: "simplyblock-controlplane-storage"},
		{name: "port 1", encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "kmip.example.com:1" }),
		}, wantName: "simplyblock-controlplane-storage"},
		{name: "a port above 65535", wantDenied: true, encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "kmip.example.com:65536" }),
		}},
		{name: "port 0", wantDenied: true, encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "kmip.example.com:0" }),
		}},
		{name: "an IPv6 endpoint without brackets", wantDenied: true, encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "2001:db8::1:5696" }),
		}},
		{name: "an IPv6 endpoint without a port", wantDenied: true, encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "[2001:db8::1]" }),
		}},
		{name: "a zero-padded port", wantDenied: true, encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["endpoint"] = "kmip.example.com:05696" }),
		}},
		{name: "an empty credentials name", wantDenied: true, encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["credentialsSecretRef"] = map[string]any{} }),
		}},
		{name: "PostQuantumRequired", encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["keyExchange"] = "PostQuantumRequired" }),
		}, wantName: "simplyblock-controlplane-storage", wantExchange: "PostQuantumRequired"},
		{name: "another key exchange", wantDenied: true, encryption: map[string]any{
			"keyStore": "KMIP", "kmip": kmipBlock(func(b map[string]any) { b["keyExchange"] = "Classical" }),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := freshNamespace(t, apiClient)
			cp := &unstructured.Unstructured{Object: map[string]any{
				"metadata": map[string]any{"name": SingletonName, "namespace": namespace},
				"spec": map[string]any{"source": map[string]any{"local": map[string]any{
					"image":        string(testImage),
					"localStorage": map[string]any{"encryption": tc.encryption},
				}}},
			}}
			cp.SetGroupVersionKind(schema.GroupVersionKind{
				Group: simplyblockv1alpha2.GroupVersion.Group, Version: simplyblockv1alpha2.GroupVersion.Version,
				Kind: "ControlPlane",
			})
			err := apiClient.Create(context.Background(), cp)
			switch {
			case tc.wantDenied && err == nil:
				t.Fatalf("encryption %v was admitted", tc.encryption)
			case !tc.wantDenied && err != nil:
				t.Fatalf("encryption %v was refused: %v", tc.encryption, err)
			}
			if tc.wantDenied {
				return
			}
			got, _, _ := unstructured.NestedString(cp.Object,
				"spec", "source", "local", "localStorage", "encryption", "kmip", "keyName")
			if got != tc.wantName {
				t.Fatalf("keyName read back as %q, want the default %q", got, tc.wantName)
			}
			want := tc.wantExchange
			if want == "" {
				want = "PostQuantumPreferred"
			}
			got, _, _ = unstructured.NestedString(cp.Object,
				"spec", "source", "local", "localStorage", "encryption", "kmip", "keyExchange")
			if got != want {
				t.Fatalf("keyExchange read back as %q, want %q", got, want)
			}
		})
	}
}
