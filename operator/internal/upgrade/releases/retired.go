// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The prepare check that refuses a release upgrade while objects of the
// retired kinds remain that the target operator no longer reconciles
// (design-crd-model.md §7.1, GitHub #269).
//
// Up to 26.4.0-beta7 the operator still reconciled BackupPolicy,
// BackupRestore, and BackupImport, and VolumeMigration behind a flag. The
// release that retires them installs an operator with none of those
// controllers, so an object left behind is either a running operation nothing
// finishes or a BackupPolicy whose finalizer nothing releases. It is a generic
// check rather than a release module's because what it refuses is a state, not
// a source release: once no deployment holds a retired object, it finds nothing.

package releases

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/retired"
)

// IDNoRetiredObjects is the check's identity.
const IDNoRetiredObjects upgrade.ID = "release-no-retired-objects"

// finishedPhases are the phases each retired operation ends in, as its own
// controller spelled them. Nothing else moves them out of any other phase now.
var finishedPhases = map[string][]string{
	"BackupRestore":   {retired.RestorePhaseDone, retired.RestorePhaseFailed},
	"BackupImport":    {retired.BackupImportPhaseDone, retired.BackupImportPhaseFailed},
	"VolumeMigration": {"Completed", "Failed", "Aborted"},
}

// noRetiredObjects lists what is left of each retired kind. A kind whose CRD is
// not installed has nothing left, which is every deployment installed from the
// release on.
func noRetiredObjects(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
	finding := upgrade.Finding{
		Rule:     IDNoRetiredObjects,
		Severity: upgrade.SeverityError,
		Summary:  "objects of a retired kind remain, and the target operator no longer reconciles them",
		Remediation: "on the source release: let each listed restore, import, or migration finish, or delete it. " +
			"For each BackupPolicy, run simplyblock-upgrade migrate again, whose copy-backup-policies and " +
			"retire-backup-policies steps replace it with a StorageBackupPolicy of the same name; or delete it, " +
			"wait until it is gone, and recreate it as a StorageBackupPolicy of the same name whose claimSelector " +
			"matches the claims it covered",
	}

	var policies retired.BackupPolicyList
	if err := list(ctx, s, &policies); err != nil {
		return nil, err
	}
	for i := range policies.Items {
		finding.Objects = append(finding.Objects, s.Ref(&policies.Items[i]))
		finding.PerObject = append(finding.PerObject, "becomes a StorageBackupPolicy")
	}

	var restores retired.BackupRestoreList
	if err := list(ctx, s, &restores); err != nil {
		return nil, err
	}
	for i := range restores.Items {
		unfinished(s, &finding, &restores.Items[i], "BackupRestore", restores.Items[i].Status.Phase)
	}

	var imports retired.BackupImportList
	if err := list(ctx, s, &imports); err != nil {
		return nil, err
	}
	for i := range imports.Items {
		unfinished(s, &finding, &imports.Items[i], "BackupImport", imports.Items[i].Status.Phase)
	}

	var migrations retired.VolumeMigrationList
	if err := list(ctx, s, &migrations); err != nil {
		return nil, err
	}
	for i := range migrations.Items {
		unfinished(s, &finding, &migrations.Items[i], "VolumeMigration", string(migrations.Items[i].Status.Phase))
	}

	return findingIfAny(finding), nil
}

// list reads one retired kind across every namespace, and nothing where its
// CRD is not installed.
func list(ctx context.Context, s *upgrade.Scope, into client.ObjectList) error {
	err := s.Client.List(ctx, into)
	if meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list %T: %w", into, err)
	}
	return nil
}

// unfinished adds an operation that has not reached one of its kind's final
// phases.
func unfinished(s *upgrade.Scope, finding *upgrade.Finding, obj client.Object, kind, phase string) {
	if slices.Contains(finishedPhases[kind], phase) {
		return
	}
	if phase == "" {
		phase = "not started"
	}
	finding.Objects = append(finding.Objects, s.Ref(obj))
	finding.PerObject = append(finding.PerObject, fmt.Sprintf("%s, %s", kind, phase))
}
