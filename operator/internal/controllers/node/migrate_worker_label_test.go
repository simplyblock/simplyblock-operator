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

	"k8s.io/apimachinery/pkg/util/validation"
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

// A worker's name comes from the cloud and can be longer than a label value.
// The label is then the name cut and given a digest, the value the node's
// devices are labeled with anyway: it still names one worker, where a label
// taken off would leave the node and its devices selected by no worker.
func TestAWorkerNameTooLongForALabelIsShortenedNotDropped(t *testing.T) {
	target := strings.Repeat("a-long-worker-name.", 4) + "example.internal"
	node := promotedWithWorkerLabel(t, target)

	got, there := node.Labels[simplyblockv1alpha2.DeviceLabelWorker]
	if !there {
		t.Fatalf("the node carries no worker label after moving to %s", target)
	}
	if got != labelValue(target) {
		t.Errorf("the node is labeled with worker %q, want %q", got, labelValue(target))
	}
	if errs := validation.IsValidLabelValue(got); len(errs) != 0 {
		t.Errorf("the worker label %q is no label value: %v", got, errs)
	}
}

// The devices of a migrated node are labeled from the node, so they name the
// worker it moved to, in the same spelling as the node's own label.
func TestTheDevicesOfAMigratedNodeNameItsNewWorker(t *testing.T) {
	for name, target := range map[string]string{
		"a name that fits":   opsTarget,
		"a name that is cut": strings.Repeat("a-long-worker-name.", 4) + "example.internal",
	} {
		t.Run(name, func(t *testing.T) {
			node := promotedWithWorkerLabel(t, target)

			labels := (&StorageDeviceReconciler{}).deviceLabels(node)
			if got := labels[simplyblockv1alpha2.DeviceLabelWorker]; got != labelValue(target) {
				t.Errorf("the devices are labeled with worker %q, want %q", got, labelValue(target))
			}
		})
	}
}
