// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The release check that every ControlPlane, SimplyblockDriver, and
// StorageCluster is in the operator's namespace (#204). The operator writes
// the DaemonSets, StatefulSets, and control-plane Deployments these objects
// deploy through a Role in its own namespace, so after the upgrade an object
// anywhere else keeps its workloads but can no longer have them changed. The
// check sits with the generic ones because it runs in the chart's pre-upgrade
// hook, before Helm replaces the operator's roles.

package releases

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
)

// IDWorkloadOwnersInNamespace is the check's identity.
const IDWorkloadOwnersInNamespace upgrade.ID = "release-workload-owners-in-namespace"

// workloadOwnersInOperatorNamespace lists the three kinds in every namespace,
// unlike the other generic checks, because what it looks for is precisely an
// object outside the operator's.
func workloadOwnersInOperatorNamespace(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
	finding := upgrade.Finding{
		Rule:     IDWorkloadOwnersInNamespace,
		Severity: upgrade.SeverityError,
		Summary:  fmt.Sprintf("an object whose workloads the operator deploys is outside the operator's namespace %s", s.Namespace),
		Detail: "the operator writes the workloads of a ControlPlane, a SimplyblockDriver, and a StorageCluster " +
			"only in its own namespace, so after the upgrade it can no longer reconcile the workloads of one elsewhere",
		Remediation: fmt.Sprintf("keep the current release until the object is in namespace %s; "+
			"a ControlPlane or StorageCluster holds data, so moving one is a planned migration and not an edit", s.Namespace),
	}

	lists := []struct {
		kind string
		list client.ObjectList
	}{
		{"control planes", &simplyblockv1alpha2.ControlPlaneList{}},
		{"CSI drivers", &simplyblockv1alpha2.SimplyblockDriverList{}},
		{"storage clusters", &simplyblockv1alpha2.StorageClusterList{}},
	}
	for _, l := range lists {
		if err := s.Client.List(ctx, l.list); err != nil {
			return nil, fmt.Errorf("list the %s: %w", l.kind, err)
		}
		items, err := meta.ExtractList(l.list)
		if err != nil {
			return nil, fmt.Errorf("read the %s: %w", l.kind, err)
		}
		for _, item := range items {
			object, ok := item.(client.Object)
			if !ok || object.GetNamespace() == s.Namespace {
				continue
			}
			finding.Objects = append(finding.Objects, s.Ref(object))
			finding.PerObject = append(finding.PerObject, "in namespace "+object.GetNamespace())
		}
	}
	return findingIfAny(finding), nil
}
