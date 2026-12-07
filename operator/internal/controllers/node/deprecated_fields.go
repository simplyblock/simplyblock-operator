// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The report of the deprecated StorageNode fields: a Deprecated condition that
// names every one the spec still sets, and a Warning event when it turns True.
// The fields are removed in the next release, and this is how a node that
// relies on one is found before then. It goes with the fields.

package node

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// ConditionDeprecated is True while the node sets a deprecated field.
const ConditionDeprecated = "Deprecated"

// deprecatedFieldsOf names the deprecated fields the node's spec sets.
func deprecatedFieldsOf(config *simplyblockv1alpha2.StorageNodeConfig) []string {
	var fields []string
	if config.SpdkSystemMemory != "" { //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
		fields = append(fields, "spec.config.spdkSystemMemory")
	}
	if len(config.PcieAllowList) > 0 { //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
		fields = append(fields, "spec.config.pcieAllowList")
	}
	if len(config.PcieDenyList) > 0 { //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
		fields = append(fields, "spec.config.pcieDenyList")
	}
	if config.PcieModel != "" { //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
		fields = append(fields, "spec.config.pcieModel")
	}
	if config.DriveSizeRange != "" { //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
		fields = append(fields, "spec.config.driveSizeRange")
	}
	return fields
}

// reportDeprecated sets or clears the Deprecated condition. It patches only the
// conditions, and only when they change, so it neither marks a generation
// observed that the rest of the pass has not acted on nor writes on every pass.
func (r *StorageNodeReconciler) reportDeprecated(ctx context.Context, node *simplyblockv1alpha2.StorageNode) error {
	fields := deprecatedFieldsOf(&node.Spec.Config)
	before := meta.FindStatusCondition(node.Status.Conditions, ConditionDeprecated)

	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	var message string
	if len(fields) == 0 {
		if before == nil {
			return nil
		}
		meta.RemoveStatusCondition(&node.Status.Conditions, ConditionDeprecated)
	} else {
		message = fmt.Sprintf("%s %s deprecated and removed in the next release; "+
			"until then the operator still applies %s",
			strings.Join(fields, ", "), plural(len(fields), "is", "are"), plural(len(fields), "it", "them"))
		if before != nil && before.Status == metav1.ConditionTrue && before.Message == message {
			return nil
		}
		meta.SetStatusCondition(&node.Status.Conditions, metav1.Condition{
			Type: ConditionDeprecated, Status: metav1.ConditionTrue, Reason: DeprecatedFields,
			Message: message, ObservedGeneration: node.Generation,
		})
	}
	if err := r.Status().Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("report node %s's deprecated fields: %w", node.Name, err)
	}
	if message != "" && (before == nil || before.Status != metav1.ConditionTrue) {
		r.emit(node, corev1.EventTypeWarning, DeprecatedFields, message)
	}
	return nil
}
