// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The worker label of a node at its creation.
//
// A worker's name comes from the cloud and can be longer than the 63 bytes a
// label value allows. Written as it is, the API server refuses the whole
// StorageNode, so a growth onto such a worker never creates its node.

package deployment

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// Found in the review of simplyblock-operator#1339.
func TestANodeIsCreatedWithAWorkerLabelThatFits(t *testing.T) {
	config := aDocument(func(*simplyblockv1alpha2.ClusterDeploymentConfig) {})
	cluster := aCluster(nil)
	r := reconcilerFor(t)

	for name, worker := range map[string]string{
		"a name that fits":   "worker-1",
		"a name that is cut": strings.Repeat("a-long-worker-name.", 4) + "example.internal",
	} {
		t.Run(name, func(t *testing.T) {
			node := r.buildNode(config, cluster,
				config.Spec.NodeSets[0], config.Spec.NodeSets[0].Groups[0], worker, 0)

			got := node.Labels[simplyblockv1alpha2.DeviceLabelWorker]
			if errs := validation.IsValidLabelValue(got); got == "" || len(errs) != 0 {
				t.Errorf("the node is created with worker label %q: %v", got, errs)
			}
			if len(worker) <= validation.LabelValueMaxLength && got != worker {
				t.Errorf("the worker label is %q, want the name %q as it is", got, worker)
			}
			if node.Spec.WorkerNode != worker {
				t.Errorf("the node names worker %q, want %q", node.Spec.WorkerNode, worker)
			}
		})
	}
}
