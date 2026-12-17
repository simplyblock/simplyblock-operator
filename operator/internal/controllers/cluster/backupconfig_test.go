// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for recordBackupConfig: what it sends, how it tells the control
// plane's answers apart -- a store set or a move started (202), the same store
// again that every later pass sends (204), the benign conflict (409,
// errs.ErrAlreadyExists) of a move in progress or of a control plane that
// predates moves, and a genuine refusal (400) worth a Warning event -- and what
// it reports when spec.backup cannot even be resolved (an unreadable Secret).

package cluster

import (
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	atlascp "github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// testBackupEndpoint is a TEST-NET-3 literal (RFC 5737): resolvable without a
// DNS lookup, and not one of the SSRF-blocked ranges atlasnet.ValidateExternalURL
// refuses.
const testBackupEndpoint = "https://203.0.113.20:9000"

func withBackup(c *simplyblockv1alpha2.StorageCluster) {
	c.Spec.Backup = &simplyblockv1alpha2.BackupStoreSpec{
		Endpoint: testBackupEndpoint,
		Bucket:   "backups",
		Credentials: &simplyblockv1alpha2.BackupCredentials{
			Source: simplyblockv1alpha2.BackupCredentialsSourceProviderChain,
		},
	}
}

func TestRecordBackupConfigSendsAndReportsOnSuccess(t *testing.T) {
	var sent []atlascp.ClusterBackup
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		setClusterBackupConfig: func(_ string, backup atlascp.ClusterBackup) (bool, error) {
			sent = append(sent, backup)
			return true, nil
		},
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newTestCluster(withBackup))

	reconcileCluster(t, r, 1)

	if len(sent) != 1 {
		t.Fatalf("the control plane was sent %d backup configs, want 1", len(sent))
	}
	if sent[0].Endpoint != testBackupEndpoint || sent[0].BucketName != "backups" {
		t.Errorf("sent %+v", sent[0])
	}
	if !rec.has(BackupConfigured) {
		t.Error("a successful send emitted no BackupConfigured")
	}
	if rec.has(BackupConfigRefused) {
		t.Error("a successful send emitted BackupConfigRefused")
	}
}

// Every pass sends spec.backup, and every pass after the one that set it is
// answered "nothing changed". That is no news, so it is no event.
func TestRecordBackupConfigTheSameStoreAgainIsSilent(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) {
			c := activeCluster()
			c.BackupConfigured, c.BackupStoreChanging = true, ptr.To(false)
			return c, nil
		},
		setClusterBackupConfig: func(string, atlascp.ClusterBackup) (bool, error) { return false, nil },
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newTestCluster(withBackup))

	reconcileCluster(t, r, 1)

	if len(rec.events) != 0 {
		t.Errorf("the same store again emitted events %+v, want none", rec.events)
	}
}

// An edited spec.backup on a cluster that has a store moves it. The pass that
// starts the move says so once, naming the new bucket and that the objects are
// being copied; status.tasks then shows the move until it ends.
func TestRecordBackupConfigReportsAStartedMoveOnce(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) {
			c := activeCluster()
			c.BackupConfigured, c.BackupStoreChanging = true, ptr.To(false)
			return c, nil
		},
		setClusterBackupConfig: func(string, atlascp.ClusterBackup) (bool, error) { return true, nil },
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newTestCluster(withBackup))

	reconcileCluster(t, r, 1)

	if rec.typeFor(BackupStoreChangeStarted) != "Normal" {
		t.Fatalf("BackupStoreChangeStarted type = %q, want Normal", rec.typeFor(BackupStoreChangeStarted))
	}
	if note := rec.noteFor(BackupStoreChangeStarted); !strings.Contains(note, "backups") {
		t.Errorf("BackupStoreChangeStarted note = %q, want it to name the new bucket", note)
	}
	if rec.has(BackupConfigured) {
		t.Error("a store move was reported as a first store")
	}
}

// A control plane that predates moves answers a first store with 204, not
// 202. That send still configured the cluster, which had no store before it.
func TestRecordBackupConfigFirstStoreOnAnOlderControlPlaneIsReported(t *testing.T) {
	api := &fakeControlPlane{
		cluster:                func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		setClusterBackupConfig: func(string, atlascp.ClusterBackup) (bool, error) { return false, nil },
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newTestCluster(withBackup))

	reconcileCluster(t, r, 1)

	if !rec.has(BackupConfigured) {
		t.Error("a first store sent to an older control plane emitted no BackupConfigured")
	}
}

// A 409 is a move already in progress (one the webhook normally refuses an
// edit during), or a control plane that predates moves and already holds a
// store -- every pass's answer there. Neither is news, so neither is an event.
func TestRecordBackupConfigAlreadyConfiguredIsSilent(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		setClusterBackupConfig: func(string, atlascp.ClusterBackup) (bool, error) {
			return false, &atlascp.StatusError{
				Op: "set backup config", StatusCode: http.StatusConflict,
				Body: "Cluster already has a backup configuration",
			}
		},
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newTestCluster(withBackup))

	reconcileCluster(t, r, 1)

	if len(rec.events) != 0 {
		t.Errorf("already-configured emitted events %+v, want none", rec.events)
	}
}

// A refusal that is not "already configured" -- an invalid location or
// credentials -- is a genuine failure and has to be visible on the object,
// not swallowed alongside the benign case above.
func TestRecordBackupConfigInvalidIsReportedAsWarning(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		setClusterBackupConfig: func(string, atlascp.ClusterBackup) (bool, error) {
			return false, &atlascp.StatusError{
				Op: "set backup config", StatusCode: http.StatusBadRequest,
				Body: "bucket_name is required",
			}
		},
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newTestCluster(withBackup))

	reconcileCluster(t, r, 1)

	if rec.typeFor(BackupConfigRefused) != "Warning" {
		t.Fatalf("BackupConfigRefused type = %q, want Warning", rec.typeFor(BackupConfigRefused))
	}
	if note := rec.noteFor(BackupConfigRefused); !strings.Contains(note, "bucket_name is required") {
		t.Errorf("BackupConfigRefused note = %q, want it to quote the control plane's message", note)
	}
	if rec.has(BackupConfigured) {
		t.Error("an invalid configuration emitted BackupConfigured")
	}
}

// A Secret that stops resolving after the cluster was already created (edited
// away, or never there) is the same configuration error creationParams
// reports on the creation path -- a BackupCredentialsError Warning event, not
// just a log line nothing on the object reflects.
func TestRecordBackupConfigUnresolvableSecretIsReportedAsWarning(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
	}
	rec := &recorder{}
	cluster := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Spec.Backup = &simplyblockv1alpha2.BackupStoreSpec{
			Endpoint:             testBackupEndpoint,
			Bucket:               "backups",
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "missing"},
		}
	})
	r := newClusterReconciler(t, api, rec, cluster)

	reconcileCluster(t, r, 1)

	if rec.typeFor(BackupCredentialsError) != "Warning" {
		t.Fatalf("BackupCredentialsError type = %q, want Warning", rec.typeFor(BackupCredentialsError))
	}
	if rec.has(BackupConfigured) || rec.has(BackupConfigRefused) {
		t.Error("an unresolved secret also emitted a control-plane-response event")
	}
}
