// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that a managed control plane runs its Prometheus through the
// prometheus-operator, scraping what the install runs, and that an upgrade
// copies the old Prometheus's data before replacing it.

package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func findTyped[T client.Object](t *testing.T, objects []client.Object, name string) T {
	t.Helper()
	for _, obj := range objects {
		if typed, ok := obj.(T); ok && obj.GetName() == name {
			return typed
		}
	}
	var zero T
	t.Fatalf("no %T named %s in the install", zero, name)
	return zero
}

func findUnstructured(t *testing.T, objects []client.Object, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, obj := range objects {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == kind && u.GetName() == name {
			return u
		}
	}
	t.Fatalf("no %s %s in the install", kind, name)
	return nil
}

// Prometheus runs through the prometheus-operator: a Prometheus resource under
// the account the management API trusts, and one monitor per scrape job.
func TestTheInstallRunsPrometheusThroughThePrometheusOperator(t *testing.T) {
	objects := managementAPIObjects(monitoredControlPlane())
	for _, obj := range objects {
		if _, ok := obj.(*appsv1.StatefulSet); ok && obj.GetName() == ComponentPrometheus {
			t.Error("the install still carries its own Prometheus StatefulSet")
		}
	}

	prom := findUnstructured(t, objects, "Prometheus", "simplyblock")
	if sa, _, _ := unstructured.NestedString(prom.Object, "spec", "serviceAccountName"); sa != prometheusServiceAccount {
		t.Errorf("Prometheus runs as %q, want %q", sa, prometheusServiceAccount)
	}
	if r, _, _ := unstructured.NestedString(prom.Object, "spec", "retention"); r != "90d" {
		t.Errorf("retention = %q, want 90d, the history the Thanos compactor kept", r)
	}

	for _, obj := range objects {
		if obj.GetObjectKind().GroupVersionKind().Kind == "ScrapeConfig" {
			t.Error("the install applies a ScrapeConfig, a v1alpha1 kind OpenShift does not serve")
		}
	}
	job, mounted := scrapeJob(t, objects)
	if !strings.Contains(job, "targets: ['simplyblock-webappapi:5000']") {
		t.Errorf("the job does not target the management API Service once:\n%s", job)
	}
	if !strings.Contains(job, "credentials_file: /etc/prometheus/secrets/"+prometheusTokenSecret+"/token") ||
		!slices.Contains(mounted, prometheusTokenSecret) {
		t.Errorf("the job does not read the mounted %s (mounted %v):\n%s", prometheusTokenSecret, mounted, job)
	}
	secret := findTyped[*corev1.Secret](t, objects, prometheusTokenSecret)
	if secret.Type != corev1.SecretTypeServiceAccountToken ||
		secret.Annotations[corev1.ServiceAccountNameKey] != prometheusServiceAccount {
		t.Errorf("token Secret %s is %s for %q, want a token of %s",
			prometheusTokenSecret, secret.Type, secret.Annotations[corev1.ServiceAccountNameKey], prometheusServiceAccount)
	}
	findUnstructured(t, objects, "ServiceMonitor", ComponentFDBExporter)
	findUnstructured(t, objects, "PodMonitor", "simplyblock-rebalancer-probe")
}

// scrapeJob is the management API job the Prometheus resource reads from its
// additional scrape configuration, and the Secrets it mounts.
func scrapeJob(t *testing.T, objects []client.Object) (string, []string) {
	t.Helper()
	prom := findUnstructured(t, objects, "Prometheus", prometheusName)
	ref, _, _ := unstructured.NestedStringMap(prom.Object, "spec", "additionalScrapeConfigs")
	if ref["name"] == "" {
		t.Fatal("the Prometheus resource names no additional scrape configuration")
	}
	mounted, _, _ := unstructured.NestedStringSlice(prom.Object, "spec", "secrets")
	return findTyped[*corev1.Secret](t, objects, ref["name"]).StringData[ref["key"]], mounted
}

// The data directory is the volume itself: a local-path volume is not mounted
// by subPath. A subPath is made by the kubelet where the kubelet sees the
// volume, and on Talos the kubelet does not see /var/local-path-provisioner.
func TestPrometheusMountsItsVolumeWithoutASubPath(t *testing.T) {
	prom := findUnstructured(t, managementAPIObjects(localControlPlane()), "Prometheus", "simplyblock")

	if off, _, _ := unstructured.NestedBool(prom.Object, "spec", "storage", "disableMountSubPath"); !off {
		t.Error("the volume is mounted by the prometheus-operator's subdirectory")
	}
	if _, found, _ := unstructured.NestedMap(prom.Object, "spec", "storage", "volumeClaimTemplate", "spec"); !found {
		t.Error("the claim is gone from the storage spec")
	}
	if inits, found, _ := unstructured.NestedSlice(prom.Object, "spec", "initContainers"); found {
		t.Errorf("init containers = %v, want none", inits)
	}
}

// The copy of an upgrade lands where the data directory is.
func TestTheUpgradeCopyWritesToTheTopOfTheNewVolume(t *testing.T) {
	job := prometheusCopyJobObject(localControlPlane())
	script := job.Spec.Template.Spec.Containers[0].Command[2]
	if strings.Contains(script, "prometheus-db") {
		t.Errorf("the copy still writes into the subdirectory: %s", script)
	}
	if !strings.Contains(script, "cp -R /old/. /new/") {
		t.Errorf("the copy does not write to the top of the volume: %s", script)
	}
}

// Prometheus is watched, and a Prometheus at zero degrades the control plane
// rather than making it unavailable.
func TestPrometheusIsANonEssentialComponent(t *testing.T) {
	for _, comp := range componentTable {
		if comp.name == ComponentPrometheus {
			if comp.essential || comp.kind != kindStatefulSet {
				t.Errorf("Prometheus is %+v, want a non-essential StatefulSet", comp)
			}
			return
		}
	}
	t.Error("Prometheus is not in the component table")
}

// Both images are pinned and listed for mirroring.
func TestPrometheusImagesAreListedForMirroring(t *testing.T) {
	raw, err := os.ReadFile("../../prerequisites/related-images.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{prometheusImage} {
		if !strings.Contains(ref, "@sha256:") {
			t.Errorf("%s is not pinned by digest", ref)
		}
		if !strings.Contains(string(raw), ref) {
			t.Errorf("%s is missing from related-images.yaml", ref)
		}
	}
}

// Regression: 2026-11-10-prometheus-borrowed-identity. Under mutual TLS every
// client presents its own certificate, and Prometheus presented the management
// API's serving certificate, so it held the server's key and the server could
// not tell its scraper from itself.
func TestPrometheusPresentsItsOwnClientCertificate(t *testing.T) {
	cp := aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})
	if !cp.Spec.Source.Local.RequiresClientCertificate() {
		t.Fatal("the default control plane is expected to require client certificates")
	}
	objects := managementAPIObjects(cp)

	job, mounted := scrapeJob(t, objects)
	if !strings.Contains(job, "cert_file: /etc/prometheus/secrets/"+prometheusClientSecret+"/tls.crt") ||
		!slices.Contains(mounted, prometheusClientSecret) {
		t.Errorf("Prometheus does not present its own %s (mounted %v):\n%s", prometheusClientSecret, mounted, job)
	}

	var cert *unstructured.Unstructured
	for _, obj := range objects {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "Certificate" &&
			u.GetName() == prometheusClientCertificate {
			cert = u
		}
	}
	if cert == nil {
		t.Fatalf("no Certificate %s in the install", prometheusClientCertificate)
	}
	if got, _, _ := unstructured.NestedString(cert.Object, "spec", "secretName"); got != prometheusClientSecret {
		t.Errorf("the Certificate issues into %q, want %q", got, prometheusClientSecret)
	}
	usages, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "usages")
	if !slices.Contains(usages, "client auth") || slices.Contains(usages, "server auth") {
		t.Errorf("the Certificate's usages are %v, want client auth without server auth", usages)
	}
}

// Without mutual TLS there is nothing to present, so no client Certificate is
// issued. The OpenShift service CA signs serving certificates only, so that
// provider keeps the shared volume until #863 settles it.
func TestPrometheusClientCertificateOnlyUnderCertManagerMutualTLS(t *testing.T) {
	off := false
	for name, tls := range map[string]simplyblockv1alpha2.ControlPlaneTLS{
		"no mutual TLS": {EnableMutualTLS: &off},
		"OpenShift":     {Provider: simplyblockv1alpha2.ControlPlaneTLSOpenShift},
	} {
		for _, obj := range managementAPIObjects(aLocalControlPlane(tls)) {
			if obj.GetName() == prometheusClientCertificate {
				t.Errorf("%s: the install carries %T %s", name, obj, prometheusClientCertificate)
			}
		}
	}
}

// monitoringClient serves the prometheus-operator kinds, as a cluster with the
// prometheus-operator installed does.
func monitoringClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, gvk := range []schema.GroupVersionKind{prometheusGVK, serviceMonitorGVK, podMonitorGVK} {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithRESTMapper(mapper).WithObjects(objects...).Build()
}

func prometheusApplied(t *testing.T, c client.Client) bool {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(prometheusGVK)
	return c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: "simplyblock"}, u) == nil
}

// An upgrade stops the old Prometheus, copies its volume into the one the new
// Prometheus claims, and starts the new one only once the copy succeeded.
func TestAnUpgradeCopiesTheOldPrometheusBeforeReplacingIt(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	oldClaim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "storage-volume-simplyblock-prometheus-0", Namespace: testNamespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To("local-path"),
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("20Gi"),
			}},
		},
	}
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "simplyblock-prometheus-0", Namespace: testNamespace}}
	oldSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: ComponentPrometheus, Namespace: testNamespace}}
	c := monitoringClient(t, cp, oldClaim, oldPod, oldSet)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	apply := func() {
		t.Helper()
		if err := r.applyEverything(ctx, cp, tasksHold{}); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}

	apply()
	if err := c.Get(ctx, client.ObjectKeyFromObject(oldSet), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Errorf("the old StatefulSet is still there (%v), so the old Prometheus keeps writing", err)
	}
	var newClaim corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "prometheus-simplyblock-db-prometheus-simplyblock-0"}, &newClaim); err != nil {
		t.Fatalf("the new Prometheus's claim was not created: %v", err)
	}
	if newClaim.Spec.StorageClassName == nil || *newClaim.Spec.StorageClassName != "local-path" {
		t.Errorf("the new claim's class is %v, want the old claim's", newClaim.Spec.StorageClassName)
	}
	job := &batchv1.Job{}
	jobKey := client.ObjectKey{Namespace: testNamespace, Name: "simplyblock-prometheus-copy"}
	if err := c.Get(ctx, jobKey, job); err == nil {
		t.Error("the copy started while the old Prometheus pod still runs")
	}

	if err := c.Delete(ctx, oldPod); err != nil {
		t.Fatal(err)
	}
	apply()
	if err := c.Get(ctx, jobKey, job); err != nil {
		t.Fatalf("no copy Job once the old pod is gone: %v", err)
	}
	if prometheusApplied(t, c) {
		t.Error("the new Prometheus started before the copy finished")
	}

	job.Status.Succeeded = 1
	if err := c.Status().Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	apply()
	if !prometheusApplied(t, c) {
		t.Error("the new Prometheus was not started after the copy succeeded")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(oldClaim), &corev1.PersistentVolumeClaim{}); err != nil {
		t.Errorf("the old claim was removed: %v", err)
	}
}

// An upgrade removes the object store, its claim included: nothing reads it
// once Prometheus keeps its own history.
func TestAnUpgradeRemovesTheObjectStore(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	named := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: testNamespace} }
	leftovers := []client.Object{
		&appsv1.StatefulSet{ObjectMeta: named("simplyblock-minio")},
		&corev1.Service{ObjectMeta: named("simplyblock-minio")},
		&corev1.ConfigMap{ObjectMeta: named("simplyblock-objstore-config")},
		&corev1.PersistentVolumeClaim{ObjectMeta: named("minio-data-simplyblock-minio-0")},
	}
	c := monitoringClient(t, append([]client.Object{cp}, leftovers...)...)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

	if err := r.applyEverything(ctx, cp, tasksHold{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, obj := range leftovers {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("%T %s is still there (%v)", obj, obj.GetName(), err)
		}
	}
}

// openShiftMonitoringClient serves what an OpenShift cluster serves: the
// prometheus-operator kinds its own monitoring stack installs, which do not
// include ScrapeConfig, and cert-manager's Certificate. The fake client applies
// any kind it is given, so the apply of a custom kind the mapper does not serve
// is refused here the way the API server refuses it. refusedKind is refused as a webhook
// would refuse it, and nothing is refused that way when it is empty.
func openShiftMonitoringClient(t *testing.T, refusedKind string, objects ...client.Object) client.Client {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, gvk := range []schema.GroupVersionKind{
		prometheusGVK, serviceMonitorGVK, podMonitorGVK,
		{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"},
	} {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	scheme := testScheme(t)
	base := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objects...).Build()
	return interceptor.NewClient(base, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			raw, err := json.Marshal(obj)
			if err != nil {
				return err
			}
			var u unstructured.Unstructured
			if err := u.UnmarshalJSON(raw); err != nil {
				return err
			}
			gvk := u.GroupVersionKind()
			if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil && !scheme.Recognizes(gvk) {
				return err
			}
			if refusedKind != "" && gvk.Kind == refusedKind {
				return fmt.Errorf("admission webhook denied the request")
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
}

func servingCertificateApplied(t *testing.T, c client.Client) bool {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"})
	return c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: ComponentWebAPI}, u) == nil
}

// Regression: 2026-11-27-ocp-scrapeconfig-crd. OpenShift serves the Prometheus
// kind and not ScrapeConfig, and the install applied every prometheus-operator
// object once Prometheus was served. The ScrapeConfig's apply failed on every
// pass, the ApplyingAPI step never finished, and the management API's serving
// Certificate behind it was never created, so no control-plane pod started.
func TestAKindTheClusterDoesNotServeIsLeftOutOfTheInstall(t *testing.T) {
	cp := monitoredControlPlane()
	c := openShiftMonitoringClient(t, "", cp)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

	if err := r.applyEverything(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("apply on a cluster without ScrapeConfig: %v", err)
	}
	if !servingCertificateApplied(t, c) {
		t.Error("the management API's serving Certificate was not applied")
	}
	monitor := &unstructured.Unstructured{}
	monitor.SetGroupVersionKind(serviceMonitorGVK)
	key := client.ObjectKey{Namespace: testNamespace, Name: "simplyblock-fdb-exporter"}
	if err := c.Get(context.Background(), key, monitor); err != nil {
		t.Errorf("the ServiceMonitor, whose kind is served, was not applied: %v", err)
	}
}

// Regression: 2026-11-27-ocp-scrapeconfig-crd. The serving Certificate was the
// last object of the step, so any monitoring object the API server refused kept
// the management API from starting. Monitoring is optional and the API is not.
func TestARefusedMonitoringObjectDoesNotHoldBackTheServingCertificate(t *testing.T) {
	cp := monitoredControlPlane()
	c := openShiftMonitoringClient(t, "ServiceMonitor", cp)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

	if err := r.applyEverything(context.Background(), cp, tasksHold{}); err == nil {
		t.Error("the refused ServiceMonitor was not reported")
	}
	if !servingCertificateApplied(t, c) {
		t.Error("a refused ServiceMonitor kept the serving Certificate from being applied")
	}
}

// Prometheus runs one replica per management API replica, each on its own
// host, so losing a node leaves a replica with its own volume serving.
func TestPrometheusRunsAReplicaPerHost(t *testing.T) {
	for _, want := range []int32{2, 1, 3} {
		cp := localControlPlane()
		if want != 2 {
			cp.Spec.Source.Local.Replicas = ptr.To(want)
		}
		prom := findUnstructured(t, managementAPIObjects(cp), "Prometheus", prometheusName)
		if got, _, _ := unstructured.NestedInt64(prom.Object, "spec", "replicas"); got != int64(want) {
			t.Errorf("replicas = %d, want %d", got, want)
		}
		requireSpreadAcrossHosts(t, prom.Object, "simplyblock-prometheus", "spec", "affinity")
	}
}

// Queries go through Thanos Query, which merges both replicas and fills one
// replica's gap from the other. The sidecar only answers queries: there is no
// object store to upload to.
func TestQueriesGoThroughADeduplicatingThanosQuery(t *testing.T) {
	cp := localControlPlane()
	objects := managementAPIObjects(cp)

	prom := findUnstructured(t, objects, "Prometheus", prometheusName)
	sidecar, found, _ := unstructured.NestedMap(prom.Object, "spec", "thanos")
	if !found {
		t.Fatal("Prometheus runs no Thanos sidecar")
	}
	if img, _ := sidecar["image"].(string); !strings.HasPrefix(img, "quay.io/simplyblock-io/thanos:") || !strings.Contains(img, "@sha256:") {
		t.Errorf("sidecar image = %q, want the mirrored Thanos image pinned by digest", img)
	}
	if _, found := sidecar["objectStorageConfig"]; found {
		t.Error("the sidecar uploads to an object store")
	}

	query := findTyped[*appsv1.Deployment](t, objects, "simplyblock-thanos-query")
	if query.Spec.Replicas == nil || *query.Spec.Replicas != 2 {
		t.Errorf("Thanos Query replicas = %v, want 2", query.Spec.Replicas)
	}
	raw, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&query.Spec.Template.Spec)
	requireSpreadAcrossHosts(t, raw, "simplyblock-thanos-query", "affinity")
	args := strings.Join(query.Spec.Template.Spec.Containers[0].Args, " ")
	for _, want := range []string{
		"--query.replica-label=prometheus_replica",
		"--endpoint=dnssrv+_grpc._tcp.prometheus-operated." + cp.Namespace + ".svc",
		"--http-address=0.0.0.0:9090",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("Thanos Query args lack %s: %s", want, args)
		}
	}

	svc := findTyped[*corev1.Service](t, objects, prometheusHost)
	for k, v := range svc.Spec.Selector {
		if query.Spec.Template.Labels[k] != v {
			t.Errorf("Service %s selects %s=%s, which the Thanos Query pods do not carry", prometheusHost, k, v)
		}
	}
	if len(svc.Spec.Selector) == 0 || svc.Spec.Ports[0].Port != 9090 || svc.Spec.Ports[0].TargetPort.IntValue() != 9090 {
		t.Errorf("Service %s = %+v, want port 9090 to Thanos Query's 9090", prometheusHost, svc.Spec)
	}
}

// A drain takes one Prometheus and one Thanos Query at a time.
func TestADrainTakesOnePrometheusAndOneQueryAtATime(t *testing.T) {
	objects := managementAPIObjects(localControlPlane())
	for _, app := range []string{"simplyblock-prometheus", "simplyblock-thanos-query"} {
		pdb := findTyped[*policyv1.PodDisruptionBudget](t, objects, app)
		if pdb.Spec.MaxUnavailable == nil || pdb.Spec.MaxUnavailable.IntValue() != 1 {
			t.Errorf("%s budget maxUnavailable = %v, want 1", app, pdb.Spec.MaxUnavailable)
		}
		if pdb.Spec.Selector == nil || pdb.Spec.Selector.MatchLabels[appLabel] != app {
			t.Errorf("%s budget selects %v", app, pdb.Spec.Selector)
		}
	}
}

// Thanos Query is watched, and non-essential like Prometheus: without it
// nothing is queried, and the fleet still serves.
func TestThanosQueryIsANonEssentialComponent(t *testing.T) {
	for _, comp := range componentTable {
		if comp.name == "simplyblock-thanos-query" {
			if comp.essential || comp.kind != kindDeployment {
				t.Errorf("Thanos Query is %+v, want a non-essential Deployment", comp)
			}
			return
		}
	}
	t.Error("Thanos Query is not in the component table")
}

// The Thanos image is listed for mirroring.
func TestThanosImageIsListedForMirroring(t *testing.T) {
	raw, err := os.ReadFile("../../prerequisites/related-images.yaml")
	if err != nil {
		t.Fatal(err)
	}
	prom := findUnstructured(t, managementAPIObjects(localControlPlane()), "Prometheus", prometheusName)
	img, _, _ := unstructured.NestedString(prom.Object, "spec", "thanos", "image")
	if img == "" || !strings.Contains(string(raw), img) {
		t.Errorf("Thanos image %q is missing from related-images.yaml", img)
	}
}

// requireSpreadAcrossHosts fails unless the affinity at path requires the pods
// labeled app to run on different hosts.
func requireSpreadAcrossHosts(t *testing.T, obj map[string]any, app string, path ...string) {
	t.Helper()
	terms, _, _ := unstructured.NestedSlice(obj, append(path, "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution")...)
	for _, term := range terms {
		m, _ := term.(map[string]any)
		key, _, _ := unstructured.NestedString(m, "topologyKey")
		label, _, _ := unstructured.NestedString(m, "labelSelector", "matchLabels", appLabel)
		if key == "kubernetes.io/hostname" && label == app {
			return
		}
	}
	t.Errorf("%s pods are not required on different hosts: %v", app, terms)
}
