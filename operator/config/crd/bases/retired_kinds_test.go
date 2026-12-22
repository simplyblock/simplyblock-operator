// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The kinds the CRD redesign retires, renames, or absorbs, held out of the
// installed set (design-crd-model.md §7.1). A CRD here is one every install
// channel puts on a cluster, and these five have no controller left to answer
// an object created through them.

package bases

import (
	"testing"
)

// Regression: GitHub #269. StorageNodeSet, VolumeMigration, BackupPolicy,
// BackupRestore, and BackupImport were still installed and served after the
// redesign replaced them; BackupRestore and BackupImport were still reconciled,
// reading fields that stayed mutable mid-operation (#255, #257).
func TestTheRetiredKindsAreNotInstalled(t *testing.T) {
	retired := map[string]string{
		"storagenodesets.storage.simplyblock.io":  "ClusterDeploymentConfig.spec.nodeSets",
		"volumemigrations.storage.simplyblock.io": "PersistentVolumeOps, action Migrate",
		"backuppolicies.storage.simplyblock.io":   "StorageBackupPolicy",
		"backuprestores.storage.simplyblock.io":   "StorageBackupOps, action Restore",
		"backupimports.storage.simplyblock.io":    "nothing: the object store is the inventory",
	}
	for file, crd := range installed(t) {
		if replacement, isRetired := retired[crd.Name]; isRetired {
			t.Errorf("%s installs %s, which the redesign replaced with %s", file, crd.Name, replacement)
		}
	}
}

// Regression: GitHub #147. Task carried a spec field and two status fields that
// nothing reads or writes, so a client saw settings that did nothing and values
// that were always empty.
func TestTheTaskSchemaCarriesNoUnpopulatedField(t *testing.T) {
	raw, err := FS.ReadFile("storage.simplyblock.io_tasks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	crd := parse(t, raw)
	for _, path := range []string{"spec.subtasks", "status.tasks[].parentTask", "status.tasks[].startedAt"} {
		if schemaField(t, crd, "v1alpha1", path) != nil {
			t.Errorf("the Task schema still has %s, which nothing populates", path)
		}
	}
}
