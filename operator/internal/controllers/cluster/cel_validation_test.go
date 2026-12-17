// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Validation of the CEL rules compiled into the StorageCluster CRD schema, run
// against a real apiserver. It lives here rather than under internal/webhook
// because there is no webhook involved: the rules are enforced by the apiserver
// itself, and envtest is the only place in the tree that starts one.
//
// The suite installs CRDs and nothing else — no webhook server, no
// ValidatingWebhookConfiguration — so a rejection here can only have come from
// the schema. That is the point of the test: it is what lets the
// enableAtomicity4K-requires-enableChecksumValidation rule live in the CRD
// instead of in a validating webhook of its own.
//
// Every case is written against v1alpha2, which is the storage version. The
// same rules are declared on v1alpha1 and cannot be exercised here, because a
// read at a non-storage version goes through a conversion webhook envtest does
// not run.

package cluster

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// TestStorageClusterCELRejectsAtomic4kWritesWithoutChecksumValidation covers
// every combination of the top-level checksum validation fields.
// enableAtomicity4K is only meaningful as an inline-checksum fallback-path
// escape hatch, so it requires enableChecksumValidation. Every other
// combination is legal.
func TestStorageClusterCELRejectsAtomic4kWritesWithoutChecksumValidation(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name                     string
		enableChecksumValidation *bool
		enableAtomicity4K        *bool
		wantDenied               bool
	}{
		{name: "both unset"},
		{name: "both false", enableChecksumValidation: ptr.To(false), enableAtomicity4K: ptr.To(false)},
		{name: "enableChecksumValidation alone", enableChecksumValidation: ptr.To(true), enableAtomicity4K: ptr.To(false)},
		{name: "both true", enableChecksumValidation: ptr.To(true), enableAtomicity4K: ptr.To(true)},
		{name: "enableAtomicity4K alone", enableChecksumValidation: ptr.To(false), enableAtomicity4K: ptr.To(true), wantDenied: true},
		{name: "enableAtomicity4K with nil enableChecksumValidation", enableAtomicity4K: ptr.To(true), wantDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// vcpuCount and maxSubsystemCount are the spec's only required
			// fields, and vcpuCount carries a minimum of its own.
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "cel-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount:        ptr.To(int32(10)),
					VCPUCount:                ptr.To(int32(6)),
					EnableChecksumValidation: tc.enableChecksumValidation,
					EnableAtomicity4K:        tc.enableAtomicity4K,
				},
			}

			err := apiClient.Create(context.Background(), cluster)
			if tc.wantDenied {
				if err == nil {
					t.Fatal("expected the apiserver to reject the cluster, but it was accepted")
				}
				if !strings.Contains(err.Error(),
					"enableAtomicity4K requires enableChecksumValidation to be true") {
					t.Fatalf("rejected for the wrong reason: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected the apiserver to accept the cluster, got: %v", err)
			}
			if err := apiClient.Delete(context.Background(), cluster); err != nil {
				t.Errorf("cleaning up the cluster: %v", err)
			}
		})
	}
}

// TestStorageClusterChecksumValidationFieldsAreImmutable pins what
// k8s:immutable covers on the top-level checksum fields.
func TestStorageClusterChecksumValidationFieldsAreImmutable(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name                     string
		initialEnableAtomicity4K *bool
		// mutate changes an admitted cluster in the way the test expects the
		// apiserver to refuse.
		mutate  func(*simplyblockv1alpha2.StorageCluster)
		wantErr string
	}{
		{
			name: "changing enableChecksumValidation",
			mutate: func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.EnableChecksumValidation = ptr.To(false)
			},
			wantErr: "field is immutable",
		},
		{
			name: "removing enableChecksumValidation",
			mutate: func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.EnableChecksumValidation = nil
			},
			wantErr: "field is immutable",
		},
		{
			name: "changing enableAtomicity4K",
			mutate: func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.EnableAtomicity4K = ptr.To(true)
			},
			wantErr: "field is immutable",
		},
		{
			name:                     "removing enableAtomicity4K",
			initialEnableAtomicity4K: ptr.To(true),
			mutate: func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.EnableAtomicity4K = nil
			},
			wantErr: "field is immutable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableAtomicity4K := ptr.To(false)
			if tc.initialEnableAtomicity4K != nil {
				enableAtomicity4K = tc.initialEnableAtomicity4K
			}
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "immutable-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount:        ptr.To(int32(10)),
					VCPUCount:                ptr.To(int32(6)),
					EnableChecksumValidation: ptr.To(true),
					EnableAtomicity4K:        enableAtomicity4K,
				},
			}
			if err := apiClient.Create(context.Background(), cluster); err != nil {
				t.Fatalf("creating the cluster: %v", err)
			}
			t.Cleanup(func() {
				_ = apiClient.Delete(context.Background(), cluster)
			})

			tc.mutate(cluster)
			err := apiClient.Update(context.Background(), cluster)
			if err == nil {
				t.Fatal("expected the apiserver to reject the update, but it was accepted")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("rejected for the wrong reason: %v", err)
			}
		})
	}
}

// TestStorageClusterKMSIsImmutableOnceSet pins the rule the CRD redesign moved
// from spec.hashicorpVaultSettings up to the block that now holds every
// provider (design-storagecluster.md §3.1).
//
// The block rather than its members is what carries the rule, because
// switching providers on a live cluster is at least as unsupportable as
// changing one provider's endpoint. A first assignment is allowed, which is the
// once-set semantics §3.2 describes.
func TestStorageClusterKMSIsImmutableOnceSet(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	cluster := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "kms-", Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			MaxSubsystemCount: ptr.To(int32(10)),
			VCPUCount:         ptr.To(int32(6)),
		},
	}
	if err := apiClient.Create(ctx, cluster); err != nil {
		t.Fatalf("creating the cluster: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cluster) })

	// Filling it in later is the case the rule allows.
	cluster.Spec.KMS = &simplyblockv1alpha2.KMSSpec{
		Vault: &simplyblockv1alpha2.VaultKMS{Endpoint: "https://vault.example.com:8200"},
	}
	if err := apiClient.Update(ctx, cluster); err != nil {
		t.Fatalf("a first assignment of spec.kms should be accepted, got: %v", err)
	}

	for name, mutate := range map[string]func(*simplyblockv1alpha2.StorageCluster){
		"changing the endpoint": func(c *simplyblockv1alpha2.StorageCluster) {
			c.Spec.KMS.Vault.Endpoint = "https://vault.elsewhere.com:8200"
		},
		"clearing the block": func(c *simplyblockv1alpha2.StorageCluster) {
			c.Spec.KMS = nil
		},
		"switching providers": func(c *simplyblockv1alpha2.StorageCluster) {
			c.Spec.KMS = &simplyblockv1alpha2.KMSSpec{
				KMIP: &simplyblockv1alpha2.KMIPKMS{Endpoint: "kmip.example.com:5696"},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var stored simplyblockv1alpha2.StorageCluster
			if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cluster), &stored); err != nil {
				t.Fatalf("reading the cluster back: %v", err)
			}
			mutate(&stored)
			err := apiClient.Update(ctx, &stored)
			if err == nil {
				t.Fatal("expected the apiserver to reject the update, but it was accepted")
			}
			if !strings.Contains(err.Error(), "kms is immutable once set") {
				t.Fatalf("rejected for the wrong reason: %v", err)
			}
		})
	}
}

// A Vault endpoint uses HTTPS: the control plane takes no other scheme, so an
// HTTP endpoint is refused at admission with a message saying so.
//
// Regression: 2026-11-26-vault-http-endpoint-admitted — the CRD admitted
// http://, which the control plane refuses with a 422 when the operator creates
// the cluster, after the document was approved.
func TestAVaultEndpointMustUseHTTPS(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	for endpoint, wantDenied := range map[string]bool{
		"https://vault.example.com:8200":  false,
		"http://vault.example.com:8200":   true,
		"HTTP://vault.example.com:8200":   true,
		"http://vault.example.com/v1/sys": true,
	} {
		t.Run(endpoint, func(t *testing.T) {
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "vault-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount: ptr.To(int32(10)),
					VCPUCount:         ptr.To(int32(6)),
					KMS: &simplyblockv1alpha2.KMSSpec{
						Vault: &simplyblockv1alpha2.VaultKMS{Endpoint: endpoint},
					},
				},
			}
			err := apiClient.Create(ctx, cluster)
			if err == nil {
				t.Cleanup(func() { _ = apiClient.Delete(ctx, cluster) })
			}
			switch {
			case wantDenied && err == nil:
				t.Fatal("the endpoint was admitted")
			case wantDenied && !strings.Contains(err.Error(), "must use https"):
				t.Fatalf("refused for the wrong reason: %v", err)
			case !wantDenied && err != nil:
				t.Fatalf("the endpoint was refused: %v", err)
			}
		})
	}
}

// The key store's TLS minimum is "1.2" or "1.3"; anything else is refused at
// admission rather than by the control plane once the cluster is created.
func TestAKeyStoreTLSMinimumMustBeKnown(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	for version, wantDenied := range map[simplyblockv1alpha2.KMSTLSVersion]bool{
		"1.2": false,
		"1.3": false,
		"1.1": true,
	} {
		t.Run(string(version), func(t *testing.T) {
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "kms-tls-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount: ptr.To(int32(10)),
					VCPUCount:         ptr.To(int32(6)),
					KMS: &simplyblockv1alpha2.KMSSpec{
						KMIP: &simplyblockv1alpha2.KMIPKMS{Endpoint: "kmip.example.com:5696", TLSMinVersion: version},
					},
				},
			}
			err := apiClient.Create(ctx, cluster)
			if err == nil {
				t.Cleanup(func() { _ = apiClient.Delete(ctx, cluster) })
			}
			switch {
			case wantDenied && err == nil:
				t.Fatal("the version was admitted")
			case wantDenied && !strings.Contains(err.Error(), "tlsMinVersion"):
				t.Fatalf("refused for the wrong reason: %v", err)
			case !wantDenied && err != nil:
				t.Fatalf("the version was refused: %v", err)
			}
		})
	}
}

// TestStorageClusterDeviceClassIsImmutableFromCreation pins the ninth
// immutable field (§3.2). It is defaulted rather than optional, so it is never
// absent, and the field rule applies from creation with no first assignment to
// allow.
func TestStorageClusterDeviceClassIsImmutableFromCreation(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	cluster := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "class-", Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			MaxSubsystemCount: ptr.To(int32(10)),
			VCPUCount:         ptr.To(int32(6)),
		},
	}
	if err := apiClient.Create(ctx, cluster); err != nil {
		t.Fatalf("creating the cluster: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cluster) })

	// The default describes the fleet that exists: NVMe is the only class the
	// backend accepted before 26.4.
	if got := cluster.Spec.DeviceClass; got != simplyblockv1alpha2.StorageClusterDeviceClassNVMe {
		t.Fatalf("spec.deviceClass defaulted to %q, want NVMe", got)
	}

	cluster.Spec.DeviceClass = simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock
	if err := apiClient.Update(ctx, cluster); err == nil {
		t.Fatal("expected the apiserver to refuse a change of device class under a live cluster")
	}
}

// TestStorageClusterVCPUCountMinimum pins the schema floor on spec.vcpuCount
// (test plan I-09).
//
// The floor is a generated value: it lives as a kubebuilder marker on the Go
// field and reaches the apiserver only through config/crd/bases, which the
// four committed copies of the CRD are in turn derived from. Nothing else in
// the tree fails when the marker and the generated schema disagree, so this
// asserts against the CRD an apiserver actually loads rather than against the
// constant.
func TestStorageClusterVCPUCountMinimum(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name       string
		vcpuCount  int32
		wantDenied bool
	}{
		{name: "one below the floor", vcpuCount: 3, wantDenied: true},
		{name: "at the floor", vcpuCount: 4},
		{name: "above the floor", vcpuCount: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "vcpumin-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount: ptr.To(int32(10)),
					VCPUCount:         ptr.To(tc.vcpuCount),
				},
			}

			err := apiClient.Create(context.Background(), cluster)
			if tc.wantDenied {
				if err == nil {
					t.Fatalf("expected the apiserver to reject vcpuCount %d, but it was accepted",
						tc.vcpuCount)
				}
				if !strings.Contains(err.Error(), "should be greater than or equal to 4") {
					t.Fatalf("rejected for the wrong reason: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected the apiserver to accept vcpuCount %d, got: %v", tc.vcpuCount, err)
			}
			if err := apiClient.Delete(context.Background(), cluster); err != nil {
				t.Errorf("cleaning up the cluster: %v", err)
			}
		})
	}
}

// TestStorageClusterStepRejectsAnUnknownValue pins the CEL rule that stands in
// for an Enum marker on status.step, which is a field of a type another module
// declares (design-crd-model.md §3.1).
func TestStorageClusterStepRejectsAnUnknownValue(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	cluster := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "step-", Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			MaxSubsystemCount: ptr.To(int32(10)),
			VCPUCount:         ptr.To(int32(6)),
		},
	}
	if err := apiClient.Create(ctx, cluster); err != nil {
		t.Fatalf("creating the cluster: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cluster) })

	cluster.Status.Step.State = "Persisting"
	if err := apiClient.Status().Update(ctx, cluster); err != nil {
		t.Fatalf("a declared step should be accepted, got: %v", err)
	}

	cluster.Status.Step.State = "Teleporting"
	err := apiClient.Status().Update(ctx, cluster)
	if err == nil {
		t.Fatal("expected the apiserver to reject a step no graph declares")
	}
	if !strings.Contains(err.Error(), "unknown step") {
		t.Fatalf("rejected for the wrong reason: %v", err)
	}
}

// TestStorageClusterNameIsBoundedAtALabelsLimit proves that the rule of §19.4
// is enforced by the apiserver and not merely present in the schema.
//
// The name and the reference are the same rule seen from two sides, so both are
// exercised here: a cluster that could not be called this, and a pool naming a
// cluster that could not exist. The bound is a label's 63 bytes rather than the
// 253 the API server allows an object name, because the cluster's name is
// written into storage.simplyblock.io/cluster on every StorageClass the
// operator generates and into io.simplyblock.storagenodeset on every worker it
// claims — and where a name travels into a label, the label's limit binds.
//
// Coverage of the other kinds carrying the rule is the schema enumeration in
// api/v1alpha2/names_test.go, which is what keeps a kind added later from
// escaping it. What this test adds is that the marker bites.
func TestStorageClusterNameIsBoundedAtALabelsLimit(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	legal := strings.Repeat("a", 63)
	overlong := strings.Repeat("a", 64)

	cluster := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: legal, Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			MaxSubsystemCount: ptr.To(int32(10)),
			VCPUCount:         ptr.To(int32(6)),
		},
	}
	if err := apiClient.Create(ctx, cluster); err != nil {
		t.Fatalf("a 63-character name is the longest a label carries, so it must be "+
			"accepted, got: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cluster) })

	refused := cluster.DeepCopy()
	refused.Name = overlong
	refused.ResourceVersion = ""
	if err := apiClient.Create(ctx, refused); err == nil {
		t.Error("the apiserver accepted a 64-character cluster name, which every " +
			"StorageClass and worker label derived from it would then be refused for")
		_ = apiClient.Delete(ctx, refused)
	}

	pool := &simplyblockv1alpha2.StoragePool{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "bound-", Namespace: "default"},
		Spec:       simplyblockv1alpha2.StoragePoolSpec{ClusterRef: overlong},
	}
	if err := apiClient.Create(ctx, pool); err == nil {
		t.Error("the apiserver accepted a clusterRef longer than a StorageCluster name " +
			"may be, which is an immutable reference to an object that cannot exist")
		_ = apiClient.Delete(ctx, pool)
	}
}

// The erasure-coding scheme is one of the seven the control plane accepts, and
// the schema is what says so.
//
// It is CEL rather than a webhook because it is a statement about the document's
// structure: the pair is wrong or right on its own, without reference to any
// cluster, node, or fleet. What it buys is that the refusal arrives at the apply
// rather than from the control plane's cluster create, which is several steps
// and one approval later and leaves a StorageCluster nothing can use behind.
func TestStorageClusterCELAcceptsOnlyTheSupportedErasureCodingSchemes(t *testing.T) {
	apiClient := apiServer(t)

	for _, testCase := range []struct {
		data, parity int32
		denied       bool
	}{
		{data: 1, parity: 0},
		{data: 1, parity: 1},
		{data: 2, parity: 1},
		{data: 4, parity: 1},
		{data: 1, parity: 2},
		{data: 2, parity: 2},
		{data: 4, parity: 2},
		{data: 3, parity: 1, denied: true},
		{data: 8, parity: 2, denied: true},
		{data: 2, parity: 0, denied: true},
		{data: 4, parity: 0, denied: true},
		{data: 1, parity: 3, denied: true},
		{data: 16, parity: 4, denied: true},
	} {
		cluster := &simplyblockv1alpha2.StorageCluster{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "stripe-", Namespace: "default"},
			Spec: simplyblockv1alpha2.StorageClusterSpec{
				MaxSubsystemCount: ptr.To(int32(10)),
				VCPUCount:         ptr.To(int32(6)),
				Stripe: &simplyblockv1alpha2.StripeSpec{
					DataChunks: ptr.To(testCase.data), ParityChunks: ptr.To(testCase.parity),
				},
			},
		}

		err := apiClient.Create(context.Background(), cluster)
		switch {
		case testCase.denied && err == nil:
			t.Errorf("%d+%d was accepted, and the control plane refuses it",
				testCase.data, testCase.parity)
		case testCase.denied && !strings.Contains(err.Error(), "erasure-coding scheme"):
			t.Errorf("%d+%d was refused for the wrong reason: %v",
				testCase.data, testCase.parity, err)
		case !testCase.denied && err != nil:
			t.Errorf("%d+%d was refused: %v", testCase.data, testCase.parity, err)
		}
		if err == nil {
			if err := apiClient.Delete(context.Background(), cluster); err != nil {
				t.Fatalf("clean up: %v", err)
			}
		}
	}
}

// A cluster stating half a stripe is stating the control plane's default for the
// other half, so the pair the rule sees is the pair the cluster is created with.
func TestStorageClusterCELReadsAnUnstatedHalfAsTheDefault(t *testing.T) {
	apiClient := apiServer(t)

	for _, stripe := range []*simplyblockv1alpha2.StripeSpec{
		{},
		{DataChunks: ptr.To(int32(2))},
		{ParityChunks: ptr.To(int32(0))},
	} {
		cluster := &simplyblockv1alpha2.StorageCluster{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "stripe-half-", Namespace: "default"},
			Spec: simplyblockv1alpha2.StorageClusterSpec{
				MaxSubsystemCount: ptr.To(int32(10)),
				VCPUCount:         ptr.To(int32(6)),
				Stripe:            stripe,
			},
		}

		// {} is 1+1, {dataChunks: 2} is 2+1, and {parityChunks: 0} is 1+0: all
		// three are supported, and a rule reading an absent field as absent
		// rather than as its default would refuse or admit the wrong ones.
		if err := apiClient.Create(context.Background(), cluster); err != nil {
			t.Errorf("a half-stated stripe %+v was refused: %v", stripe, err)
			continue
		}
		if err := apiClient.Delete(context.Background(), cluster); err != nil {
			t.Fatalf("clean up: %v", err)
		}
	}
}

// clusterMode takes one of three values and defaults to Standard. Single is
// fixed on the control plane when the cluster is created, so a change to or
// from it is refused; Dual and Standard may be exchanged.
func TestStorageClusterClusterModeRules(t *testing.T) {
	apiClient := apiServer(t)
	base := func(mode simplyblockv1alpha2.ClusterMode) *simplyblockv1alpha2.StorageCluster {
		return &simplyblockv1alpha2.StorageCluster{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "mode-", Namespace: "default"},
			Spec: simplyblockv1alpha2.StorageClusterSpec{
				MaxSubsystemCount: ptr.To(int32(10)),
				VCPUCount:         ptr.To(int32(6)),
				ClusterMode:       mode,
			},
		}
	}

	unknown := base("Triple")
	if err := apiClient.Create(context.Background(), unknown); err == nil {
		_ = apiClient.Delete(context.Background(), unknown)
		t.Errorf("an unknown clusterMode was accepted")
	}

	defaulted := base("")
	if err := apiClient.Create(context.Background(), defaulted); err != nil {
		t.Fatalf("creating a cluster without clusterMode: %v", err)
	}
	if defaulted.Spec.ClusterMode != simplyblockv1alpha2.ClusterModeStandard {
		t.Errorf("an unstated clusterMode reads %q, want Standard", defaulted.Spec.ClusterMode)
	}
	_ = apiClient.Delete(context.Background(), defaulted)

	for _, tc := range []struct {
		name        string
		initial     simplyblockv1alpha2.ClusterMode
		changed     simplyblockv1alpha2.ClusterMode
		wantRefused bool
	}{
		{"Single to Standard", simplyblockv1alpha2.ClusterModeSingle, simplyblockv1alpha2.ClusterModeStandard, true},
		{"Single to Dual", simplyblockv1alpha2.ClusterModeSingle, simplyblockv1alpha2.ClusterModeDual, true},
		{"Standard to Single", simplyblockv1alpha2.ClusterModeStandard, simplyblockv1alpha2.ClusterModeSingle, true},
		{"Dual to Single", simplyblockv1alpha2.ClusterModeDual, simplyblockv1alpha2.ClusterModeSingle, true},
		{"Dual to Standard", simplyblockv1alpha2.ClusterModeDual, simplyblockv1alpha2.ClusterModeStandard, false},
		{"Standard to Dual", simplyblockv1alpha2.ClusterModeStandard, simplyblockv1alpha2.ClusterModeDual, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := base(tc.initial)
			if err := apiClient.Create(context.Background(), cluster); err != nil {
				t.Fatalf("creating: %v", err)
			}
			defer func() { _ = apiClient.Delete(context.Background(), cluster) }()
			cluster.Spec.ClusterMode = tc.changed
			err := apiClient.Update(context.Background(), cluster)
			switch {
			case tc.wantRefused && (err == nil || !strings.Contains(err.Error(), "cannot be changed to or from Single")):
				t.Fatalf("got %v, want the Single immutability refusal", err)
			case !tc.wantRefused && err != nil:
				t.Fatalf("the change was refused: %v", err)
			}
		})
	}

	same := base(simplyblockv1alpha2.ClusterModeSingle)
	if err := apiClient.Create(context.Background(), same); err != nil {
		t.Fatalf("creating a single-node cluster: %v", err)
	}
	same.Spec.MaxConcurrentWorkerRestarts = ptr.To(int32(2))
	if err := apiClient.Update(context.Background(), same); err != nil {
		t.Errorf("an unrelated update of a single-node cluster was refused: %v", err)
	}
	_ = apiClient.Delete(context.Background(), same)
}

// raidDevices defaults to false and is fixed at creation: the control plane is
// told once, on the create, that every device is RAID-protected below
// simplyblock, and the device floor the operator applied at approval was the
// lowered one, so neither direction of change can be honored afterward.
func TestStorageClusterRaidDevicesIsImmutable(t *testing.T) {
	apiClient := apiServer(t)
	base := func(raid *bool) *simplyblockv1alpha2.StorageCluster {
		return &simplyblockv1alpha2.StorageCluster{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "raid-", Namespace: "default"},
			Spec: simplyblockv1alpha2.StorageClusterSpec{
				MaxSubsystemCount: ptr.To(int32(10)),
				VCPUCount:         ptr.To(int32(6)),
				RaidDevices:       raid,
			},
		}
	}

	defaulted := base(nil)
	if err := apiClient.Create(context.Background(), defaulted); err != nil {
		t.Fatalf("creating a cluster without raidDevices: %v", err)
	}
	if defaulted.Spec.RaidDevices == nil || *defaulted.Spec.RaidDevices {
		t.Errorf("an unstated raidDevices reads %v, want false", defaulted.Spec.RaidDevices)
	}
	defaulted.Spec.RaidDevices = ptr.To(true)
	if err := apiClient.Update(context.Background(), defaulted); err == nil {
		t.Errorf("raidDevices was turned on after creation")
	}
	_ = apiClient.Delete(context.Background(), defaulted)

	declared := base(ptr.To(true))
	if err := apiClient.Create(context.Background(), declared); err != nil {
		t.Fatalf("creating a cluster with raidDevices: %v", err)
	}
	declared.Spec.RaidDevices = ptr.To(false)
	if err := apiClient.Update(context.Background(), declared); err == nil {
		t.Errorf("raidDevices was turned off after creation")
	}
	declared.Spec.RaidDevices = ptr.To(true)
	declared.Spec.MaxConcurrentWorkerRestarts = ptr.To(int32(2))
	if err := apiClient.Update(context.Background(), declared); err != nil {
		t.Errorf("an unrelated update of a cluster with raidDevices was refused: %v", err)
	}
	_ = apiClient.Delete(context.Background(), declared)
}

// enableMetadataJournal defaults on: a cluster that does not state it journals
// its metadata, and only an explicit false turns the journal off.
func TestStorageClusterMetadataJournalDefaultsOn(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name   string
		stated *bool
		want   bool
	}{
		{name: "unstated", want: true},
		{name: "stated off", stated: ptr.To(false), want: false},
		{name: "stated on", stated: ptr.To(true), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "journal-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount:     ptr.To(int32(10)),
					VCPUCount:             ptr.To(int32(6)),
					EnableMetadataJournal: tc.stated,
				},
			}
			if err := apiClient.Create(context.Background(), cluster); err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { _ = apiClient.Delete(context.Background(), cluster) })

			var stored simplyblockv1alpha2.StorageCluster
			if err := apiClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), &stored); err != nil {
				t.Fatalf("get: %v", err)
			}
			got := stored.Spec.EnableMetadataJournal
			if got == nil {
				t.Fatalf("enableMetadataJournal is unset, want %v", tc.want)
			}
			if *got != tc.want {
				t.Errorf("enableMetadataJournal = %v, want %v", *got, tc.want)
			}
		})
	}
}

// flexGeometry defaults off and is fixed at create: the backend lays out every
// lvstore with the cluster size it implies, so neither turning it on nor
// turning it off is something a live cluster can be asked for.
func TestStorageClusterFlexGeometryDefaultsOffAndIsImmutable(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name   string
		stated *bool
		want   bool
	}{
		{name: "unstated", want: false},
		{name: "stated on", stated: ptr.To(true), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "flexgeo-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount: ptr.To(int32(10)),
					VCPUCount:         ptr.To(int32(6)),
					FlexGeometry:      tc.stated,
				},
			}
			if err := apiClient.Create(context.Background(), cluster); err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { _ = apiClient.Delete(context.Background(), cluster) })

			var stored simplyblockv1alpha2.StorageCluster
			if err := apiClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), &stored); err != nil {
				t.Fatalf("get: %v", err)
			}
			if stored.Spec.FlexGeometry == nil || *stored.Spec.FlexGeometry != tc.want {
				t.Fatalf("flexGeometry = %v, want %v", stored.Spec.FlexGeometry, tc.want)
			}

			stored.Spec.FlexGeometry = ptr.To(!tc.want)
			err := apiClient.Update(context.Background(), &stored)
			if err == nil {
				t.Fatal("expected the apiserver to reject the change, but it was accepted")
			}
			if !strings.Contains(err.Error(), "field is immutable") {
				t.Fatalf("rejected for the wrong reason: %v", err)
			}
		})
	}
}

// An update that leaves flexGeometry out does not clear it. The apiserver
// defaults the field again before the immutability rule runs, so the update
// reads as a change back to false: refused on a cluster created with it on,
// and a no-op on one created with it off.
func TestLeavingFlexGeometryOutOfAnUpdateReadsAsFalse(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		stated bool
		denied bool
	}{
		{name: "created on", stated: true, denied: true},
		{name: "created off", stated: false, denied: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "flexgeo-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount: ptr.To(int32(10)),
					VCPUCount:         ptr.To(int32(6)),
					FlexGeometry:      ptr.To(tc.stated),
				},
			}
			if err := apiClient.Create(ctx, cluster); err != nil {
				t.Fatalf("create: %v", err)
			}
			cleanup(t, apiClient, cluster)

			cluster.Spec.FlexGeometry = nil
			err := apiClient.Update(ctx, cluster)
			if tc.denied {
				expectDenied(t, err, "immutable")
				return
			}
			if err != nil {
				t.Fatalf("update refused, want it admitted: %v", err)
			}
			var stored simplyblockv1alpha2.StorageCluster
			if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cluster), &stored); err != nil {
				t.Fatalf("get: %v", err)
			}
			if stored.Spec.FlexGeometry == nil || *stored.Spec.FlexGeometry {
				t.Fatalf("flexGeometry = %v after an update that left it out, want false", stored.Spec.FlexGeometry)
			}
		})
	}
}

// The settings a StorageCluster freezes inside the block types it shares with
// a ClusterDeploymentConfig's template. The rules live on the StorageCluster
// rather than on the shared types, so that a draft nobody approved yet stays
// editable; this pins that the StorageCluster still refuses every one of them.
// It passed before the rules moved, which is its point: it guards the move.
func TestTheSharedBlocksStayFrozenOnAStorageCluster(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	withOpenShift := func() *simplyblockv1alpha2.StorageCluster {
		c := clusterWithBackup(nil)
		c.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{
			OpenShift: &simplyblockv1alpha2.OpenShiftSpec{MachineConfigPool: "infra"},
		}
		return c
	}
	withPodNetwork := func() *simplyblockv1alpha2.StorageCluster {
		c := clusterWithBackup(nil)
		c.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{
			Network: &simplyblockv1alpha2.StorageNetworkSpec{PodNetwork: true},
		}
		return c
	}

	for _, tc := range []struct {
		name   string
		create func() *simplyblockv1alpha2.StorageCluster
		mutate func(*simplyblockv1alpha2.StorageClusterSpec)
		denied bool
	}{
		{name: "moving the storage nodes off the pod network", create: withPodNetwork, denied: true,
			mutate: func(s *simplyblockv1alpha2.StorageClusterSpec) {
				s.StorageNodes.Network = &simplyblockv1alpha2.StorageNetworkSpec{SpdkOnHostNetwork: true}
			}},
		{name: "changing the machine config pool", create: withOpenShift, denied: true,
			mutate: func(s *simplyblockv1alpha2.StorageClusterSpec) {
				s.StorageNodes.OpenShift.MachineConfigPool = "storage"
			}},
		{name: "removing the machine config pool", create: withOpenShift, denied: true,
			mutate: func(s *simplyblockv1alpha2.StorageClusterSpec) { s.StorageNodes.OpenShift.MachineConfigPool = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := tc.create()
			if err := apiClient.Create(ctx, cluster); err != nil {
				t.Fatalf("create: %v", err)
			}
			cleanup(t, apiClient, cluster)
			tc.mutate(&cluster.Spec)
			err := apiClient.Update(ctx, cluster)
			switch {
			case tc.denied:
				expectDenied(t, err, "immutable")
			case err != nil:
				t.Fatalf("update refused, want it admitted: %v", err)
			}
		})
	}
}

func expectDenied(t *testing.T, err error, message string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected the apiserver to refuse the write (%q), but it was accepted", message)
	}
	if !strings.Contains(err.Error(), message) {
		t.Fatalf("refused for the wrong reason, want %q: %v", message, err)
	}
}

func cleanup(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
}
