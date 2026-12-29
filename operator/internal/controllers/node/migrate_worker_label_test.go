// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The worker label of a node that a migration moved.
//
// A StorageNode is created with storage.simplyblock.io/worker naming its
// worker, and the label is copied onto the node's devices, where it is what a
// selector for "the devices in this machine" matches. The migration re-pointed
// spec.workerNode and left the label, so the node and its devices went on
// naming the machine they had left.

package node

import (
	"context"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// promotedWithWorkerLabel runs the promote of a relocation to target over a
// node labeled with the worker it is leaving, and returns the node afterward.
func promotedWithWorkerLabel(t *testing.T, target string) *simplyblockv1alpha2.StorageNode {
	t.Helper()
	api := aControlPlane()
	r, apiClient := anOpsWorld(t, api, aWorker(target, true))
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}

	var node simplyblockv1alpha2.StorageNode
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Labels = map[string]string{simplyblockv1alpha2.DeviceLabelWorker: opsWorker, "kept": "as-it-is"}
	if err := apiClient.Patch(context.Background(), &node, patch); err != nil {
		t.Fatalf("labeling the node: %v", err)
	}

	ops := aRelocation()
	ops.Spec.Migrate.TargetWorkerNode = target
	if done, err := performing(t, r, ops, stepPromoting); err != nil || !done {
		t.Fatalf("promoting: done=%v err=%v", done, err)
	}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	if node.Spec.WorkerNode != target {
		t.Fatalf("the node names worker %q, want %q", node.Spec.WorkerNode, target)
	}
	if node.Labels["kept"] != "as-it-is" {
		t.Errorf("the node's other labels are %v, want them as they were", node.Labels)
	}
	return &node
}

// Regression: simplyblock-operator#1337, from the review of #1329.
func TestTheWorkerLabelFollowsAMigratedNode(t *testing.T) {
	node := promotedWithWorkerLabel(t, opsTarget)

	if got := node.Labels[simplyblockv1alpha2.DeviceLabelWorker]; got != opsTarget {
		t.Errorf("the node is labeled with worker %q after moving to %s", got, opsTarget)
	}
}

// A worker whose name is no label value cannot be written as one, and the
// re-point is what records that the promote landed: it must not fail on the
// label. The label is taken off, because a label that is absent selects
// nothing and one naming the old worker selects the wrong devices.
func TestAWorkerNameThatIsNoLabelValueLeavesNoStaleWorkerLabel(t *testing.T) {
	target := strings.Repeat("a-long-worker-name.", 4) + "example.internal"
	node := promotedWithWorkerLabel(t, target)

	if got, there := node.Labels[simplyblockv1alpha2.DeviceLabelWorker]; there {
		t.Errorf("the node is labeled with worker %q after moving to a worker no label can name", got)
	}
}
