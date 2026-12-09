// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the StorageCluster admission guard's backup rule: a content
// change to spec.backup is admitted or refused depending on whether the
// control plane already holds a configuration for the cluster -- a fact only
// it can answer, which is why this is a webhook rather than a CEL rule.

package webhook

import (
	"context"
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	atlascp "github.com/simplyblock/atlas/controlplane"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// recordingControlPlane answers Cluster with a scripted reading and counts
// how many times it was asked, which is how a test proves the cases that
// exit early below never reach the control plane at all.
type recordingControlPlane struct {
	reading atlascp.Cluster
	err     error
	calls   int
}

func (r *recordingControlPlane) Cluster(context.Context, string) (atlascp.Cluster, error) {
	r.calls++
	return r.reading, r.err
}

func backupTestCluster(uuid string, backup *simplyblockv1alpha2.BackupStoreSpec) *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "default"},
		Spec:       simplyblockv1alpha2.StorageClusterSpec{Backup: backup},
		Status:     simplyblockv1alpha2.StorageClusterStatus{UUID: uuid},
	}
}

// testBackupEndpoint is a TEST-NET-3 literal (RFC 5737), resolvable with no
// DNS lookup and outside the fake ControlPlane this test never actually calls
// a URL validator against -- it only needs to look like an endpoint.
const testBackupEndpoint = "https://203.0.113.20:9000"

func backupStore(bucket string) *simplyblockv1alpha2.BackupStoreSpec {
	return &simplyblockv1alpha2.BackupStoreSpec{
		Endpoint: testBackupEndpoint,
		Bucket:   bucket,
		Credentials: &simplyblockv1alpha2.BackupCredentials{
			Source: simplyblockv1alpha2.BackupCredentialsSourceProviderChain,
		},
	}
}

func backupConfigUpdateRequest(t *testing.T, old, new *simplyblockv1alpha2.StorageCluster) admission.Request {
	t.Helper()
	oldEncoded, err := json.Marshal(old)
	if err != nil {
		t.Fatalf("encode the old cluster: %v", err)
	}
	newEncoded, err := json.Marshal(new)
	if err != nil {
		t.Fatalf("encode the new cluster: %v", err)
	}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Update,
		Namespace: new.Namespace,
		Name:      new.Name,
		Object:    runtime.RawExtension{Raw: newEncoded},
		OldObject: runtime.RawExtension{Raw: oldEncoded},
	}}
}

func backupConfigValidator(t *testing.T, cp *recordingControlPlane) *StorageClusterValidator {
	t.Helper()
	scheme := newClusterScheme(t)
	return &StorageClusterValidator{
		Client:       fake.NewClientBuilder().WithScheme(scheme).Build(),
		Decoder:      admission.NewDecoder(scheme),
		ControlPlane: cp,
	}
}

func TestBackupConfigSetFromNoneNeedsNoControlPlaneRead(t *testing.T) {
	cp := &recordingControlPlane{}
	v := backupConfigValidator(t, cp)

	resp := v.Handle(context.Background(), backupConfigUpdateRequest(t,
		backupTestCluster("cluster-1", nil),
		backupTestCluster("cluster-1", backupStore("backups"))))

	if !resp.Allowed {
		t.Fatalf("setting spec.backup from none was refused: %s", resp.Result.Message)
	}
	if cp.calls != 0 {
		t.Errorf("the control plane was asked %d times, want 0", cp.calls)
	}
}

func TestBackupConfigUntouchedNeedsNoControlPlaneRead(t *testing.T) {
	cp := &recordingControlPlane{}
	v := backupConfigValidator(t, cp)
	old := backupTestCluster("cluster-1", backupStore("backups"))
	new := backupTestCluster("cluster-1", backupStore("backups"))
	new.Spec.MaxSubsystemCount = nil // an unrelated field changing is the point

	resp := v.Handle(context.Background(), backupConfigUpdateRequest(t, old, new))

	if !resp.Allowed {
		t.Fatalf("an edit that left spec.backup untouched was refused: %s", resp.Result.Message)
	}
	if cp.calls != 0 {
		t.Errorf("the control plane was asked %d times, want 0", cp.calls)
	}
}

func TestBackupConfigChangeDeniedWhenAlreadyConfigured(t *testing.T) {
	cp := &recordingControlPlane{reading: atlascp.Cluster{BackupConfigured: true}}
	v := backupConfigValidator(t, cp)

	resp := v.Handle(context.Background(), backupConfigUpdateRequest(t,
		backupTestCluster("cluster-1", backupStore("backups")),
		backupTestCluster("cluster-1", backupStore("other-bucket"))))

	if resp.Allowed {
		t.Fatal("a content change on an already-configured cluster was admitted")
	}
	if cp.calls != 1 {
		t.Errorf("the control plane was asked %d times, want 1", cp.calls)
	}
}

func TestBackupConfigChangeAdmittedBeforeAcceptance(t *testing.T) {
	cp := &recordingControlPlane{reading: atlascp.Cluster{BackupConfigured: false}}
	v := backupConfigValidator(t, cp)

	resp := v.Handle(context.Background(), backupConfigUpdateRequest(t,
		backupTestCluster("cluster-1", backupStore("backups")),
		backupTestCluster("cluster-1", backupStore("other-bucket"))))

	if !resp.Allowed {
		t.Fatalf("a content change the control plane never accepted was refused: %s", resp.Result.Message)
	}
}

func TestBackupConfigChangeOnAnUncreatedClusterNeedsNoControlPlaneRead(t *testing.T) {
	cp := &recordingControlPlane{}
	v := backupConfigValidator(t, cp)

	resp := v.Handle(context.Background(), backupConfigUpdateRequest(t,
		backupTestCluster("", backupStore("backups")),
		backupTestCluster("", backupStore("other-bucket"))))

	if !resp.Allowed {
		t.Fatalf("a content change on a cluster with no UUID yet was refused: %s", resp.Result.Message)
	}
	if cp.calls != 0 {
		t.Errorf("the control plane was asked %d times, want 0", cp.calls)
	}
}
