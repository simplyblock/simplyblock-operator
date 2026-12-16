// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for changed block tracking: the external-snapshot-metadata sidecar,
// the Service and certificate it is reached through, its RBAC, and the
// SnapshotMetadataService object that tells backup tools where it is.

package driver

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func withSnapshotMetadata(d *simplyblockv1alpha2.SimplyblockDriver) *simplyblockv1alpha2.SimplyblockDriver {
	d.Spec.EnableSnapshotMetadata = ptr.To(true)
	return d
}

// snapshotMetadataObjects picks the snapshot-metadata objects out of a set.
type snapshotMetadataObjects struct {
	sidecar     *corev1.Container
	pod         *corev1.PodSpec
	service     *corev1.Service
	certificate *unstructured.Unstructured
	runnerRole  *rbacv1.ClusterRole
	clientRole  *rbacv1.ClusterRole
	binding     *rbacv1.ClusterRoleBinding
}

func pickSnapshotMetadata(d *simplyblockv1alpha2.SimplyblockDriver, objects []client.Object) snapshotMetadataObjects {
	n := names(d)
	var got snapshotMetadataObjects
	for _, obj := range objects {
		switch o := obj.(type) {
		case *appsv1.StatefulSet:
			got.pod = &o.Spec.Template.Spec
			got.sidecar = containerNamed(o.Spec.Template.Spec.Containers, snapshotMetadataContainer)
		case *corev1.Service:
			if o.Name == n.snapshotMetadataService {
				got.service = o
			}
		case *unstructured.Unstructured:
			if o.GetKind() == "Certificate" && o.GetName() == n.snapshotMetadataService {
				got.certificate = o
			}
		case *rbacv1.ClusterRole:
			switch o.Name {
			case n.clusterRole(snapshotMetadataComponent):
				got.runnerRole = o
			case n.clusterRole(snapshotMetadataClientComponent):
				got.clientRole = o
			}
		case *rbacv1.ClusterRoleBinding:
			if o.Name == n.clusterRoleBinding(snapshotMetadataComponent) {
				got.binding = o
			}
		}
	}
	return got
}

func TestSnapshotMetadataIsDeployedOnlyWhenEnabled(t *testing.T) {
	r := &SimplyblockDriverReconciler{Scheme: reconcilerScheme(t), Snapshots: servingCluster}

	off := pickSnapshotMetadata(testDriver("simplyblock"), desiredSet(t, r, testDriver("simplyblock")))
	if off.sidecar != nil || off.service != nil || off.certificate != nil ||
		off.runnerRole != nil || off.clientRole != nil || off.binding != nil {
		t.Errorf("unset: sidecar=%t service=%t certificate=%t runner=%t client=%t binding=%t, want none",
			off.sidecar != nil, off.service != nil, off.certificate != nil,
			off.runnerRole != nil, off.clientRole != nil, off.binding != nil)
	}

	d := withSnapshotMetadata(testDriver("simplyblock"))
	on := pickSnapshotMetadata(d, desiredSet(t, r, d))
	if on.sidecar == nil || on.service == nil || on.certificate == nil ||
		on.runnerRole == nil || on.clientRole == nil || on.binding == nil {
		t.Errorf("enabled: sidecar=%t service=%t certificate=%t runner=%t client=%t binding=%t, want all",
			on.sidecar != nil, on.service != nil, on.certificate != nil,
			on.runnerRole != nil, on.clientRole != nil, on.binding != nil)
	}
}

func TestSnapshotMetadataSidecarIsAddressedToThisDriverOverTLS(t *testing.T) {
	r := &SimplyblockDriverReconciler{Scheme: reconcilerScheme(t), Snapshots: servingCluster}
	d := withSnapshotMetadata(testDriver("simplyblock"))
	got := pickSnapshotMetadata(d, desiredSet(t, r, d))
	if got.sidecar == nil {
		t.Fatal("no snapshot-metadata sidecar")
	}

	if got.sidecar.Image != defaultSnapshotMetadataImage {
		t.Errorf("image = %q, want the pinned %q", got.sidecar.Image, defaultSnapshotMetadataImage)
	}
	for flag, want := range map[string]string{
		"--csi-address": controllerSocketPath,
		"--port":        "50051",
		"--tls-cert":    snapshotMetadataCertDir + "/tls.crt",
		"--tls-key":     snapshotMetadataCertDir + "/tls.key",
		"--audience":    driverName(d),
	} {
		if v, ok := argValue(got.sidecar, flag); !ok || v != want {
			t.Errorf("%s = %q, want %q", flag, v, want)
		}
	}
	// The sidecar's own default is :8080, which the health monitor's
	// container already declares in this pod.
	if v, ok := argValue(got.sidecar, "--http-endpoint"); !ok || v == ":8080" {
		t.Errorf("--http-endpoint = %q, want one that does not collide with the health monitor", v)
	}

	var secret string
	for _, v := range got.pod.Volumes {
		if v.Secret != nil && v.Secret.SecretName == names(d).snapshotMetadataSecret {
			secret = v.Name
		}
	}
	if secret == "" {
		t.Fatalf("no pod volume mounts Secret %s", names(d).snapshotMetadataSecret)
	}
	mounted := map[string]string{}
	for _, m := range got.sidecar.VolumeMounts {
		mounted[m.Name] = m.MountPath
	}
	if mounted["socket-dir"] != socketDir || mounted[secret] != snapshotMetadataCertDir {
		t.Errorf("mounts = %v, want socket-dir at %s and %s at %s",
			mounted, socketDir, secret, snapshotMetadataCertDir)
	}
}

// The positional tweaks in controllerStatefulSet still land on the
// snapshotter and the health monitor with every optional sidecar on.
func TestOptionalSidecarsKeepThePositionalTweaksInPlace(t *testing.T) {
	d := withSnapshotMetadata(withCSIAddons(testDriver("simplyblock")))
	containers := controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers

	snapshotter := containerNamed(containers, "csi-snapshotter")
	if snapshotter.SecurityContext == nil || snapshotter.SecurityContext.Privileged == nil || !*snapshotter.SecurityContext.Privileged {
		t.Error("csi-snapshotter is no longer privileged")
	}
	monitor := containerNamed(containers, "csi-health-monitor")
	if len(monitor.Ports) != 1 || monitor.Ports[0].ContainerPort != 8080 {
		t.Errorf("csi-health-monitor ports = %v, want 8080", monitor.Ports)
	}
}

func TestSnapshotMetadataServiceAndCertificateMatchTheSidecar(t *testing.T) {
	r := &SimplyblockDriverReconciler{Scheme: reconcilerScheme(t), Snapshots: servingCluster}
	d := withSnapshotMetadata(testDriver("simplyblock"))
	got := pickSnapshotMetadata(d, desiredSet(t, r, d))
	if got.service == nil {
		t.Fatal("service missing")
	}
	certificate := snapshotMetadataCertificate(d)

	svc := got.service
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 6443 ||
		svc.Spec.Ports[0].TargetPort != intstr.FromInt32(50051) {
		t.Errorf("ports = %v, want 6443 to 50051", svc.Spec.Ports)
	}
	sts := controllerStatefulSet(d, testImage)
	for k, v := range svc.Spec.Selector {
		if sts.Spec.Template.Labels[k] != v {
			t.Errorf("selector %s=%s does not match the controller pod", k, v)
		}
	}

	secretName, _, _ := unstructured.NestedString(certificate.Object, "spec", "secretName")
	if secretName != names(d).snapshotMetadataSecret {
		t.Errorf("certificate secretName = %q, want %q", secretName, names(d).snapshotMetadataSecret)
	}
	dnsNames, _, _ := unstructured.NestedStringSlice(certificate.Object, "spec", "dnsNames")
	host := strings.Split(snapshotMetadataAddress(d), ":")[0]
	if !slices.Contains(dnsNames, host) {
		t.Errorf("certificate dnsNames = %v, missing %q the address names", dnsNames, host)
	}
	if want := "simplyblock-csi-snapshot-metadata.simplyblock.svc:6443"; snapshotMetadataAddress(d) != want {
		t.Errorf("address = %q, want %q", snapshotMetadataAddress(d), want)
	}
}

func hasRule(rules []rbacv1.PolicyRule, group, resource, verb string) bool {
	for _, r := range rules {
		if slices.Contains(r.APIGroups, group) && slices.Contains(r.Resources, resource) &&
			slices.Contains(r.Verbs, verb) {
			return true
		}
	}
	return false
}

func TestSnapshotMetadataRBAC(t *testing.T) {
	r := &SimplyblockDriverReconciler{Scheme: reconcilerScheme(t), Snapshots: servingCluster}
	d := withSnapshotMetadata(testDriver("simplyblock"))
	got := pickSnapshotMetadata(d, desiredSet(t, r, d))
	if got.runnerRole == nil || got.clientRole == nil || got.binding == nil {
		t.Fatal("RBAC missing")
	}

	for _, want := range [][3]string{
		{"authentication.k8s.io", "tokenreviews", "create"},
		{"authorization.k8s.io", "subjectaccessreviews", "create"},
		{"cbt.storage.k8s.io", "snapshotmetadataservices", "get"},
		{"cbt.storage.k8s.io", "snapshotmetadataservices", "list"},
		{"snapshot.storage.k8s.io", "volumesnapshots", "get"},
		{"snapshot.storage.k8s.io", "volumesnapshotcontents", "get"},
	} {
		if !hasRule(got.runnerRole.Rules, want[0], want[1], want[2]) {
			t.Errorf("the sidecar's role lacks %s %s/%s", want[2], want[0], want[1])
		}
	}
	for _, want := range [][3]string{
		{"cbt.storage.k8s.io", "snapshotmetadataservices", "get"},
		{"snapshot.storage.k8s.io", "volumesnapshots", "get"},
		{"snapshot.storage.k8s.io", "volumesnapshotcontents", "get"},
	} {
		if !hasRule(got.clientRole.Rules, want[0], want[1], want[2]) {
			t.Errorf("the client role lacks %s %s/%s", want[2], want[0], want[1])
		}
	}
	if hasRule(got.clientRole.Rules, "authentication.k8s.io", "tokenreviews", "create") {
		t.Error("the client role grants token reviews, which only the sidecar needs")
	}

	b := got.binding
	if b.RoleRef.Name != got.runnerRole.Name || len(b.Subjects) != 1 ||
		b.Subjects[0].Name != names(d).controllerServiceAccount || b.Subjects[0].Namespace != d.Namespace {
		t.Errorf("binding = %+v, want the runner role bound to the controller's account", b)
	}
}

func snapshotMetadataServiceOf(t *testing.T, c client.Client, d *simplyblockv1alpha2.SimplyblockDriver) (*unstructured.Unstructured, error) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(snapshotMetadataServiceGVK)
	err := c.Get(t.Context(), client.ObjectKey{Name: driverName(d)}, u)
	return u, err
}

func servingSecret(d *simplyblockv1alpha2.SimplyblockDriver, ca []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: names(d).snapshotMetadataSecret, Namespace: d.Namespace},
		Data:       map[string][]byte{"ca.crt": ca, "tls.crt": []byte("cert"), "tls.key": []byte("key")},
	}
}

func TestSnapshotMetadataServiceObjectCarriesTheCA(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := withSnapshotMetadata(testDriver("simplyblock"))
	ca := []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(d, servingSecret(d, ca)).WithStatusSubresource(d).Build()
	r := &SimplyblockDriverReconciler{Client: c, Scheme: scheme, Snapshots: servingCluster}

	reconcileOnce(t, r, d)

	sms, err := snapshotMetadataServiceOf(t, c, d)
	if err != nil {
		t.Fatalf("SnapshotMetadataService %s: %v", driverName(d), err)
	}
	for field, want := range map[string]string{
		"address":  snapshotMetadataAddress(d),
		"caCert":   base64.StdEncoding.EncodeToString(ca),
		"audience": driverName(d),
	} {
		if got, _, _ := unstructured.NestedString(sms.Object, "spec", field); got != want {
			t.Errorf("spec.%s = %q, want %q", field, got, want)
		}
	}
	// The control plane computes a delta from the base snapshot itself, so a
	// backup tool that deletes it gets a full backup every time.
	if got, found, _ := unstructured.NestedBool(sms.Object, "spec", "requireBaseSnapshotForDelta"); !found || !got {
		t.Errorf("spec.requireBaseSnapshotForDelta = %v (set: %v), want true", got, found)
	}
	if !mayDelete(sms) {
		t.Error("the object does not carry this controller's label, so nothing would remove it")
	}
}

// Before cert-manager has issued the serving certificate there is no CA to
// publish, and an object without one is an object clients cannot use.
func TestNoSnapshotMetadataServiceBeforeTheCertificateIsIssued(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := withSnapshotMetadata(testDriver("simplyblock"))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d).WithStatusSubresource(d).Build()
	r := &SimplyblockDriverReconciler{Client: c, Scheme: scheme, Snapshots: servingCluster}

	reconcileOnce(t, r, d)

	if _, err := snapshotMetadataServiceOf(t, c, d); !apierrors.IsNotFound(err) {
		t.Errorf("SnapshotMetadataService written without a CA (err %v)", err)
	}
}

// A cluster without the cbt.storage.k8s.io CRD still gets the sidecar, and
// the reconcile carries on and says why backup tools cannot find it.
func TestMissingSnapshotMetadataCRDIsReportedNotFatal(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := withSnapshotMetadata(testDriver("simplyblock"))
	noKind := func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		if u, ok := obj.(interface{ GetKind() string }); ok && u.GetKind() == snapshotMetadataServiceGVK.Kind {
			return &meta.NoKindMatchError{GroupKind: snapshotMetadataServiceGVK.GroupKind()}
		}
		return c.Apply(ctx, obj, opts...)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(d, servingSecret(d, []byte("ca"))).WithStatusSubresource(d).
		WithInterceptorFuncs(interceptor.Funcs{Apply: noKind}).Build()
	rec := events.NewFakeRecorder(16)
	r := &SimplyblockDriverReconciler{Client: c, Scheme: scheme, Snapshots: servingCluster, Recorder: rec}

	reconcileOnce(t, r, d)

	var reported bool
	for len(rec.Events) > 0 {
		if strings.Contains(<-rec.Events, reasonSnapshotMetadataCRDMissing) {
			reported = true
		}
	}
	if !reported {
		t.Errorf("no %s event", reasonSnapshotMetadataCRDMissing)
	}
}

func TestTurningSnapshotMetadataOffRemovesIt(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := withSnapshotMetadata(testDriver("simplyblock"))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(d, servingSecret(d, []byte("ca"))).WithStatusSubresource(d).Build()
	r := &SimplyblockDriverReconciler{Client: c, Scheme: scheme, Snapshots: servingCluster}
	n := names(d)
	certificate := &unstructured.Unstructured{}
	certificate.SetGroupVersionKind(certificateGVK)
	certificate.SetName(n.snapshotMetadataService)
	certificate.SetNamespace(d.Namespace)
	objects := []client.Object{
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: n.snapshotMetadataService, Namespace: d.Namespace}},
		certificate,
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: n.clusterRole(snapshotMetadataComponent)}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: n.clusterRole(snapshotMetadataClientComponent)}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: n.clusterRoleBinding(snapshotMetadataComponent)}},
	}

	reconcileOnce(t, r, d)
	for _, obj := range objects {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatalf("%T %s not applied with snapshot metadata on: %v", obj, obj.GetName(), err)
		}
	}
	if _, err := snapshotMetadataServiceOf(t, c, d); err != nil {
		t.Fatalf("SnapshotMetadataService not applied: %v", err)
	}

	var live simplyblockv1alpha2.SimplyblockDriver
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(d), &live); err != nil {
		t.Fatal(err)
	}
	live.Spec.EnableSnapshotMetadata = ptr.To(false)
	if err := c.Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, &live)

	for _, obj := range objects {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("%T %s still there with snapshot metadata off (err %v)", obj, obj.GetName(), err)
		}
	}
	if _, err := snapshotMetadataServiceOf(t, c, d); !apierrors.IsNotFound(err) {
		t.Errorf("SnapshotMetadataService still there with snapshot metadata off (err %v)", err)
	}
}

// The controller pod starts before cert-manager issues the serving
// certificate, and when it never does: only the sidecar waits for it, while
// provisioning, attach, resize, and snapshots carry on.
func TestSnapshotMetadataSecretVolumeIsOptional(t *testing.T) {
	r := &SimplyblockDriverReconciler{Scheme: reconcilerScheme(t), Snapshots: servingCluster}
	d := withSnapshotMetadata(testDriver("simplyblock"))
	got := pickSnapshotMetadata(d, desiredSet(t, r, d))
	if got.pod == nil {
		t.Fatal("no controller pod")
	}
	for _, v := range got.pod.Volumes {
		if v.Name != snapshotMetadataVolumeName {
			continue
		}
		if v.Secret == nil || v.Secret.Optional == nil || !*v.Secret.Optional {
			t.Errorf("volume %s = %+v, want an optional Secret", v.Name, v.Secret)
		}
		return
	}
	t.Fatalf("no %s volume", snapshotMetadataVolumeName)
}

// A cluster without cert-manager cannot apply the Certificate. The rest of
// the driver is applied, and an event says why the sidecar has no
// certificate, as for the missing cbt CRD.
func TestMissingCertManagerIsReportedNotFatal(t *testing.T) {
	scheme := reconcilerScheme(t)
	d := withSnapshotMetadata(testDriver("simplyblock"))
	noKind := func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		if u, ok := obj.(interface{ GetKind() string }); ok && u.GetKind() == certificateGVK.Kind {
			return &meta.NoKindMatchError{GroupKind: certificateGVK.GroupKind()}
		}
		return c.Apply(ctx, obj, opts...)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d).WithStatusSubresource(d).
		WithInterceptorFuncs(interceptor.Funcs{Apply: noKind}).Build()
	rec := events.NewFakeRecorder(16)
	r := &SimplyblockDriverReconciler{Client: c, Scheme: scheme, Snapshots: servingCluster, Recorder: rec}

	reconcileOnce(t, r, d)

	var reported bool
	for len(rec.Events) > 0 {
		if strings.Contains(<-rec.Events, "SnapshotMetadataCertManagerMissing") {
			reported = true
		}
	}
	if !reported {
		t.Error("no SnapshotMetadataCertManagerMissing event")
	}
}
