// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Validation of the CEL rules compiled into the StorageCluster CRD for
// spec.backup's two credential spellings, run against a real apiserver like
// the rest of this package's CEL suite. The rules decide how a store's
// credentials may be stated: a Secret, or the AWS provider chain, never both
// and never neither, and never alongside the deprecated
// credentialsSecretRef.

package cluster

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func clusterWithBackup(store *simplyblockv1alpha2.BackupStoreSpec) *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "backup-", Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			MaxSubsystemCount: ptr.To(int32(10)),
			VCPUCount:         ptr.To(int32(6)),
			Backup:            store,
		},
	}
}

func TestBackupStoreCredentialsSourceRules(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name   string
		modify func(*simplyblockv1alpha2.BackupStoreSpec)
		reason string
	}{
		{
			name: "the deprecated credentialsSecretRef alone",
			modify: func(s *simplyblockv1alpha2.BackupStoreSpec) {
				//nolint:staticcheck // SA1019: exercising the deprecated field's own admission rule
				s.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "creds"}
			},
		},
		{
			name: "credentials naming Secret with a secretRef",
			modify: func(s *simplyblockv1alpha2.BackupStoreSpec) {
				s.Credentials = &simplyblockv1alpha2.BackupCredentials{
					Source:    simplyblockv1alpha2.BackupCredentialsSourceSecret,
					SecretRef: &corev1.LocalObjectReference{Name: "creds"},
				}
			},
		},
		{
			name: "credentials naming ProviderChain with no secretRef",
			modify: func(s *simplyblockv1alpha2.BackupStoreSpec) {
				s.Credentials = &simplyblockv1alpha2.BackupCredentials{
					Source: simplyblockv1alpha2.BackupCredentialsSourceProviderChain,
				}
			},
		},
		{
			name:   "neither credentials nor credentialsSecretRef",
			modify: func(*simplyblockv1alpha2.BackupStoreSpec) {},
			reason: "one of credentials and the deprecated credentialsSecretRef must be set",
		},
		{
			name: "both credentials and credentialsSecretRef",
			modify: func(s *simplyblockv1alpha2.BackupStoreSpec) {
				//nolint:staticcheck // SA1019: exercising the deprecated field's own admission rule
				s.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "creds"}
				s.Credentials = &simplyblockv1alpha2.BackupCredentials{
					Source: simplyblockv1alpha2.BackupCredentialsSourceProviderChain,
				}
			},
			reason: "credentials and the deprecated credentialsSecretRef are exclusive",
		},
		{
			name: "Secret with no secretRef",
			modify: func(s *simplyblockv1alpha2.BackupStoreSpec) {
				s.Credentials = &simplyblockv1alpha2.BackupCredentials{
					Source: simplyblockv1alpha2.BackupCredentialsSourceSecret,
				}
			},
			reason: "source: Secret requires secretRef",
		},
		{
			name: "ProviderChain with a secretRef",
			modify: func(s *simplyblockv1alpha2.BackupStoreSpec) {
				s.Credentials = &simplyblockv1alpha2.BackupCredentials{
					Source:    simplyblockv1alpha2.BackupCredentialsSourceProviderChain,
					SecretRef: &corev1.LocalObjectReference{Name: "creds"},
				}
			},
			reason: "source: ProviderChain forbids secretRef",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &simplyblockv1alpha2.BackupStoreSpec{
				Endpoint: "https://s3.example.com",
				Bucket:   "backups",
			}
			tc.modify(store)
			err := create(t, apiClient, clusterWithBackup(store))
			if tc.reason == "" {
				wantAccepted(t, err)
				return
			}
			wantRejected(t, err, tc.reason)
		})
	}
}

// A CA bundle verifies a TLS endpoint's certificate, so it is refused on a
// plaintext endpoint, where it would never be used.
func TestBackupStoreCABundleNeedsHTTPS(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		endpoint string
		reason   string
	}{
		{endpoint: "https://s3.internal.example:9000"},
		{endpoint: "http://s3.internal.example:9000", reason: "caBundleSecretRef requires an https endpoint"},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			store := &simplyblockv1alpha2.BackupStoreSpec{
				Endpoint:          tc.endpoint,
				Bucket:            "backups",
				CABundleSecretRef: &corev1.LocalObjectReference{Name: "s3-ca"},
				Credentials: &simplyblockv1alpha2.BackupCredentials{
					Source: simplyblockv1alpha2.BackupCredentialsSourceProviderChain,
				},
			}
			err := create(t, apiClient, clusterWithBackup(store))
			if tc.reason == "" {
				wantAccepted(t, err)
				return
			}
			wantRejected(t, err, tc.reason)
		})
	}
}

func TestBackupStoreCABundleNeedsASecretName(t *testing.T) {
	apiClient := apiServer(t)
	store := &simplyblockv1alpha2.BackupStoreSpec{
		Endpoint:          "https://s3.internal.example:9000",
		Bucket:            "backups",
		CABundleSecretRef: &corev1.LocalObjectReference{},
		Credentials: &simplyblockv1alpha2.BackupCredentials{
			Source: simplyblockv1alpha2.BackupCredentialsSourceProviderChain,
		},
	}
	wantRejected(t, create(t, apiClient, clusterWithBackup(store)), "caBundleSecretRef.name is required")
}

// TestStorageClusterBackupCannotBeClearedOnceSet pins spec.backup's one CEL
// rule: a cluster created without a store gains one by acquiring the field,
// which is the once-set transition this is for, and the field can then never
// be cleared back to none. Changing its *content* once set is a different
// question -- whether the control plane has already accepted it, a fact CEL
// cannot reach -- and is refused by the StorageCluster validating webhook
// instead (storagecluster_backupconfig_validator_test.go in internal/webhook),
// not by a rule on this type, so a content change is admitted by the
// apiserver alone here.
func TestStorageClusterBackupCannotBeClearedOnceSet(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()

	cluster := clusterWithBackup(nil)
	if err := apiClient.Create(ctx, cluster); err != nil {
		t.Fatalf("creating the cluster: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cluster) })

	// Filling it in later is the case the rule allows.
	cluster.Spec.Backup = &simplyblockv1alpha2.BackupStoreSpec{
		Endpoint: "https://s3.example.com",
		Bucket:   "backups",
		Credentials: &simplyblockv1alpha2.BackupCredentials{
			Source:    simplyblockv1alpha2.BackupCredentialsSourceSecret,
			SecretRef: &corev1.LocalObjectReference{Name: "creds"},
		},
	}
	if err := apiClient.Update(ctx, cluster); err != nil {
		t.Fatalf("a first assignment of spec.backup should be accepted, got: %v", err)
	}

	for name, tc := range map[string]struct {
		mutate func(*simplyblockv1alpha2.StorageCluster)
		reason string
	}{
		"changing the bucket": {
			mutate: func(c *simplyblockv1alpha2.StorageCluster) { c.Spec.Backup.Bucket = "other-bucket" },
		},
		"changing the endpoint": {
			mutate: func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.Backup.Endpoint = "https://s3.elsewhere.com"
			},
		},
		"clearing the block": {
			mutate: func(c *simplyblockv1alpha2.StorageCluster) { c.Spec.Backup = nil },
			reason: "spec.backup cannot be cleared once set",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var stored simplyblockv1alpha2.StorageCluster
			if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cluster), &stored); err != nil {
				t.Fatalf("reading the cluster back: %v", err)
			}
			tc.mutate(&stored)
			err := apiClient.Update(ctx, &stored)
			if tc.reason == "" {
				wantAccepted(t, err)
				return
			}
			wantRejected(t, err, tc.reason)
		})
	}
}
