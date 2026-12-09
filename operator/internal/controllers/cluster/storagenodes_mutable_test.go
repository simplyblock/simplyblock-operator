// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The storageNodes fields that a running cluster has to take an edit to, run
// against a real apiserver. Each one is an operational knob, not a statement
// about on-disk or on-wire layout: an image pin moves the fleet to a release,
// and a toleration, a resource sizing, or the provisioning budget is adjusted
// after a rollout. An immutability rule on any of them would refuse that edit
// for the cluster's whole lifetime.

package cluster

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestTheStorageNodesKnobsTakeAnEditOnARunningCluster(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name    string
		initial func(*simplyblockv1alpha2.StorageNodesSpec)
		edit    func(*simplyblockv1alpha2.StorageNodesSpec)
	}{
		{
			name:    "a pinned image moves to a new release",
			initial: func(s *simplyblockv1alpha2.StorageNodesSpec) { s.Image = "registry.example/node:26.4.0" },
			edit:    func(s *simplyblockv1alpha2.StorageNodesSpec) { s.Image = "registry.example/node:26.4.1" },
		},
		{
			name:    "a pinned image is dropped for the ControlPlane's",
			initial: func(s *simplyblockv1alpha2.StorageNodesSpec) { s.Image = "registry.example/node:26.4.0" },
			edit:    func(s *simplyblockv1alpha2.StorageNodesSpec) { s.Image = "" },
		},
		{
			name: "an unpinned cluster pins an image",
			edit: func(s *simplyblockv1alpha2.StorageNodesSpec) { s.Image = "registry.example/node:26.4.1" },
		},
		{
			name: "a worker tainted later is tolerated",
			initial: func(s *simplyblockv1alpha2.StorageNodesSpec) {
				s.Tolerations = []corev1.Toleration{{Key: "storage", Operator: corev1.TolerationOpExists}}
			},
			edit: func(s *simplyblockv1alpha2.StorageNodesSpec) {
				s.Tolerations = append(s.Tolerations, corev1.Toleration{Key: "gpu", Operator: corev1.TolerationOpExists})
			},
		},
		{
			name: "the storage-node container is resized",
			edit: func(s *simplyblockv1alpha2.StorageNodesSpec) {
				s.ContainerResources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}
			},
		},
		{
			name: "the init container is resized",
			edit: func(s *simplyblockv1alpha2.StorageNodesSpec) {
				s.InitContainerResources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}
			},
		},
		{
			name: "the provisioning budget is raised after a stuck rollout",
			edit: func(s *simplyblockv1alpha2.StorageNodesSpec) { s.NodeProvisioningBudget = ptr.To(int32(3)) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &simplyblockv1alpha2.StorageCluster{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "knobs-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageClusterSpec{
					MaxSubsystemCount: ptr.To(int32(10)),
					VCPUCount:         ptr.To(int32(6)),
					StorageNodes:      &simplyblockv1alpha2.StorageNodesSpec{},
				},
			}
			if tc.initial != nil {
				tc.initial(cluster.Spec.StorageNodes)
			}
			if err := apiClient.Create(context.Background(), cluster); err != nil {
				t.Fatalf("creating: %v", err)
			}
			defer func() { _ = apiClient.Delete(context.Background(), cluster) }()
			tc.edit(cluster.Spec.StorageNodes)
			if err := apiClient.Update(context.Background(), cluster); err != nil {
				t.Fatalf("the edit was refused: %v", err)
			}
		})
	}
}
