// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Validation of the single-node seed rules compiled into the StorageCluster
// CRD schema, run against a real apiserver as cel_validation_test.go does.
//
// What a seed may be combined with mirrors what the control plane refuses
// (sbcli cluster_ops._validate_single_node_seed): a single-node cluster, sync
// replication, failure domains, multi-attach, and a stretched control plane.
// The rules are in the schema so that a wrong combination is refused at
// admission, with the reason, rather than as a 400 from the control plane on
// the cluster's first reconcile. The flag is fixed at creation, as it is on
// the control plane.

package cluster

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// seedCluster is a cluster declared a single-node seed, with the two required
// fields and nothing else, which mutate then changes.
func seedCluster(mutate func(*simplyblockv1alpha2.StorageClusterSpec)) *simplyblockv1alpha2.StorageCluster {
	spec := simplyblockv1alpha2.StorageClusterSpec{
		MaxSubsystemCount: ptr.To(int32(10)),
		VCPUCount:         ptr.To(int32(6)),
		SingleNodeSeed:    ptr.To(true),
	}
	if mutate != nil {
		mutate(&spec)
	}
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "cel-seed-", Namespace: "default"},
		Spec:       spec,
	}
}

// TestStorageClusterCELValidatesSingleNodeSeed covers every combination the
// control plane refuses a seed with, and the ones it accepts.
func TestStorageClusterCELValidatesSingleNodeSeed(t *testing.T) {
	apiClient := apiServer(t)
	const refused = "singleNodeSeed requires clusterMode Standard and cannot be combined with"

	for _, tc := range []struct {
		name       string
		start      *simplyblockv1alpha2.StorageCluster
		wantDenied string
	}{
		{name: "seed of unstated mode", start: seedCluster(nil)},
		{name: "seed on a standard cluster", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.ClusterMode = simplyblockv1alpha2.ClusterModeStandard
		})},
		{name: "seed with a 2+1 stripe", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.Stripe = &simplyblockv1alpha2.StripeSpec{DataChunks: ptr.To(int32(2)), ParityChunks: ptr.To(int32(1))}
		})},
		{name: "seed off beside sync replication", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.SingleNodeSeed = ptr.To(false)
			s.EnableSyncReplication = ptr.To(true)
		})},
		{name: "seed on a single-node cluster", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.ClusterMode = simplyblockv1alpha2.ClusterModeSingle
		}), wantDenied: refused},
		{name: "seed on a dual cluster", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.ClusterMode = simplyblockv1alpha2.ClusterModeDual
		}), wantDenied: refused},
		{name: "seed with sync replication", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.EnableSyncReplication = ptr.To(true)
		}), wantDenied: refused},
		{name: "seed with failure domains", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.EnableFailureDomains = ptr.To(true)
		}), wantDenied: refused},
		{name: "seed on a multi-attach cluster", start: multiAttachCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.SingleNodeSeed = ptr.To(true)
		}), wantDenied: refused},
		{name: "seed on a stretched cluster", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.EnableSyncReplication = ptr.To(true)
			s.Stretched = &simplyblockv1alpha2.StretchedSpec{
				Site: "a", PeerSite: "b", Role: simplyblockv1alpha2.StretchedRoleLeader,
			}
		}), wantDenied: refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := apiClient.Create(context.Background(), tc.start)
			if tc.wantDenied != "" {
				if err == nil {
					t.Fatal("expected the apiserver to reject the cluster, but it was accepted")
				}
				if !strings.Contains(err.Error(), tc.wantDenied) {
					t.Fatalf("rejected for the wrong reason: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected the apiserver to accept the cluster, got: %v", err)
			}
			_ = apiClient.Delete(context.Background(), tc.start)
		})
	}
}

// The seed declaration is fixed at creation: the control plane decides the
// activation's shape from it, and a cluster that is a seed stays one until it
// has grown, whatever the spec says later.
func TestStorageClusterCELFixesSingleNodeSeedAtCreation(t *testing.T) {
	apiClient := apiServer(t)
	ctx := context.Background()
	const fixed = "singleNodeSeed is fixed when the cluster is created"

	for _, tc := range []struct {
		name       string
		start      *simplyblockv1alpha2.StorageCluster
		edit       func(*simplyblockv1alpha2.StorageClusterSpec)
		wantDenied string
	}{
		{name: "a threshold of a seed moves", start: seedCluster(nil),
			edit: func(s *simplyblockv1alpha2.StorageClusterSpec) {
				s.WarningThreshold = &simplyblockv1alpha2.CapacityThresholdSpec{Capacity: ptr.To(int64(70))}
			}},
		{name: "seed cleared", start: seedCluster(nil),
			edit: func(s *simplyblockv1alpha2.StorageClusterSpec) {
				s.SingleNodeSeed = nil
			}, wantDenied: fixed},
		{name: "seed turned off", start: seedCluster(nil),
			edit: func(s *simplyblockv1alpha2.StorageClusterSpec) {
				s.SingleNodeSeed = ptr.To(false)
			}, wantDenied: fixed},
		{name: "seed added", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.SingleNodeSeed = nil
		}), edit: func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.SingleNodeSeed = ptr.To(true)
		}, wantDenied: fixed},
		{name: "seed stated off on a cluster created without", start: seedCluster(func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.SingleNodeSeed = nil
		}), edit: func(s *simplyblockv1alpha2.StorageClusterSpec) {
			s.SingleNodeSeed = ptr.To(false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := tc.start
			if err := apiClient.Create(ctx, cluster); err != nil {
				t.Fatalf("create: %v", err)
			}
			defer func() { _ = apiClient.Delete(ctx, cluster) }()
			tc.edit(&cluster.Spec)
			err := apiClient.Update(ctx, cluster)
			if tc.wantDenied != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantDenied) {
					t.Fatalf("update err = %v, want a refusal containing %q", err, tc.wantDenied)
				}
				return
			}
			if err != nil {
				t.Fatalf("update refused: %v", err)
			}
		})
	}
}
