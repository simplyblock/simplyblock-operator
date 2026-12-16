// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The two storage install steps against a real API server: server-side apply
// of the driver's objects, the admission policy reserving the class, and the
// hold until the plugin serves. Scenarios I-01 to I-07, I-12, I-14, and I-15
// of test-plan-controlplane-storage.md.
//
// The subtests share one API server and run in order. Envtest runs no
// namespace controller, so the plugin's namespace is never deleted, and the
// scenarios that must find no object of the driver run before the first one
// that creates them.

package controlplane

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
)

// envReconciler is a reconciler against the test API server.
func envReconciler(c client.Client, openShift bool) (*ControlPlaneReconciler, *recordingRecorder) {
	rec := &recordingRecorder{}
	return &ControlPlaneReconciler{
		Client: c, Scheme: scheme.Scheme, OpenShift: openShift, Recorder: rec,
		OperatorSubject: func(context.Context) (rbacv1.Subject, error) { return testOperatorSubject, nil },
	}, rec
}

// envControlPlane creates a ControlPlane in a fresh namespace, at step.
func envControlPlane(t *testing.T, c client.Client, step installStep) *simplyblockv1alpha2.ControlPlane {
	t.Helper()
	ctx := context.Background()
	cp := localControlPlane()
	cp.Namespace = freshNamespace(t, c)
	if err := c.Create(ctx, cp); err != nil {
		t.Fatal(err)
	}
	cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseInstalling
	cp.Status.Step = statemachine.KubeSnapshot{State: string(step)}
	if err := c.Status().Update(ctx, cp); err != nil {
		t.Fatal(err)
	}
	return cp
}

// createTemporarily creates cluster-scoped objects for one subtest.
func createTemporarily(t *testing.T, c client.Client, objs ...client.Object) {
	t.Helper()
	for _, o := range objs {
		o = o.DeepCopyObject().(client.Object)
		if err := c.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Delete(context.Background(), o) })
	}
}

// serveKind installs a CRD for gvk that accepts anything, which is all the
// install's apply needs of the FoundationDB and cert-manager kinds.
func serveKind(t *testing.T, c client.Client, gvk schema.GroupVersionKind, plural string) {
	t.Helper()
	ctx := context.Background()
	lower := strings.ToLower(gvk.Kind)
	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": plural + "." + gvk.Group},
		"spec": map[string]any{
			"group": gvk.Group,
			"names": map[string]any{
				"kind": gvk.Kind, "listKind": gvk.Kind + "List", "plural": plural, "singular": lower,
			},
			"scope": "Namespaced",
			"versions": []any{map[string]any{
				"name": gvk.Version, "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{
					"type": "object", "x-kubernetes-preserve-unknown-fields": true,
				}},
			}},
		},
	}}
	if err := c.Create(ctx, crd); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	eventually(t, func() error {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		return c.List(ctx, list)
	})
}

func eventually(t *testing.T, check func() error) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if err = check(); err == nil {
			return
		}
	}
	t.Fatal(err)
}

// driverObjects is every object of the driver the API server holds now, by
// name, with its resourceVersion.
func driverObjects(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	for _, o := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: LocalStorageNamespace}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: localStorageClusterName}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: localStorageClusterName}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: LocalStorageNamespace}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: localStorageInstaller, Namespace: LocalStorageNamespace}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: LocalStorageNamespace}},
		&storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: LocalStorageDriverName}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: LocalStorageNamespace}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: LocalStorageClassName}},
		localStoragePolicy(),
		localStoragePolicyBinding(""),
	} {
		key := client.ObjectKeyFromObject(o)
		err := c.Get(ctx, key, o)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out[typeName(o)+" "+key.String()] = o.GetResourceVersion()
	}
	return out
}

func typeName(o runtime.Object) string {
	gvks, _, err := scheme.Scheme.ObjectKinds(o)
	if err != nil || len(gvks) == 0 {
		return "unknown"
	}
	return gvks[0].Kind
}

func step(t *testing.T, r *ControlPlaneReconciler, cp *simplyblockv1alpha2.ControlPlane, s installStep) (bool, string) {
	t.Helper()
	done, held, err := r.performInstallStep(context.Background(), cp, s, tasksHold{})
	if err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return done, held
}

func refreshed(t *testing.T, c client.Client, cp *simplyblockv1alpha2.ControlPlane) *simplyblockv1alpha2.ControlPlane {
	t.Helper()
	var out simplyblockv1alpha2.ControlPlane
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(cp), &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

// classClaim is a claim on the class, which the tests create as a dry run.
func classClaim(namespace string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To(LocalStorageClassName),
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("1Gi"),
			}},
		},
	}
}

// sccRefusingClient refuses the SCC RoleBinding the way an API server does
// when the operator may not use the privileged SCC.
type sccRefusingClient struct{ client.Client }

func (c sccRefusingClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if u, ok := obj.(interface{ GetName() string }); ok && u.GetName() == localStorageSCCBinding {
		return apierrors.NewForbidden(schema.GroupResource{Group: rbacv1.GroupName, Resource: "rolebindings"},
			localStorageSCCBinding, errors.New("user cannot bind system:openshift:scc:privileged"))
	}
	return c.Client.Apply(ctx, obj, opts...)
}

// envInstalled is the control plane the fresh-install scenario installed, which
// the scenarios after it build on.
var envInstalled *simplyblockv1alpha2.ControlPlane

func TestLocalStorageInstallAgainstAnAPIServer(t *testing.T) {
	c := apiServer(t)
	t.Setenv(ownimage.Env, testOperatorImage)
	serveKind(t, c, fdbClusterGVK, "foundationdbclusters")
	serveKind(t, c, schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}, "certificates")

	for _, tc := range []struct {
		name string
		run  func(*testing.T, client.Client)
	}{
		{"I-14 a GKE cluster uses its platform class", envGKEUsesItsPlatformClass},
		{"I-02 an existing database keeps its claims and gets no driver", envExistingDatabaseGetsNoDriver},
		{"I-01 a fresh install applies the driver and records its class", envFreshInstallAppliesTheDriver},
		{"I-03 I-04 another pass, or a restarted operator, writes nothing", envAnotherPassWritesNothing},
		{"I-05 I-06 I-07 the class is reserved for the control plane's namespace", envTheClassIsReserved},
		{"I-12 a refused SCC binding fails the step with the API server's message", envARefusedSCCBindingFailsTheStep},
		{"I-15 the database waits for the plugin", envTheDatabaseWaitsForThePlugin},
	} {
		if !t.Run(tc.name, func(t *testing.T) { tc.run(t, c) }) {
			// The scenarios build on each other's objects.
			t.FailNow()
		}
	}
}

// envGKEUsesItsPlatformClass: a GKE cluster uses its platform class (I-14).
func envGKEUsesItsPlatformClass(t *testing.T, c client.Client) {
	createTemporarily(t, c, gkeNode, class(gkeClass, "pd.csi.storage.gke.io", true, 1))
	cp := envControlPlane(t, c, stepApplyingStorage)
	r, _ := envReconciler(c, false)
	for _, s := range []installStep{stepApplyingStorage, stepAwaitingStorage} {
		if done, held := step(t, r, refreshed(t, c, cp), s); !done {
			t.Fatalf("%s held: %s", s, held)
		}
	}
	after := refreshed(t, c, cp)
	if after.Status.StorageClassName != gkeClass {
		t.Fatalf("recorded class = %q", after.Status.StorageClassName)
	}
	if objs := driverObjects(t, c); len(objs) != 0 {
		t.Fatalf("objects of the driver exist: %v", objs)
	}
	spec := volumeClaimSpec(storageClassOf(after))
	if spec["storageClassName"] != gkeClass {
		t.Fatalf("FoundationDB claim template = %v", spec)
	}
}

// envExistingDatabaseGetsNoDriver: an existing database keeps its claims and gets no driver (I-02).
func envExistingDatabaseGetsNoDriver(t *testing.T, c client.Client) {
	ctx := context.Background()
	createTemporarily(t, c, vanillaNode)
	cp := envControlPlane(t, c, stepApplyingFoundationDB)
	db := &unstructured.Unstructured{}
	db.SetGroupVersionKind(fdbClusterGVK)
	db.SetNamespace(cp.Namespace)
	db.SetName(ComponentFDBCluster)
	if err := c.Create(ctx, db); err != nil {
		t.Fatal(err)
	}
	before := refreshed(t, c, cp)
	r, _ := envReconciler(c, false)
	for _, s := range []installStep{stepApplyingStorage, stepAwaitingStorage} {
		step(t, r, refreshed(t, c, cp), s)
	}
	after := refreshed(t, c, cp)
	if after.ResourceVersion != before.ResourceVersion || after.Status.StorageClassName != "" {
		t.Fatalf("status changed: class %q, resourceVersion %s -> %s",
			after.Status.StorageClassName, before.ResourceVersion, after.ResourceVersion)
	}
	if objs := driverObjects(t, c); len(objs) != 0 {
		t.Fatalf("objects of the driver exist: %v", objs)
	}
}

// envFreshInstallAppliesTheDriver: a fresh install applies the driver and records its class (I-01).
func envFreshInstallAppliesTheDriver(t *testing.T, c client.Client) {
	ctx := context.Background()
	createTemporarily(t, c, vanillaNode)
	cp := envControlPlane(t, c, stepApplyingStorage)
	r, _ := envReconciler(c, false)
	if done, held := step(t, r, refreshed(t, c, cp), stepApplyingStorage); !done {
		t.Fatalf("held: %s", held)
	}
	envInstalled = refreshed(t, c, cp)
	if envInstalled.Status.StorageClassName != LocalStorageClassName {
		t.Fatalf("recorded class = %q", envInstalled.Status.StorageClassName)
	}
	objs := driverObjects(t, c)
	if len(objs) != 11 {
		t.Fatalf("driver objects = %v, want all 11", objs)
	}
	db := &unstructured.Unstructured{}
	db.SetGroupVersionKind(fdbClusterGVK)
	err := c.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: ComponentFDBCluster}, db)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the FoundationDBCluster exists before the plugin serves: %v", err)
	}
}

// envAnotherPassWritesNothing: another pass, or a restarted operator, writes nothing (I-03 I-04).
func envAnotherPassWritesNothing(t *testing.T, c client.Client) {
	before := driverObjects(t, c)
	cpBefore := refreshed(t, c, envInstalled).ResourceVersion
	for range 2 {
		r, _ := envReconciler(c, false)
		step(t, r, refreshed(t, c, envInstalled), stepApplyingStorage)
	}
	if after := driverObjects(t, c); !equalMaps(before, after) {
		t.Fatalf("objects changed:\n%v\n%v", before, after)
	}
	after := refreshed(t, c, envInstalled)
	if after.ResourceVersion != cpBefore || after.Status.StorageClassName != LocalStorageClassName {
		t.Fatalf("the ControlPlane changed: %s -> %s, class %q", cpBefore, after.ResourceVersion,
			after.Status.StorageClassName)
	}
}

// envTheClassIsReserved: the class is reserved for the control plane's namespace (I-05 I-06 I-07).
func envTheClassIsReserved(t *testing.T, c client.Client) {
	ctx := context.Background()
	other := freshNamespace(t, c)
	eventually(t, func() error {
		err := c.Create(ctx, classClaim(other), client.DryRunAll)
		if err == nil {
			return errors.New("a claim in another namespace was admitted")
		}
		if !strings.Contains(err.Error(), "reserved") {
			return err
		}
		return nil
	})
	if err := c.Create(ctx, classClaim(envInstalled.Namespace), client.DryRunAll); err != nil {
		t.Fatalf("a claim in the control plane's namespace was refused: %v", err)
	}
	if err := c.Create(ctx, classClaim(LocalStorageNamespace), client.DryRunAll); err == nil {
		t.Fatal("a claim in the plugin's namespace was admitted")
	}
}

// envARefusedSCCBindingFailsTheStep: a refused SCC binding fails the step with the API server's message (I-12).
func envARefusedSCCBindingFailsTheStep(t *testing.T, c client.Client) {
	ctx := context.Background()
	cp := envControlPlane(t, c, stepApplyingStorage)
	createTemporarily(t, c, vanillaNode)
	r, rec := envReconciler(sccRefusingClient{c}, true)
	_, _, err := r.performInstallStep(ctx, refreshed(t, c, cp), stepApplyingStorage, tasksHold{})
	if err == nil || !strings.Contains(err.Error(), "system:openshift:scc:privileged") {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if rec.count(ControlPlaneStorageUnavailable) != 1 {
		t.Fatal("no ControlPlaneStorageUnavailable event")
	}
	if msg := refreshed(t, c, cp).Status.Message; !strings.Contains(msg, "system:openshift:scc:privileged") {
		t.Fatalf("status.message = %q", msg)
	}
}

// envTheDatabaseWaitsForThePlugin: the database waits for the plugin (I-15).
func envTheDatabaseWaitsForThePlugin(t *testing.T, c client.Client) {
	ctx := context.Background()
	createTemporarily(t, c, vanillaNode)
	cp := envControlPlane(t, c, stepAwaitingStorage)
	cp.Status.StorageClassName = LocalStorageClassName
	if err := c.Status().Update(ctx, cp); err != nil {
		t.Fatal(err)
	}
	r, rec := envReconciler(c, false)
	if _, err := r.install(ctx, refreshed(t, c, cp), tasksHold{}); err != nil {
		t.Fatal(err)
	}
	if rec.count(AwaitingDependency) == 0 || refreshed(t, c, cp).Status.Step.State != string(stepAwaitingStorage) {
		t.Fatalf("the step did not hold: %+v", refreshed(t, c, cp).Status.Step)
	}

	var ds appsv1.DaemonSet
	if err := c.Get(ctx, client.ObjectKey{Namespace: LocalStorageNamespace, Name: localStorageName}, &ds); err != nil {
		t.Fatal(err)
	}
	ds.Status = appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, NumberReady: 3}
	if err := c.Status().Update(ctx, &ds); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b", "c"} {
		if err := c.Create(ctx, capacityOn(n, "20G")); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := r.install(ctx, refreshed(t, c, cp), tasksHold{}); err != nil {
			t.Fatal(err)
		}
	}
	db := &unstructured.Unstructured{}
	db.SetGroupVersionKind(fdbClusterGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: ComponentFDBCluster}, db); err != nil {
		t.Fatalf("the FoundationDBCluster was not applied once the plugin served: %v (step %s)",
			err, refreshed(t, c, cp).Status.Step.State)
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
