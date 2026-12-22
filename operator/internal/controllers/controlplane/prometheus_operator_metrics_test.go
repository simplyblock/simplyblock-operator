// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The install's Prometheus scraping the operator's own /metrics endpoint: the
// monitor that finds the operator's metrics Service, and the grant that lets
// the Prometheus account past the endpoint's authorization filter. These live
// apart from prometheus_test.go because they are checked against the metrics
// Service the install paths ship, not against the Prometheus resource.

package controlplane

import (
	"os"
	"slices"
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac"
	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac/workloadrbactest"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// kustomizeMetricsServiceFile is the operator's metrics Service on the
// Kustomize path. The OLM bundle is built from it, and the Helm chart's Service
// carries the same labels and port name.
const kustomizeMetricsServiceFile = "../../../config/default/metrics_service.yaml"

func kustomizeMetricsService(t *testing.T) *corev1.Service {
	t.Helper()
	raw, err := os.ReadFile(kustomizeMetricsServiceFile)
	if err != nil {
		t.Fatal(err)
	}
	var svc corev1.Service
	if err := yaml.Unmarshal(raw, &svc); err != nil {
		t.Fatalf("parse %s: %v", kustomizeMetricsServiceFile, err)
	}
	return &svc
}

// operatorMetricsEndpoint is the one endpoint of the operator's monitor.
func operatorMetricsEndpoint(t *testing.T, monitor *unstructured.Unstructured) map[string]any {
	t.Helper()
	endpoints, _, _ := unstructured.NestedSlice(monitor.Object, "spec", "endpoints")
	if len(endpoints) != 1 {
		t.Fatalf("the operator's monitor has %d endpoints, want 1", len(endpoints))
	}
	return endpoints[0].(map[string]any)
}

// The install's Prometheus selects a ServiceMonitor that finds the operator's
// metrics Service and the port it serves on, and so the reconcile lag alerts
// the install already applies have series to read.
func TestTheInstallPrometheusScrapesTheOperatorMetrics(t *testing.T) {
	objects := managementAPIObjects(localControlPlane())
	monitor := findUnstructured(t, objects, "ServiceMonitor", operatorMetricsMonitorName)

	if got := monitor.GetLabels()[scrapedByLabel]; got != prometheusName {
		t.Errorf("monitor label %s = %q, want %q, which the install's Prometheus selects", scrapedByLabel, got, prometheusName)
	}
	if monitor.GetNamespace() != testNamespace {
		t.Errorf("monitor is in %q, want the control plane's namespace %q", monitor.GetNamespace(), testNamespace)
	}

	svc := kustomizeMetricsService(t)
	selector, _, _ := unstructured.NestedStringMap(monitor.Object, "spec", "selector", "matchLabels")
	if len(selector) == 0 {
		t.Fatal("the operator's monitor selects every Service in the namespace")
	}
	for k, v := range selector {
		if svc.Labels[k] != v {
			t.Errorf("monitor selects %s=%s, which the metrics Service %s does not carry", k, v, svc.Name)
		}
	}

	endpoint := operatorMetricsEndpoint(t, monitor)
	if endpoint["port"] != svc.Spec.Ports[0].Name {
		t.Errorf("monitor scrapes port %v, want the metrics Service's port %q", endpoint["port"], svc.Spec.Ports[0].Name)
	}
	if endpoint["scheme"] != "https" || endpoint["path"] != "/metrics" {
		t.Errorf("monitor scrapes %v %v, want https /metrics: the endpoint serves only TLS", endpoint["scheme"], endpoint["path"])
	}
}

// The endpoint authenticates every scrape, so the monitor presents the token
// of the account the grant below names, from the Secret the management API job
// reads it from.
func TestTheOperatorMonitorPresentsThePrometheusToken(t *testing.T) {
	monitor := findUnstructured(t, managementAPIObjects(localControlPlane()), "ServiceMonitor", operatorMetricsMonitorName)
	endpoint := operatorMetricsEndpoint(t, monitor)

	credentials, _, _ := unstructured.NestedStringMap(endpoint, "authorization", "credentials")
	if credentials["name"] != prometheusTokenSecret || credentials["key"] != corev1.ServiceAccountTokenKey {
		t.Errorf("monitor presents %v, want the %s key of Secret %s", credentials, corev1.ServiceAccountTokenKey, prometheusTokenSecret)
	}
	// controller-runtime serves the endpoint with a certificate it signs
	// itself at start, which no CA the install holds can verify.
	if skip, _, _ := unstructured.NestedBool(endpoint, "tlsConfig", "insecureSkipVerify"); !skip {
		t.Error("monitor verifies the endpoint's self-signed certificate, and every scrape fails")
	}
}

// metricsReadersOf is every ServiceAccount the objects bind to a ClusterRole,
// shipped or among them, that grants get on the /metrics path.
func metricsReadersOf(t *testing.T, objects []client.Object) []rbacv1.Subject {
	grants := map[string]bool{}
	for _, name := range workloadrbac.Shipped() {
		objects = append(objects, workloadrbactest.ShippedRole(t, name))
	}
	for _, obj := range objects {
		role, ok := obj.(*rbacv1.ClusterRole)
		if !ok {
			continue
		}
		for _, rule := range role.Rules {
			if slices.Contains(rule.NonResourceURLs, "/metrics") && slices.Contains(rule.Verbs, "get") {
				grants[role.Name] = true
			}
		}
	}
	var readers []rbacv1.Subject
	for _, obj := range objects {
		binding, ok := obj.(*rbacv1.ClusterRoleBinding)
		if !ok || !grants[binding.RoleRef.Name] {
			continue
		}
		readers = append(readers, binding.Subjects...)
	}
	return readers
}

// The endpoint authorizes a scrape with a SubjectAccessReview for get on the
// /metrics path, which only a ClusterRoleBinding can grant.
func TestThePrometheusAccountMayReadTheOperatorMetrics(t *testing.T) {
	want := rbacv1.Subject{Kind: "ServiceAccount", Name: prometheusServiceAccount, Namespace: testNamespace}
	readers := metricsReadersOf(t, managementAPIObjects(localControlPlane()))
	if !slices.Contains(readers, want) {
		t.Errorf("no ClusterRoleBinding lets %s/%s get /metrics (readers: %v)", testNamespace, prometheusServiceAccount, readers)
	}
}

// The grant is cluster-scoped, so the garbage collector does not take it with
// the ControlPlane and the finalizer has to.
func TestTheMetricsGrantIsRemovedWithTheControlPlane(t *testing.T) {
	readers := metricsReadersOf(t, managementAPIClusterScoped())
	if len(readers) == 0 {
		t.Error("the finalizer leaves the Prometheus account's /metrics grant behind")
	}
}
