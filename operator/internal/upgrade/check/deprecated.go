// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The StorageNode fields v26.4 keeps for one release and then removes:
// spdkSystemMemory and the four device selectors (pcieAllowList, pcieDenyList,
// pcieModel, driveSizeRange). The check lists every StorageNode and
// StorageNodeSet that sets one, so the objects that rely on them are known
// before the release that removes them.
//
// It warns and does not block. A node's own values reach its v1alpha2 fields
// and are still applied: the allow list is folded into deviceNames, and the
// rest are rendered and reported by a Deprecated condition. A StorageNodeSet's
// values are fleet defaults that the migration does not carry onto the nodes,
// which the finding says.

package check

import (
	"context"
	"fmt"
	"strings"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/retired"
)

// IDDeprecatedFields is the check's identity.
const IDDeprecatedFields upgrade.ID = "deprecated-node-fields"

// DeprecatedFields returns the check.
func DeprecatedFields() upgrade.Check {
	return upgrade.CheckFunc{
		RuleID:  IDDeprecatedFields,
		Summary: "lists the StorageNodes and StorageNodeSets that set a field removed after v26.4",
		RunIn:   everyStage,
		Fn: func(_ context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
			nodes := upgrade.Typed[*simplyblockv1alpha1.StorageNode](s.Graph, gvkOf("StorageNode"))
			sets := upgrade.Typed[*retired.StorageNodeSet](s.Graph, gvkOf("StorageNodeSet"))
			s.Report.Work(len(nodes) + len(sets))

			var findings upgrade.Findings
			for _, node := range nodes {
				s.Report.Item(node.Name)
				if node.Spec.Overrides == nil {
					continue
				}
				o := node.Spec.Overrides
				fields := setFields("spec.overrides.", o.SpdkSystemMemory, o.PcieAllowList, o.PcieDenyList, o.PcieModel, o.DriveSizeRange)
				if len(fields) == 0 {
					continue
				}
				findings = append(findings, upgrade.Finding{
					Rule:      IDDeprecatedFields,
					Severity:  upgrade.SeverityWarning,
					Objects:   []upgrade.ObjectRef{s.Ref(node)},
					PerObject: []string{strings.Join(fields, ", ")},
					Summary:   fmt.Sprintf("%s sets fields deprecated in v26.4", s.Ref(node)),
					Detail: "the node keeps them in v1alpha2 and the operator still applies them: " +
						"pcieAllowList is folded into deviceNames, and the rest are rendered and " +
						"reported by the node's Deprecated condition until the next release removes them",
					Remediation: "state the node's devices in deviceNames, and drop the filters and " +
						"spdkSystemMemory before the release after v26.4",
				})
			}
			for _, set := range sets {
				s.Report.Item(set.Name)
				sp := set.Spec
				fields := setFields("spec.", sp.SpdkSystemMemory, sp.PcieAllowList, sp.PcieDenyList, sp.PcieModel, sp.DriveSizeRange)
				if len(fields) == 0 {
					continue
				}
				findings = append(findings, upgrade.Finding{
					Rule:      IDDeprecatedFields,
					Severity:  upgrade.SeverityWarning,
					Objects:   []upgrade.ObjectRef{s.Ref(set)},
					PerObject: []string{strings.Join(fields, ", ")},
					Summary:   fmt.Sprintf("%s sets fleet-wide device selectors or SPDK memory", s.Ref(set)),
					Detail: "the StorageNodeSet retires with the migration, and its fleet-wide values " +
						"are not carried onto the nodes; a node keeps only what its own overrides set",
					Remediation: "copy the values the nodes rely on into each node's spec.overrides " +
						"before the migration",
				})
			}
			return findings, nil
		},
	}
}

// setFields names the deprecated fields that are set, under prefix.
func setFields(prefix, memory string, allow, deny []string, model, sizes string) []string {
	var fields []string
	if memory != "" {
		fields = append(fields, prefix+"spdkSystemMemory")
	}
	if len(allow) > 0 {
		fields = append(fields, prefix+"pcieAllowList")
	}
	if len(deny) > 0 {
		fields = append(fields, prefix+"pcieDenyList")
	}
	if model != "" {
		fields = append(fields, prefix+"pcieModel")
	}
	if sizes != "" {
		fields = append(fields, prefix+"driveSizeRange")
	}
	return fields
}
