// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the prepare check that refuses a release upgrade while objects of
// the retired kinds remain that the target operator no longer reconciles.

package releases

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/internal/upgrade/retired"
)

func objectMeta(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns} }

// Regression: GitHub #269. A 26.4.0-beta7 deployment reconciles BackupPolicy,
// BackupRestore, and BackupImport, and the release after it does not: an
// upgrade over a live one orphans it, and a BackupPolicy keeps a finalizer
// nothing releases.
func TestARetiredObjectTheTargetNoLongerReconcilesRefusesTheUpgrade(t *testing.T) {
	running := &retired.BackupRestore{ObjectMeta: objectMeta("restoring")}
	running.Status.Phase = "InProgress"
	importing := &retired.BackupImport{ObjectMeta: objectMeta("importing")}
	moving := &retired.VolumeMigration{ObjectMeta: objectMeta("moving")}
	moving.Status.Phase = retired.VolumeMigrationPhaseRunning

	s := scopeWith(t, &retired.BackupPolicy{ObjectMeta: objectMeta("nightly")}, running, importing, moving)
	errs, _ := severities(run(t, s, noRetiredObjects))
	if len(errs) != 1 {
		t.Fatalf("errors = %v, want one refusal", errs)
	}
	text := errs[0].String()
	for _, want := range []string{"nightly", "restoring", "importing", "moving", "StorageBackupPolicy"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal does not name %q:\n%s", want, text)
		}
	}
}

// A finished operation is a record and nothing more, so it does not hold the
// upgrade up; neither does a deployment that never had a retired object.
func TestFinishedRetiredOperationsDoNotRefuseTheUpgrade(t *testing.T) {
	done := &retired.BackupRestore{ObjectMeta: objectMeta("restored")}
	done.Status.Phase = "Done"
	imported := &retired.BackupImport{ObjectMeta: objectMeta("imported")}
	imported.Status.Phase = "Failed"
	moved := &retired.VolumeMigration{ObjectMeta: objectMeta("moved")}
	moved.Status.Phase = retired.VolumeMigrationPhaseAborted

	for name, objects := range map[string][]client.Object{
		"finished": {done, imported, moved},
		"none":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			if findings := run(t, scopeWith(t, objects...), noRetiredObjects); len(findings) != 0 {
				t.Errorf("findings = %v, want none", findings)
			}
		})
	}
}

// The check is one of the generic ones, so every release upgrade runs it.
func TestTheRetiredObjectsCheckIsGeneric(t *testing.T) {
	for _, check := range genericChecks() {
		if check.ID() == IDNoRetiredObjects {
			return
		}
	}
	t.Errorf("%s is not among the generic checks", IDNoRetiredObjects)
}
