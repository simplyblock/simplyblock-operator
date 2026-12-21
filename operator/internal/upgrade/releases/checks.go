// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The checks every release upgrade runs before it changes anything: the
// deployment is healthy, nothing is in flight, and it does not still store the
// v1alpha1 API (design-release-upgrade.md §6.5, step 1). A release module adds
// its own beside them. They live apart from the rollout's steps because they
// read and never write.

package releases

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/crds"
)

// The identities of the generic checks, which a report names and --skip takes.
const (
	IDClustersHealthy   upgrade.ID = "release-clusters-healthy"
	IDNodesOnline       upgrade.ID = "release-nodes-online"
	IDNothingInFlight   upgrade.ID = "release-nothing-in-flight"
	IDNoV1Alpha1Storage upgrade.ID = "release-no-v1alpha1-storage"
)

// prepareCheck is a check of the prepare stage, which is where every release
// check runs: before the upgrade has changed anything.
type prepareCheck struct {
	id          upgrade.ID
	description string
	check       func(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error)
}

func (c prepareCheck) ID() upgrade.ID          { return c.id }
func (c prepareCheck) Description() string     { return c.description }
func (c prepareCheck) Stages() []upgrade.Stage { return []upgrade.Stage{upgrade.StageReleasePrepare} }
func (c prepareCheck) Check(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
	return c.check(ctx, s)
}

// NewCheck is a check of the prepare stage, for a release module to declare.
func NewCheck(
	id upgrade.ID, description string,
	check func(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error),
) upgrade.Check {
	return prepareCheck{id: id, description: description, check: check}
}

// genericChecks are the checks every release upgrade runs.
func genericChecks() []upgrade.Check {
	return []upgrade.Check{
		NewCheck(IDClustersHealthy,
			"refuses an upgrade while a storage cluster is not online, because a cluster already absorbing a failure should not also absorb an upgrade",
			clustersHealthy),
		NewCheck(IDNodesOnline,
			"refuses an upgrade while a storage node is not online, because the rolling restart needs every peer online",
			nodesOnline),
		NewCheck(IDNothingInFlight,
			"refuses an upgrade while a cluster, node, or control-plane operation is running, because the upgrade restarts what it is driving",
			nothingInFlight),
		NewCheck(IDNoV1Alpha1Storage,
			"refuses an upgrade of a deployment that still stores the v1alpha1 API, which the API migration moves first",
			noV1Alpha1Storage),
		NewCheck(IDNoRetiredObjects,
			"refuses an upgrade while a BackupPolicy, or an unfinished BackupRestore, BackupImport, or VolumeMigration, remains: the target operator reconciles none of them",
			noRetiredObjects),
		NewCheck(IDWorkloadOwnersInNamespace,
			"refuses an upgrade while a control plane, CSI driver, or storage cluster is outside the operator's namespace, where the operator can no longer write its workloads",
			workloadOwnersInOperatorNamespace),
		NewCheck(IDDefaultChanges,
			"refuses an upgrade that changes a chart default the release does not set, and reports the image defaults it moves",
			defaultChanges),
	}
}

func clustersHealthy(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
	var list simplyblockv1alpha2.StorageClusterList
	if err := s.Client.List(ctx, &list, client.InNamespace(s.Namespace)); err != nil {
		return nil, fmt.Errorf("list the storage clusters: %w", err)
	}
	finding := upgrade.Finding{
		Rule:        IDClustersHealthy,
		Severity:    upgrade.SeverityError,
		Summary:     "a storage cluster is not online",
		Remediation: "let the cluster return to Online, or finish what it is doing, and run the upgrade again",
	}
	for i := range list.Items {
		cluster := &list.Items[i]
		if cluster.Status.Phase != simplyblockv1alpha2.StorageClusterPhaseOnline {
			finding.Objects = append(finding.Objects, s.Ref(cluster))
			finding.PerObject = append(finding.PerObject, fmt.Sprintf("phase %s", cluster.Status.Phase))
		}
	}
	return findingIfAny(finding), nil
}

func nodesOnline(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
	var list simplyblockv1alpha2.StorageNodeList
	if err := s.Client.List(ctx, &list, client.InNamespace(s.Namespace)); err != nil {
		return nil, fmt.Errorf("list the storage nodes: %w", err)
	}
	finding := upgrade.Finding{
		Rule:        IDNodesOnline,
		Severity:    upgrade.SeverityError,
		Summary:     "a storage node is not online",
		Remediation: "bring the node back online, or remove it, and run the upgrade again",
	}
	for i := range list.Items {
		node := &list.Items[i]
		switch node.Status.Phase {
		case simplyblockv1alpha2.StorageNodePhaseOnline, simplyblockv1alpha2.StorageNodePhaseRemoved:
			continue
		}
		finding.Objects = append(finding.Objects, s.Ref(node))
		finding.PerObject = append(finding.PerObject, fmt.Sprintf("phase %s", node.Status.Phase))
	}
	return findingIfAny(finding), nil
}

func nothingInFlight(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
	finding := upgrade.Finding{
		Rule:        IDNothingInFlight,
		Severity:    upgrade.SeverityError,
		Summary:     "an operation is running",
		Remediation: "wait for the operation to finish, or abort it, and run the upgrade again",
	}

	var clusterOps simplyblockv1alpha2.StorageClusterOpsList
	if err := s.Client.List(ctx, &clusterOps, client.InNamespace(s.Namespace)); err != nil {
		return nil, fmt.Errorf("list the cluster operations: %w", err)
	}
	for i := range clusterOps.Items {
		ops := &clusterOps.Items[i]
		if ops.Status.Phase == simplyblockv1alpha2.StorageClusterOpsPhasePending ||
			ops.Status.Phase == simplyblockv1alpha2.StorageClusterOpsPhaseRunning {
			finding.Objects = append(finding.Objects, s.Ref(ops))
			finding.PerObject = append(finding.PerObject, fmt.Sprintf("%s, %s", ops.Spec.Action, ops.Status.Phase))
		}
	}

	var nodeOps simplyblockv1alpha2.StorageNodeOpsList
	if err := s.Client.List(ctx, &nodeOps, client.InNamespace(s.Namespace)); err != nil {
		return nil, fmt.Errorf("list the node operations: %w", err)
	}
	for i := range nodeOps.Items {
		ops := &nodeOps.Items[i]
		if ops.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhasePending ||
			ops.Status.Phase == simplyblockv1alpha2.StorageNodeOpsPhaseRunning {
			finding.Objects = append(finding.Objects, s.Ref(ops))
			finding.PerObject = append(finding.PerObject, fmt.Sprintf("%s, %s", ops.Spec.Action, ops.Status.Phase))
		}
	}

	var cpOps simplyblockv1alpha2.ControlPlaneOpsList
	if err := s.Client.List(ctx, &cpOps, client.InNamespace(s.Namespace)); err != nil {
		return nil, fmt.Errorf("list the control-plane operations: %w", err)
	}
	for i := range cpOps.Items {
		ops := &cpOps.Items[i]
		if ops.Status.Phase == simplyblockv1alpha2.ControlPlaneOpsPhasePending ||
			ops.Status.Phase == simplyblockv1alpha2.ControlPlaneOpsPhaseRunning {
			finding.Objects = append(finding.Objects, s.Ref(ops))
			finding.PerObject = append(finding.PerObject, fmt.Sprintf("%s, %s", ops.Spec.Action, ops.Status.Phase))
		}
	}
	return findingIfAny(finding), nil
}

// noV1Alpha1Storage refuses a deployment that still stores anything at
// v1alpha1, which every release module assumes it does not.
//
// Two states say so. A StorageCluster CRD whose storage version is v1alpha1 is
// a deployment the API migration has not reached. A converting CRD that stores
// v1alpha2 and still lists v1alpha1 among its stored versions is one the
// migration reached and whose storage rewrite (design-api-upgrade.md §24) has
// not finished: objects are still encoded at v1alpha1, and the single-version
// CRD this upgrade applies is refused over them.
func noV1Alpha1Storage(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
	finding := upgrade.Finding{
		Rule:        IDNoV1Alpha1Storage,
		Severity:    upgrade.SeverityError,
		Summary:     "the deployment still stores the v1alpha1 API",
		Remediation: "run simplyblock-upgrade upgrade and migrate first, then the release upgrade",
	}
	converting, err := crds.LoadConverting()
	if err != nil {
		return nil, err
	}
	for _, definition := range converting {
		if definition.Shape() != crds.ShapeConverting {
			continue
		}
		name := definition.Name()
		var crd apiextensionsv1.CustomResourceDefinition
		err := s.Client.Get(ctx, client.ObjectKey{Name: name}, &crd)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read the %s CRD: %w", name, err)
		}
		for _, version := range crd.Spec.Versions {
			if version.Storage && version.Name == "v1alpha1" {
				return upgrade.Findings{finding}, nil
			}
		}
		if slices.Contains(crd.Status.StoredVersions, "v1alpha1") {
			finding.Summary = "objects are still stored at v1alpha1, so their storage rewrite has not finished"
			finding.Remediation = "run simplyblock-upgrade migrate again, whose rewrite-storage-versions step " +
				"rewrites them, then the release upgrade"
			finding.Objects = append(finding.Objects, upgrade.ObjectRef{GVK: crdGVK, Name: name})
			finding.PerObject = append(finding.PerObject, "stored versions "+strings.Join(crd.Status.StoredVersions, ", "))
		}
	}
	return findingIfAny(finding), nil
}

// crdGVK is what a CRD reference reports.
var crdGVK = apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition")

func findingIfAny(f upgrade.Finding) upgrade.Findings {
	if len(f.Objects) == 0 {
		return nil
	}
	return upgrade.Findings{f}
}
