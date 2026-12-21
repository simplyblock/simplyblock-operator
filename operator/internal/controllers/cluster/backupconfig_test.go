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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
// answered "nothing changed." That is no news, so it is no event.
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
	note := rec.noteFor(BackupStoreChangeStarted)
	if !strings.Contains(note, "backups") {
		t.Errorf("BackupStoreChangeStarted note = %q, want it to name the new bucket", note)
	}
	// A new CA or new keys for the same bucket are a store change too, and
	// nothing is copied for one.
	if strings.Contains(note, "are copied there") {
		t.Errorf("BackupStoreChangeStarted note = %q claims a copy for every change", note)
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

func withBackupCA(secret string) func(*simplyblockv1alpha2.StorageCluster) {
	return func(c *simplyblockv1alpha2.StorageCluster) {
		withBackup(c)
		c.Spec.Backup.CABundleSecretRef = &corev1.LocalObjectReference{Name: secret}
	}
}

func caSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: objectMeta("s3-ca"), Data: data}
}

// A store behind a private CA: the PEM in the referenced Secret's ca.crt is
// what the control plane is sent, verbatim.
func TestRecordBackupConfigSendsTheCABundle(t *testing.T) {
	bundle := mustTestCA(t)
	var sent []atlascp.ClusterBackup
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		setClusterBackupConfig: func(_ string, backup atlascp.ClusterBackup) (bool, error) {
			sent = append(sent, backup)
			return true, nil
		},
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec,
		newTestCluster(withBackupCA("s3-ca")),
		caSecret(map[string][]byte{"ca.crt": bundle}))

	reconcileCluster(t, r, 1)

	if len(sent) != 1 {
		t.Fatalf("the control plane was sent %d backup configs, want 1", len(sent))
	}
	if sent[0].CABundle != string(bundle) {
		t.Errorf("CABundle = %q, want the Secret's ca.crt", sent[0].CABundle)
	}
}

// A store without the reference sends no bundle: the public trust store.
func TestRecordBackupConfigWithoutACASendsNone(t *testing.T) {
	var sent []atlascp.ClusterBackup
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		setClusterBackupConfig: func(_ string, backup atlascp.ClusterBackup) (bool, error) {
			sent = append(sent, backup)
			return true, nil
		},
	}
	r := newClusterReconciler(t, api, &recorder{}, newTestCluster(withBackup))

	reconcileCluster(t, r, 1)

	if len(sent) != 1 || sent[0].CABundle != "" {
		t.Fatalf("sent %+v, want one config with no CA bundle", sent)
	}
}

// A CA Secret that is missing, lacks ca.crt, or holds no certificate is a
// configuration error: reported as BackupCredentialsError, and nothing is
// sent, since a store sent without its CA would fail every TLS handshake.
func TestRecordBackupConfigUnusableCASecretIsReportedAsWarning(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret *corev1.Secret
		want   string
	}{
		{name: "missing", want: `"s3-ca"`},
		{name: "no ca.crt", secret: caSecret(map[string][]byte{"tls.crt": []byte("x")}), want: "ca.crt"},
		{name: "not PEM", secret: caSecret(map[string][]byte{"ca.crt": []byte("not a certificate")}), want: "ca.crt"},
		// The control plane rejects a bundle with any block it cannot parse,
		// so a good certificate in front of a bad one is no excuse.
		{name: "one bad block", secret: caSecret(map[string][]byte{"ca.crt": append(
			mustTestCA(t), []byte("-----BEGIN CERTIFICATE-----\nbm90IGEgY2VydA==\n-----END CERTIFICATE-----\n")...)}),
			want: "ca.crt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sends := 0
			api := &fakeControlPlane{
				cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
				setClusterBackupConfig: func(string, atlascp.ClusterBackup) (bool, error) {
					sends++
					return true, nil
				},
			}
			rec := &recorder{}
			objects := []client.Object{newTestCluster(withBackupCA("s3-ca"))}
			if tc.secret != nil {
				objects = append(objects, tc.secret)
			}
			r := newClusterReconciler(t, api, rec, objects...)

			reconcileCluster(t, r, 1)

			if rec.typeFor(BackupCredentialsError) != corev1.EventTypeWarning {
				t.Fatalf("BackupCredentialsError type = %q, want Warning", rec.typeFor(BackupCredentialsError))
			}
			note := rec.noteFor(BackupCredentialsError)
			if !strings.Contains(note, tc.want) {
				t.Errorf("BackupCredentialsError note = %q, want it to name %s", note, tc.want)
			}
			if strings.Contains(note, "credentials") {
				t.Errorf("BackupCredentialsError note = %q blames the credentials for the CA", note)
			}
			if sends != 0 {
				t.Errorf("the control plane was sent %d configs, want none", sends)
			}
		})
	}
}

// mustTestCA is a freshly generated self-signed CA certificate as PEM.
func mustTestCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
