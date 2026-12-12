// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// U-01, U-03, U-10, U-41, and the controller half of the singleton, U-76 to
// U-80.
//
// The fake client does not implement server-side apply, so these exercise the
// object set, the ownership, the finalizer, and the refusals. That the apply
// takes a field from another manager is the API server's behavior and belongs
// in envtest, which is I-14.

package driver

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func reconcilerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := simplyblockv1alpha2.AddToScheme(s); err != nil {
		t.Fatalf("add simplyblock scheme: %v", err)
	}
	return s
}

func requestFor(d *simplyblockv1alpha2.SimplyblockDriver) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(d)}
}

// The object set is complete: every kind the design lists, and nothing else.
func TestDesiredCoversTheWholeObjectSet(t *testing.T) {
	// With csi-addons on, which is the largest set. TestCSIAddonsIsDeployedOnlyWhenEnabled
	// has the set without it.
	d := withCSIAddons(testDriver("simplyblock"))
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Scheme: reconcilerScheme(t), Snapshots: servingCluster}

	counts := map[string]int{}
	for _, obj := range desiredSet(t, r, d) {
		switch obj.(type) {
		case *corev1.ServiceAccount:
			counts["sa"]++
		case *corev1.ConfigMap:
			counts["cm"]++
		case *rbacv1.ClusterRole:
			counts["role"]++
		case *rbacv1.ClusterRoleBinding:
			counts["binding"]++
		case *rbacv1.Role:
			counts["namespacedRole"]++
		case *rbacv1.RoleBinding:
			counts["namespacedBinding"]++
		case *appsv1.DaemonSet:
			counts["ds"]++
		case *appsv1.StatefulSet:
			counts["sts"]++
		case *storagev1.CSIDriver:
			counts["csidriver"]++
		default:
			counts["other"]++
		}
	}

	want := map[string]int{
		// Six cluster roles: one per plugin, and one per API-server-facing sidecar.
		"sa": 2, "cm": 2, "role": 6, "binding": 7,
		"namespacedRole": 1, "namespacedBinding": 1,
		"ds": 1, "sts": 1, "csidriver": 1,
		// the VolumeSnapshotClass, which is unstructured
		"other": 1,
	}
	for kind, n := range want {
		if counts[kind] != n {
			t.Errorf("%s count = %d, want %d", kind, counts[kind], n)
		}
	}
}

// The credentials Secret is not in the set. The StorageCluster reconciler
// upserts it with one entry per cluster, and two controllers writing one object
// alternate its contents.
func TestTheCredentialsSecretIsNotOwnedHere(t *testing.T) {
	d := testDriver("simplyblock")
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Scheme: reconcilerScheme(t), Snapshots: servingCluster}

	for _, obj := range desiredSet(t, r, d) {
		if _, isSecret := obj.(*corev1.Secret); isSecret {
			t.Errorf("the deployment claims Secret %s, which another controller writes", obj.GetName())
		}
	}
}

// U-37: the snapshot class is in the set only when the deployment includes
// snapshot support.
func TestSnapshotClassFollowsTheToggle(t *testing.T) {
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Scheme: reconcilerScheme(t), Snapshots: servingCluster}

	enabled := testDriver("simplyblock")
	disabled := testDriver("simplyblock")
	off := false
	disabled.Spec.EnableVolumeSnapshots = &off

	if got := len(desiredSet(t, r, enabled)) - len(desiredSet(t, r, disabled)); got != 1 {
		t.Errorf("the toggle changed the object set by %d, want exactly the snapshot class", got)
	}
}

// Regression: 2026-10-06-csi-addons-sidecar-without-crds. The controller pod
// always carried the csi-addons sidecar, which publishes a CSIAddonsNode. On a
// cluster that serves no csiaddons.openshift.io CRDs, which is what the chart
// leaves it with unless csiaddons.create is set, the sidecar failed to create
// that object and restarted in a loop (18 restarts in two hours on a test
// cluster), with a Role and two bindings granted for nothing.
func TestCSIAddonsIsDeployedOnlyWhenEnabled(t *testing.T) {
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Scheme: reconcilerScheme(t), Snapshots: servingCluster}

	off := testDriver("simplyblock")
	on := testDriver("simplyblock")
	enable := true
	on.Spec.EnableCSIAddons = &enable

	for _, tc := range []struct {
		name string
		d    *simplyblockv1alpha2.SimplyblockDriver
		want bool
	}{
		{"unset", off, false},
		{"enabled", on, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := desiredSet(t, r, tc.d)
			n := names(tc.d)

			var role, binding, delegator, sidecar bool
			for _, obj := range objects {
				switch o := obj.(type) {
				case *rbacv1.Role:
					role = role || o.Name == n.csiAddonsRole
				case *rbacv1.RoleBinding:
					binding = binding || o.Name == n.roleBinding(csiAddonsComponent)
				case *rbacv1.ClusterRoleBinding:
					delegator = delegator || o.Name == n.clusterRoleBinding("csi-addons-auth-delegator")
				case *appsv1.StatefulSet:
					sidecar = containerNamed(o.Spec.Template.Spec.Containers, "csi-addons") != nil
				}
			}
			if role != tc.want || binding != tc.want || delegator != tc.want || sidecar != tc.want {
				t.Errorf("csi-addons role=%t binding=%t auth-delegator=%t sidecar=%t, want all %t",
					role, binding, delegator, sidecar, tc.want)
			}
		})
	}
}

// servingCluster is a cluster that serves the snapshot API, which is what every
// cluster this operator adopts is: the chart installs the kinds. The cases about
// a cluster that does not are in registration_test.go.
var servingCluster = fixedSnapshotAPI{served: true}

// desiredSet is the object set, with the error a detection failure would carry.
func desiredSet(
	t *testing.T, r *SimplyblockDriverReconciler, d *simplyblockv1alpha2.SimplyblockDriver,
) []client.Object {
	t.Helper()

	objects, err := r.desired(t.Context(), d, testImages)
	if err != nil {
		t.Fatalf("building the object set: %v", err)
	}
	return objects
}

// U-03 and U-62: every object comes out owned, by whichever mechanism its scope
// allows, and none comes out unowned.
func TestEveryAppliedObjectIsOwned(t *testing.T) {
	d := testDriver("simplyblock")
	scheme := reconcilerScheme(t)
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Scheme: scheme, Snapshots: servingCluster}

	for _, obj := range desiredSet(t, r, d) {
		if err := setOwnership(d, obj, scheme); err != nil {
			t.Fatalf("%T %s: %v", obj, obj.GetName(), err)
		}
		owned := len(obj.GetOwnerReferences()) > 0 || mayDelete(obj)
		if !owned {
			t.Errorf("%T %s comes out owned by nobody", obj, obj.GetName())
		}
		if obj.GetNamespace() == "" && len(obj.GetOwnerReferences()) > 0 {
			t.Errorf("cluster-scoped %s carries an owner reference it cannot be collected through", obj.GetName())
		}
	}
}

// U-76 to U-78: an object that is not the oldest applies nothing, holds at
// Installing, and says which object holds the deployment.
func TestASecondDriverAppliesNothing(t *testing.T) {
	scheme := reconcilerScheme(t)

	older := testDriver("simplyblock")
	older.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	younger := testDriver("second")
	younger.CreationTimestamp = metav1.NewTime(time.Now())

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(older, younger).
		WithStatusSubresource(older, younger).
		Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c, Scheme: scheme}

	if _, err := r.Reconcile(context.Background(), requestFor(younger)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var ds appsv1.DaemonSet
	err := c.Get(context.Background(),
		client.ObjectKey{Namespace: younger.Namespace, Name: names(younger).nodeDaemonSet}, &ds)
	if err == nil {
		t.Error("the second driver applied a DaemonSet")
	}

	var got simplyblockv1alpha2.SimplyblockDriver
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(younger), &got); err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if got.Status.Phase != simplyblockv1alpha2.SimplyblockDriverPhaseInstalling {
		t.Errorf("phase = %q, want Installing", got.Status.Phase)
	}
	if got.Status.Message == "" {
		t.Error("the refusal says nothing about which object holds the deployment")
	}
}

// U-79: both callers break a creation-timestamp tie the same way, which is what
// keeps the webhook and the controller from alternating.
func TestATieIsBrokenTheSameWayEveryTime(t *testing.T) {
	at := metav1.NewTime(time.Now())

	a := testDriver("aaa")
	a.Namespace = "ns-b"
	a.CreationTimestamp = at
	b := testDriver("zzz")
	b.Namespace = "ns-a"
	b.CreationTimestamp = at

	first := DeploymentHolder([]simplyblockv1alpha2.SimplyblockDriver{*a, *b})
	second := DeploymentHolder([]simplyblockv1alpha2.SimplyblockDriver{*b, *a})

	if first.Namespace != second.Namespace || first.Name != second.Name {
		t.Fatalf("list order changed the holder: %s/%s against %s/%s",
			first.Namespace, first.Name, second.Namespace, second.Name)
	}
	if first.Namespace != "ns-a" {
		t.Errorf("holder = %s/%s, want the lexicographically first namespace",
			first.Namespace, first.Name)
	}
}

// U-41 and I-17: the finalizer removes the cluster-scoped objects this
// controller marked, leaves one another controller marked, and releases itself
// on every path.
func TestFinalizerRemovesOnlyWhatThisControllerMarked(t *testing.T) {
	scheme := reconcilerScheme(t)

	d := testDriver("simplyblock")
	d.Finalizers = []string{driverFinalizer}
	now := metav1.NewTime(time.Now())
	d.DeletionTimestamp = &now
	n := names(d)

	ours := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{
		Name:   n.clusterRole("node"),
		Labels: map[string]string{managedByLabel: managedByValue},
	}}
	theirs := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{
		Name:   n.clusterRole("provisioner"),
		Labels: map[string]string{managedByLabel: "storagepool"},
	}}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(d, ours, theirs).
		WithStatusSubresource(d).
		Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c, Scheme: scheme}

	if err := r.finalize(context.Background(), d); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	var check rbacv1.ClusterRole
	if err := c.Get(context.Background(), client.ObjectKey{Name: ours.Name}, &check); err == nil {
		t.Errorf("%s survived, and nothing else will remove it", ours.Name)
	}
	if err := c.Get(context.Background(), client.ObjectKey{Name: theirs.Name}, &check); err != nil {
		t.Errorf("%s was deleted, and it belongs to another controller: %v", theirs.Name, err)
	}
}

// The counts reach status, not only the phase. A phase without them sends a
// reader to kubectl describe to learn which worker is short.
func TestStatusCarriesTheCounts(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := testDriver("simplyblock")
	n := names(d)

	node := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: n.nodeDaemonSet, Namespace: d.Namespace},
		Status:     appsv1.DaemonSetStatus{NumberReady: 2, DesiredNumberScheduled: 3},
	}
	controller := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: n.controllerStatefulSet, Namespace: d.Namespace},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
	}
	registration := &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: n.csiDriver}}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(d, node, controller, registration).
		WithStatusSubresource(d).
		Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c, Scheme: scheme}

	h, err := r.observe(context.Background(), d)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if err := r.setHealth(context.Background(), d, h); err != nil {
		t.Fatalf("setHealth: %v", err)
	}

	var got simplyblockv1alpha2.SimplyblockDriver
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(d), &got); err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if got.Status.Phase != simplyblockv1alpha2.SimplyblockDriverPhaseDegraded {
		t.Errorf("phase = %q, want Degraded", got.Status.Phase)
	}
	if got.Status.NodesReady != 2 || got.Status.NodesTotal != 3 {
		t.Errorf("counts = %d/%d, want 2/3", got.Status.NodesReady, got.Status.NodesTotal)
	}
	if !got.Status.ControllerReady {
		t.Error("controllerReady is false with a ready replica")
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
}

// A registration that is missing holds the deployment at Installing even with
// both plugins up, because a kubelet that never saw the driver will not ask it
// for anything.
func TestMissingRegistrationHoldsAtInstalling(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := testDriver("simplyblock")
	n := names(d)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(d,
			&appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Name: n.nodeDaemonSet, Namespace: d.Namespace},
				Status:     appsv1.DaemonSetStatus{NumberReady: 3, DesiredNumberScheduled: 3},
			},
			&appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: n.controllerStatefulSet, Namespace: d.Namespace},
				Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1},
			}).
		WithStatusSubresource(d).
		Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c, Scheme: scheme}

	h, err := r.observe(context.Background(), d)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if h.phase != simplyblockv1alpha2.SimplyblockDriverPhaseInstalling {
		t.Errorf("phase = %q, want Installing without a registration", h.phase)
	}
}

// A stale cache that lists no drivers must not stall the install. Refusing on an
// empty holder would hold the object at Installing behind a message naming
// nobody, and the object this reconcile just read is evidence enough that one
// exists.
func TestAnEmptyHolderIsNotADuplicate(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := testDriver("simplyblock")

	if got := (client.ObjectKey{}); got.Name != "" {
		t.Fatalf("the zero key is not zero: %v", got)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d).WithStatusSubresource(d).Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c, Scheme: scheme, Snapshots: servingCluster}

	if _, err := r.Reconcile(context.Background(), requestFor(d)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var got simplyblockv1alpha2.SimplyblockDriver
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(d), &got); err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if contains(got.Status.Message, "holds it") {
		t.Errorf("the only driver was refused as a duplicate: %q", got.Status.Message)
	}
}

// Turning csi-addons off stops applying its Role and bindings, and removes the
// ones applied while it was on: left behind, they grant the controller's account
// permissions for a sidecar that no longer runs.
func TestTurningCSIAddonsOffRemovesItsRBAC(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := withCSIAddons(testDriver("simplyblock"))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d).WithStatusSubresource(d).Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c, Scheme: scheme, Snapshots: servingCluster}
	n := names(d)
	objects := func() []client.Object {
		return []client.Object{
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: n.csiAddonsRole, Namespace: d.Namespace}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: n.roleBinding(csiAddonsComponent), Namespace: d.Namespace}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: n.clusterRoleBinding("csi-addons-auth-delegator")}},
		}
	}

	reconcileOnce(t, r, d)
	for _, obj := range objects() {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatalf("%T %s not applied with csi-addons on: %v", obj, obj.GetName(), err)
		}
	}

	var live simplyblockv1alpha2.SimplyblockDriver
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(d), &live); err != nil {
		t.Fatal(err)
	}
	off := false
	live.Spec.EnableCSIAddons = &off
	if err := c.Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, &live)

	for _, obj := range objects() {
		err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)
		if !apierrors.IsNotFound(err) {
			t.Errorf("%T %s still there with csi-addons off (err %v)", obj, obj.GetName(), err)
		}
	}
}

// snapshotClassGone reports whether the deployment's snapshot class is absent.
func snapshotClassGone(t *testing.T, c client.Client, d *simplyblockv1alpha2.SimplyblockDriver) bool {
	t.Helper()
	class := &unstructured.Unstructured{}
	class.SetGroupVersionKind(volumeSnapshotClassGVK)
	err := c.Get(t.Context(), client.ObjectKey{Name: names(d).snapshotClass}, class)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("reading the snapshot class: %v", err)
	}
	return apierrors.IsNotFound(err)
}

// disableSnapshots turns the deployment's snapshot support off.
func disableSnapshots(t *testing.T, c client.Client, d *simplyblockv1alpha2.SimplyblockDriver) *simplyblockv1alpha2.SimplyblockDriver {
	t.Helper()
	var live simplyblockv1alpha2.SimplyblockDriver
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(d), &live); err != nil {
		t.Fatal(err)
	}
	off := false
	live.Spec.EnableVolumeSnapshots = &off
	if err := c.Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	return &live
}

// Turning snapshots off removes the snapshot class applied while they were on:
// left behind, it keeps taking new VolumeSnapshots for a deployment that no
// longer offers them. Existing snapshots do not need it, since their content
// carries the driver and the deletion policy itself.
func TestTurningSnapshotsOffRemovesTheSnapshotClass(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := testDriver("simplyblock")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d).WithStatusSubresource(d).Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c, Scheme: scheme, Snapshots: servingCluster}

	reconcileOnce(t, r, d)
	if snapshotClassGone(t, c, d) {
		t.Fatal("no snapshot class was applied with snapshots on")
	}

	reconcileOnce(t, r, disableSnapshots(t, c, d))

	if !snapshotClassGone(t, c, d) {
		t.Error("the snapshot class is still there with snapshots off")
	}
}

// A class of the same name this deployment did not mark is somebody else's,
// and turning snapshots off leaves it alone.
func TestTurningSnapshotsOffKeepsAClassNotItsOwn(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := testDriver("simplyblock")
	off := false
	d.Spec.EnableVolumeSnapshots = &off
	foreign := volumeSnapshotClass(d)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d, foreign).WithStatusSubresource(d).Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c, Scheme: scheme, Snapshots: servingCluster}

	reconcileOnce(t, r, d)

	if snapshotClassGone(t, c, d) {
		t.Error("a snapshot class this deployment did not mark was deleted")
	}
}
