// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Validation of the pNFS pool rules compiled into the StoragePool CRD schema,
// run against a real apiserver the way stripe_cel_test.go runs the striping
// rules. A pool whose volumeDefaults.filesystem is pnfs provisions pNFS
// exports, and each rule refuses a setting with which the pool is created fine
// but whose claims then never bind: the CSI driver refuses a striped or a
// client-side compressed or deduplicated pNFS claim, and the metadata server
// cannot authenticate to a volume of a pool that restricts allowedNodes.

package pool

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestPNFSPoolRulesInTheSchema(t *testing.T) {
	if err := simplyblockv1alpha2.AddToScheme(scheme.Scheme); err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: envtestAssets(),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting the test apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	apiClient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	newPNFSPool := func(mutate func(*simplyblockv1alpha2.StoragePoolSpec)) *simplyblockv1alpha2.StoragePool {
		spec := simplyblockv1alpha2.StoragePoolSpec{
			ClusterRef:     testCluster,
			VolumeDefaults: &simplyblockv1alpha2.VolumeDefaults{Filesystem: fsTypePNFS},
		}
		if mutate != nil {
			mutate(&spec)
		}
		return &simplyblockv1alpha2.StoragePool{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "pnfs-", Namespace: "default"},
			Spec:       spec,
		}
	}

	t.Run("on create", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*simplyblockv1alpha2.StoragePoolSpec)
			denial string
		}{
			{name: "a pNFS pool"},
			{name: "a pNFS pool for buckets, binding Immediate", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.StorageClass = &simplyblockv1alpha2.PoolStorageClass{VolumeBindingMode: storagev1.VolumeBindingImmediate}
			}},
			{name: "a pNFS pool for pods, waiting for its first consumer", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.StorageClass = &simplyblockv1alpha2.PoolStorageClass{
					VolumeBindingMode: storagev1.VolumeBindingWaitForFirstConsumer}
			}},
			{name: "a pNFS pool with a width of 1", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults.StripeWidth = ptr.To[int32](1)
			}},
			{name: "a pNFS pool stating client-side compression and deduplication off", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults.EnableClientCompression = ptr.To(false)
				s.VolumeDefaults.EnableClientDeduplication = ptr.To(false)
			}},
			{name: "a pNFS pool with DHCHAP and no allowed nodes", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults.EnableDHCHAP = ptr.To(true)
			}},
			{name: "a block pool with client-side compression and allowed nodes", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{
					Filesystem:              "xfs",
					EnableClientCompression: ptr.To(true),
					EnableDHCHAP:            ptr.To(true),
				}
				s.AllowedNodes = []string{"worker-1"}
			}},

			{name: "a striped pNFS pool", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults.StripeWidth = ptr.To[int32](2)
			}, denial: "a pNFS pool (filesystem: pnfs) cannot be striped"},
			{name: "a pNFS pool with client-side compression", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults.EnableClientCompression = ptr.To(true)
			}, denial: "a pNFS pool (filesystem: pnfs) cannot use client-side compression or deduplication"},
			{name: "a pNFS pool with client-side deduplication", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults.EnableClientDeduplication = ptr.To(true)
			}, denial: "a pNFS pool (filesystem: pnfs) cannot use client-side compression or deduplication"},
			{name: "a pNFS pool with allowed nodes", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults.EnableDHCHAP = ptr.To(true)
				s.AllowedNodes = []string{"worker-1"}
			}, denial: "a pNFS pool (volumeDefaults.filesystem: pnfs) cannot restrict allowedNodes"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := apiClient.Create(ctx, newPNFSPool(tc.mutate))
				switch {
				case tc.denial != "" && err == nil:
					t.Fatal("expected the apiserver to reject the pool, but it was accepted")
				case tc.denial != "" && !strings.Contains(err.Error(), tc.denial):
					t.Fatalf("rejected for the wrong reason: %v", err)
				case tc.denial == "" && err != nil:
					t.Fatalf("expected the apiserver to accept the pool, got: %v", err)
				}
			})
		}
	})

	// allowedNodes is the one rule's field that can change after creation;
	// volumeDefaults is immutable once set.
	t.Run("allowed nodes added to a pNFS pool", func(t *testing.T) {
		pool := newPNFSPool(func(s *simplyblockv1alpha2.StoragePoolSpec) {
			s.VolumeDefaults.EnableDHCHAP = ptr.To(true)
		})
		if err := apiClient.Create(ctx, pool); err != nil {
			t.Fatalf("creating the pool: %v", err)
		}
		pool.Spec.AllowedNodes = []string{"worker-1"}
		err := apiClient.Update(ctx, pool)
		switch {
		case err == nil:
			t.Fatal("expected the apiserver to reject the change, but it was accepted")
		case !strings.Contains(err.Error(), "cannot restrict allowedNodes"):
			t.Fatalf("rejected for the wrong reason: %v", err)
		}
	})
}
