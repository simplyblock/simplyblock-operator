// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The fold of the deprecated spec.config.pcieAllowList into
// spec.config.deviceNames. It lives with the StorageNode controller because the
// operator is the one writer of both fields, and it goes when the allow list
// leaves the API.

package node

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// foldAllowList moves the node's allow list into its device names and clears
// it, so the selection survives the field's removal. The allow list leads the
// merged list, which keeps the rendered PCI_ALLOWED the same text it was.
//
// A logical-block cluster is skipped: its device names are paths, and PCI
// addresses among them would mix the two classes the webhook keeps apart. A
// cluster the node outlived is skipped too, since its class is unknown.
func (r *StorageNodeReconciler) foldAllowList(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster,
) error {
	allow := node.Spec.Config.PcieAllowList //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	if len(allow) == 0 || cluster == nil ||
		cluster.Spec.DeviceClass == simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock {
		return nil
	}
	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	node.Spec.Config.DeviceNames = mergePCIAddresses(slices.Clone(allow), node.Spec.Config.DeviceNames)
	node.Spec.Config.PcieAllowList = nil //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	if err := r.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("fold node %s's pcieAllowList into deviceNames: %w", node.Name, err)
	}
	r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "AllowListFolded", "FoldAllowList",
		"moved the deprecated spec.config.pcieAllowList %v into spec.config.deviceNames", allow)
	return nil
}
