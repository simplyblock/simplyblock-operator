// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// ObjectStoreReconciler driven against a real apiserver, with cert-manager's
// CRDs installed (testdata/certificate-crd.yaml) and no kubelet or
// cert-manager controller running: Deployment.status and the Certificate's
// status.conditions are set by the test directly, the same simplification
// design-objectstore.md §11 states for this class.

package objectstore

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

func testObjectStoreFixture(name string, mutate ...func(*simplyblockv1alpha2.ObjectStore)) *simplyblockv1alpha2.ObjectStore {
	store := &simplyblockv1alpha2.ObjectStore{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: simplyblockv1alpha2.ObjectStoreSpec{
			Image:   "docker.io/simplyblock/gateway:main",
			Port:    9000,
			Buckets: testObjectStoreBuckets,
		},
	}
	for _, m := range mutate {
		m(store)
	}
	return store
}

// reconcileStoreUntil calls Reconcile in a loop against a real apiserver
// until cond holds or the budget runs out.
func reconcileStoreUntil(
	t *testing.T, r *ObjectStoreReconciler, key client.ObjectKey, cond func(*simplyblockv1alpha2.ObjectStore) bool,
) *simplyblockv1alpha2.ObjectStore {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := r.Reconcile(context.Background(), ctrlRequestKey(key)); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		var got simplyblockv1alpha2.ObjectStore
		if err := r.Get(context.Background(), key, &got); err != nil {
			t.Fatalf("reading the ObjectStore back: %v", err)
		}
		if cond(&got) {
			return &got
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the ObjectStore to reach the expected state")
	return nil
}

// markDeploymentAvailable writes the gateway Deployment's status directly,
// the simplification envtest's lack of a kubelet requires.
func markDeploymentAvailable(t *testing.T, cli client.Client, key client.ObjectKey, available bool, readyReplicas int32) {
	t.Helper()
	var deployment appsv1.Deployment
	if err := cli.Get(context.Background(), key, &deployment); err != nil {
		t.Fatalf("reading the Deployment to mark it Available: %v", err)
	}
	status := corev1.ConditionFalse
	if available {
		status = corev1.ConditionTrue
	}
	deployment.Status.Replicas = readyReplicas
	deployment.Status.ReadyReplicas = readyReplicas
	deployment.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: status}}
	if err := cli.Status().Update(context.Background(), &deployment); err != nil {
		t.Fatalf("writing the Deployment's status: %v", err)
	}
}

// writeServiceCASecret creates the serving Secret the way OpenShift's service
// CA writes it, the simplification envtest's lack of a service CA requires.
func writeServiceCASecret(t *testing.T, cli client.Client, key client.ObjectKey) {
	t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: tlsSecretName(key.Name), Namespace: key.Namespace,
		Annotations: map[string]string{serviceCAOriginatingServiceAnnotation: key.Name},
	}}
	if err := cli.Create(context.Background(), secret); err != nil {
		t.Fatalf("writing the service CA's Secret: %v", err)
	}
}

// markCertificateReady writes the cert-manager Certificate's status
// directly, the simplification envtest's lack of a cert-manager controller
// requires.
func markCertificateReady(t *testing.T, cli client.Client, key client.ObjectKey, ready bool) {
	t.Helper()
	var cert unstructured.Unstructured
	cert.SetGroupVersionKind(certificateGVK)
	if err := cli.Get(context.Background(), key, &cert); err != nil {
		t.Fatalf("reading the Certificate to mark it Ready: %v", err)
	}
	status := string(metav1.ConditionFalse)
	if ready {
		status = string(metav1.ConditionTrue)
	}
	if err := unstructured.SetNestedSlice(cert.Object, []any{
		map[string]any{"type": "Ready", "status": status},
	}, "status", "conditions"); err != nil {
		t.Fatalf("setting the Certificate's conditions: %v", err)
	}
	if err := cli.Status().Update(context.Background(), &cert); err != nil {
		t.Fatalf("writing the Certificate's status: %v", err)
	}
}

// I-01: an ObjectStore created with the cert-manager provider gets a
// Deployment, a Service, a Certificate, and the gateway's ServiceAccount,
// Role, and RoleBinding, each owned via ownerReferences.
func TestObjectStoreCreatesItsOwnedObjects(t *testing.T) {
	cli := apiServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store := testObjectStoreFixture("os-i01-store", func(o *simplyblockv1alpha2.ObjectStore) {
		o.Spec.TLSProvider = utils.TLSProviderCertManager
	})
	if err := cli.Create(ctx, store); err != nil {
		t.Fatalf("creating the ObjectStore: %v", err)
	}

	r := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme()}
	key := client.ObjectKeyFromObject(store)
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})

	for _, check := range []struct {
		name string
		obj  client.Object
	}{
		{"Deployment", &appsv1.Deployment{}},
		{"Service", &corev1.Service{}},
		{"ServiceAccount", &corev1.ServiceAccount{}},
		{"Role", &rbacv1.Role{}},
		{"RoleBinding", &rbacv1.RoleBinding{}},
	} {
		if err := cli.Get(ctx, key, check.obj); err != nil {
			t.Fatalf("no %s was created: %v", check.name, err)
		}
		owners := check.obj.GetOwnerReferences()
		if len(owners) != 1 || owners[0].Name != store.Name || owners[0].Kind != "ObjectStore" {
			t.Errorf("%s owner references = %+v, want exactly one naming ObjectStore/%s", check.name, owners, store.Name)
		}
	}

	var cert unstructured.Unstructured
	cert.SetGroupVersionKind(certificateGVK)
	if err := cli.Get(ctx, key, &cert); err != nil {
		t.Fatalf("no Certificate was created: %v", err)
	}
	owners := cert.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Name != store.Name {
		t.Errorf("Certificate owner references = %+v, want exactly one naming ObjectStore/%s", owners, store.Name)
	}
}

// I-02: the Deployment and the Certificate faked as ready together bring
// the ObjectStore to Ready, with status.readyReplicas mirroring the
// Deployment.
func TestObjectStoreReachesReadyOnceDeploymentAndCertificateAreReady(t *testing.T) {
	cli := apiServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store := testObjectStoreFixture("os-i02-store", func(o *simplyblockv1alpha2.ObjectStore) {
		o.Spec.TLSProvider = utils.TLSProviderCertManager
	})
	if err := cli.Create(ctx, store); err != nil {
		t.Fatalf("creating the ObjectStore: %v", err)
	}

	recorder := events.NewFakeRecorder(16)
	r := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme(), Recorder: recorder}
	key := client.ObjectKeyFromObject(store)
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})

	markDeploymentAvailable(t, cli, key, true, 2)
	markCertificateReady(t, cli, key, true)

	got := reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseReady
	})
	if got.Status.ReadyReplicas != 2 {
		t.Errorf("readyReplicas = %d, want 2", got.Status.ReadyReplicas)
	}
	expectEvent(t, recorder, "ObjectStoreReady")
}

// I-09: a Ready cert-manager store switched to OpenShift deletes its
// Certificate and the Secret cert-manager wrote, waits in Provisioning, and
// returns to Ready once the service CA has written the Secret.
func TestObjectStoreSwitchedToOpenShiftReissuesItsCertificate(t *testing.T) {
	cli := apiServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store := testObjectStoreFixture("os-i09-store", func(o *simplyblockv1alpha2.ObjectStore) {
		o.Spec.TLSProvider = utils.TLSProviderCertManager
	})
	if err := cli.Create(ctx, store); err != nil {
		t.Fatalf("creating the ObjectStore: %v", err)
	}
	recorder := events.NewFakeRecorder(16)
	r := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme(), Recorder: recorder}
	key := client.ObjectKeyFromObject(store)
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})
	markDeploymentAvailable(t, cli, key, true, 1)
	markCertificateReady(t, cli, key, true)
	if err := cli.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: tlsSecretName(key.Name), Namespace: key.Namespace,
		Annotations: map[string]string{certManagerCertificateNameAnnotation: key.Name},
	}}); err != nil {
		t.Fatalf("writing cert-manager's Secret: %v", err)
	}
	got := reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseReady
	})

	got.Spec.TLSProvider = "OpenShift"
	if err := cli.Update(ctx, got); err != nil {
		t.Fatalf("switching spec.tlsProvider: %v", err)
	}
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})
	expectEvent(t, recorder, "TLSProviderChanged")

	var cert unstructured.Unstructured
	cert.SetGroupVersionKind(certificateGVK)
	if err := cli.Get(ctx, key, &cert); !apierrorsIsNotFound(err) {
		t.Errorf("reading the Certificate after the switch: %v, want NotFound", err)
	}
	if err := cli.Get(ctx, key, &corev1.Secret{}); !apierrorsIsNotFound(err) {
		t.Errorf("reading cert-manager's Secret after the switch: %v, want NotFound", err)
	}

	writeServiceCASecret(t, cli, key)
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseReady
	})
}

// I-03: spec.replicas updated on an existing (Ready) ObjectStore updates the
// Deployment's own replica count, without touching the Service.
func TestObjectStoreReplicaChangeUpdatesTheDeploymentInPlace(t *testing.T) {
	cli := apiServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store := testObjectStoreFixture("os-i03-store")
	if err := cli.Create(ctx, store); err != nil {
		t.Fatalf("creating the ObjectStore: %v", err)
	}

	r := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme()}
	key := client.ObjectKeyFromObject(store)
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})
	markDeploymentAvailable(t, cli, key, true, 1)
	writeServiceCASecret(t, cli, key)
	got := reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseReady
	})

	var service corev1.Service
	if err := cli.Get(ctx, key, &service); err != nil {
		t.Fatalf("reading the Service: %v", err)
	}
	serviceVersionBefore := service.ResourceVersion

	three := int32(3)
	got.Spec.Replicas = &three
	if err := cli.Update(ctx, got); err != nil {
		t.Fatalf("updating spec.replicas: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrlRequestKey(key)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var deployment appsv1.Deployment
	if err := cli.Get(ctx, key, &deployment); err != nil {
		t.Fatalf("reading the Deployment: %v", err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 3 {
		t.Errorf("Deployment replicas = %v, want 3", deployment.Spec.Replicas)
	}

	if err := cli.Get(ctx, key, &service); err != nil {
		t.Fatalf("reading the Service: %v", err)
	}
	if service.ResourceVersion != serviceVersionBefore {
		t.Errorf("Service resourceVersion changed from %s to %s: it should not have been touched",
			serviceVersionBefore, service.ResourceVersion)
	}
}

// I-04: deleting an ObjectStore no S3Bucket references completes once the
// reconciler releases its finalizer. Whether garbage collection of the owned
// objects then runs is not exercised here: envtest has no garbage-collector
// controller, only a real cluster does (E-01..E-03's own scope).
func TestObjectStoreDeletionWithNoBucketsCompletes(t *testing.T) {
	cli := apiServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store := testObjectStoreFixture("os-i04-store")
	if err := cli.Create(ctx, store); err != nil {
		t.Fatalf("creating the ObjectStore: %v", err)
	}
	r := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme()}
	key := client.ObjectKeyFromObject(store)
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})

	if err := cli.Delete(ctx, store); err != nil {
		t.Fatalf("deleting the ObjectStore: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrlRequestKey(key)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got simplyblockv1alpha2.ObjectStore
	err := cli.Get(ctx, key, &got)
	if !apierrorsIsNotFound(err) {
		t.Errorf("Get after delete = %v, want NotFound (no bucket references the ObjectStore)", err)
	}
}

// I-08: deleting an ObjectStore an S3Bucket still references is held by the
// finalizer, with BucketsRemaining naming the bucket, until the bucket is
// gone.
//
// Regression: 2026-11-23-objectstore-deleted-under-its-buckets. Deleting an
// ObjectStore removed its gateway while its buckets stayed Ready, so nothing
// served them and nothing reported it (CI run 45100042373, TC-S3-002).
func TestObjectStoreDeletionIsHeldWhileABucketReferencesIt(t *testing.T) {
	cli := apiServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store := testObjectStoreFixture("os-i08-store")
	if err := cli.Create(ctx, store); err != nil {
		t.Fatalf("creating the ObjectStore: %v", err)
	}
	bucket := &simplyblockv1alpha2.S3Bucket{
		ObjectMeta: metav1.ObjectMeta{Name: "os-i08-bucket", Namespace: store.Namespace},
		Spec: simplyblockv1alpha2.S3BucketSpec{
			ObjectStoreRef: store.Name, BucketName: "os-i08-bucket",
			CapacityBytes: 50 * 1 << 20, StorageClassName: "any",
		},
	}
	if err := cli.Create(ctx, bucket); err != nil {
		t.Fatalf("creating the bucket: %v", err)
	}
	r := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme()}
	key := client.ObjectKeyFromObject(store)
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})

	if err := cli.Delete(ctx, store); err != nil {
		t.Fatalf("deleting the ObjectStore: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrlRequestKey(key)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var held simplyblockv1alpha2.ObjectStore
	if err := cli.Get(ctx, key, &held); err != nil {
		t.Fatalf("ObjectStore gone while %s still references it: %v", bucket.Name, err)
	}
	cond := findCondition(held.Status.Conditions, conditionBucketsRemaining)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, bucket.Name) {
		t.Errorf("BucketsRemaining condition = %+v, want True naming %s", cond, bucket.Name)
	}
	if held.Status.Phase != osPhaseProvisioning {
		t.Errorf("phase = %q while the delete is held, want it unchanged (Provisioning)", held.Status.Phase)
	}

	if err := cli.Delete(ctx, bucket); err != nil {
		t.Fatalf("deleting the bucket: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrlRequestKey(key)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := cli.Get(ctx, key, &held); !apierrorsIsNotFound(err) {
		t.Errorf("Get after the last bucket was deleted = %v, want NotFound", err)
	}
}

// I-06: a reconciler built fresh mid-Provisioning (standing in for an
// operator restart, since nothing here is held in memory between calls
// anyway) resumes from status rather than recreating the Deployment.
func TestObjectStoreResumesMidProvisioningWithoutRecreatingTheDeployment(t *testing.T) {
	cli := apiServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store := testObjectStoreFixture("os-i06-store")
	if err := cli.Create(ctx, store); err != nil {
		t.Fatalf("creating the ObjectStore: %v", err)
	}
	key := client.ObjectKeyFromObject(store)
	first := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme()}
	reconcileStoreUntil(t, first, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})

	var before appsv1.Deployment
	if err := cli.Get(ctx, key, &before); err != nil {
		t.Fatalf("reading the Deployment: %v", err)
	}

	// A freshly built reconciler, standing in for the process restarting:
	// nothing carried in memory, the way the real one is scoped per
	// manager.Start anyway.
	second := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme()}
	if _, err := second.Reconcile(ctx, ctrlRequestKey(key)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var after appsv1.Deployment
	if err := cli.Get(ctx, key, &after); err != nil {
		t.Fatalf("reading the Deployment back: %v", err)
	}
	if after.UID != before.UID {
		t.Errorf("Deployment UID changed from %s to %s: it was recreated rather than updated", before.UID, after.UID)
	}
}

// Regression for a self-triggering reconcile storm: apply() used to call
// Update on the Deployment unconditionally on every Provisioning-phase
// reconcile. Since this controller also watches Deployments, each Update
// re-triggered its own reconcile far faster than the 1-second RequeueAfter
// backoff intends, bumping the Deployment's generation continuously and
// starving the real Deployment controller of a quiet moment to report
// Available — observed live as generation 2998 within seven minutes.
func TestObjectStoreProvisioningReconcileIsANoOpWhenNothingChanged(t *testing.T) {
	cli := apiServer(t)
	ctx := context.Background()

	store := testObjectStoreFixture("os-i07-store")
	if err := cli.Create(ctx, store); err != nil {
		t.Fatalf("creating the ObjectStore: %v", err)
	}
	key := client.ObjectKeyFromObject(store)
	r := &ObjectStoreReconciler{Client: cli, Scheme: cli.Scheme()}
	reconcileStoreUntil(t, r, key, func(o *simplyblockv1alpha2.ObjectStore) bool {
		return o.Status.Phase == osPhaseProvisioning
	})

	var before appsv1.Deployment
	if err := cli.Get(ctx, key, &before); err != nil {
		t.Fatalf("reading the Deployment: %v", err)
	}

	if _, err := r.Reconcile(ctx, ctrlRequestKey(key)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var after appsv1.Deployment
	if err := cli.Get(ctx, key, &after); err != nil {
		t.Fatalf("reading the Deployment back: %v", err)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("Deployment resourceVersion changed from %s to %s on a reconcile pass with nothing to change",
			before.ResourceVersion, after.ResourceVersion)
	}
}

// U-16 (moved here from the unit class): spec.image naming a registry
// outside the three the CRD's own Pattern allows is rejected at admission,
// which only a real apiserver enforces. A fake client applies no OpenAPI
// schema validation at all, so this cannot be proven as a pure unit test the
// way the test plan first scoped it.
