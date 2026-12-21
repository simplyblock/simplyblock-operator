// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that hold the monitoring setup documented in the CSV description, the
// page OperatorHub and the OpenShift console show for the operator, to the
// objects the bundle installs.
//
// The bundle carries no ServiceMonitor: OLM installs a bundle as a set of
// static objects, and one of a kind the cluster does not serve fails the
// install plan, so a cluster without the Prometheus Operator CRDs could not
// install the operator at all. A Prometheus other than the control plane's own
// is pointed at the operator's metrics Service by the ServiceMonitor and the
// ClusterRoleBinding the description lists, which the reader applies after the
// install. These tests build config/manifests the way `make bundle` does and
// keep those manifests in step with the Service, the reader ClusterRole, and
// the manager's metrics flags in that output.

package bases

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"
)

const (
	csvFile = "simplyblock-operator.clusterserviceversion.yaml"
	// manifestsOverlay is what `make bundle` hands operator-sdk.
	manifestsOverlay = ".."

	metricsServiceName = "simplyblock-operator-controller-manager-metrics-service"
	metricsReaderName  = "simplyblock-operator-metrics-reader"
	managerDeployment  = "simplyblock-operator-controller-manager"
	managerContainer   = "manager"
)

// clusterServiceVersion is the part of the CSV base these tests read.
type clusterServiceVersion struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Description string `json:"description"`
	} `json:"spec"`
}

func readCSV(t *testing.T) clusterServiceVersion {
	t.Helper()
	raw, err := os.ReadFile(csvFile)
	if err != nil {
		t.Fatalf("reading %s: %v", csvFile, err)
	}
	var out clusterServiceVersion
	if err := yaml.Unmarshal(raw, &out); err != nil {
		t.Fatalf("parsing %s: %v", csvFile, err)
	}
	return out
}

var (
	builtOnce sync.Once
	builtObjs []*unstructured.Unstructured
	builtErr  error
)

// built is every object `kustomize build config/manifests` writes, the input
// operator-sdk turns into the bundle.
func built(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	builtOnce.Do(func() {
		resources, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(), manifestsOverlay)
		if err != nil {
			builtErr = err
			return
		}
		for _, r := range resources.Resources() {
			obj, err := r.Map()
			if err != nil {
				builtErr = err
				return
			}
			builtObjs = append(builtObjs, &unstructured.Unstructured{Object: obj})
		}
	})
	if builtErr != nil {
		t.Fatalf("building %s: %v", manifestsOverlay, builtErr)
	}
	return builtObjs
}

// builtObject decodes the built object of the given kind and name.
func builtObject(t *testing.T, kind, name string, into any) {
	t.Helper()
	for _, o := range built(t) {
		if o.GetKind() == kind && o.GetName() == name {
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, into); err != nil {
				t.Fatalf("converting %s %s: %v", kind, name, err)
			}
			return
		}
	}
	t.Fatalf("the bundle carries no %s %s", kind, name)
}

var yamlBlock = regexp.MustCompile("(?s)```yaml\n(.*?)```")

// documented is every object of the given kind in the description's YAML
// blocks.
func documented(t *testing.T, description, kind string) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	for _, block := range yamlBlock.FindAllStringSubmatch(description, -1) {
		for doc := range strings.SplitSeq(block[1], "\n---\n") {
			if strings.TrimSpace(doc) == "" {
				continue
			}
			var obj map[string]any
			if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
				t.Fatalf("a YAML block in the CSV description does not parse: %v\n%s", err, doc)
			}
			if u := (&unstructured.Unstructured{Object: obj}); u.GetKind() == kind {
				out = append(out, u)
			}
		}
	}
	return out
}

// documentedEndpoint is the one endpoint of the one ServiceMonitor the
// description lists.
func documentedEndpoint(t *testing.T, base clusterServiceVersion) (*unstructured.Unstructured, map[string]any) {
	t.Helper()
	monitors := documented(t, base.Spec.Description, "ServiceMonitor")
	if len(monitors) != 1 {
		t.Fatalf("the CSV description documents %d ServiceMonitors, want 1", len(monitors))
	}
	endpoints, _, _ := unstructured.NestedSlice(monitors[0].Object, "spec", "endpoints")
	if len(endpoints) != 1 {
		t.Fatalf("the ServiceMonitor has %d endpoints, want 1", len(endpoints))
	}
	return monitors[0], endpoints[0].(map[string]any)
}

// Regression: #468. An OLM install shipped no ServiceMonitor and said nothing
// about one, so a Prometheus Operator other than the control plane's own never
// found the operator's metrics. The description now lists one, and it has to
// select the Service the bundle installs, on its port, in the namespace the
// operator runs in.
func TestTheDocumentedServiceMonitorSelectsTheMetricsService(t *testing.T) {
	base := readCSV(t)
	var service corev1.Service
	builtObject(t, "Service", metricsServiceName, &service)
	monitor, endpoint := documentedEndpoint(t, base)

	if want := base.Metadata.Annotations["operatorframework.io/suggested-namespace"]; monitor.GetNamespace() != want {
		t.Errorf("the ServiceMonitor is in namespace %q, the operator runs in %q", monitor.GetNamespace(), want)
	}
	selector, _, _ := unstructured.NestedStringMap(monitor.Object, "spec", "selector", "matchLabels")
	if len(selector) == 0 {
		t.Error("the ServiceMonitor selects no labels, so it would scrape every Service in the namespace")
	}
	for k, v := range selector {
		if service.Labels[k] != v {
			t.Errorf("the ServiceMonitor selects %s=%s, which the metrics Service does not carry (%v)", k, v, service.Labels)
		}
	}

	if !slices.ContainsFunc(service.Spec.Ports, func(p corev1.ServicePort) bool { return p.Name == endpoint["port"] }) {
		t.Errorf("the ServiceMonitor scrapes port %v, which the metrics Service does not name", endpoint["port"])
	}
	if endpoint["scheme"] != "https" || endpoint["path"] != "/metrics" {
		t.Errorf("the ServiceMonitor scrapes %v://…%v, the endpoint serves https://…/metrics",
			endpoint["scheme"], endpoint["path"])
	}
	// The endpoint authenticates every scrape: without the Prometheus's own
	// token the request is refused with 401.
	if endpoint["bearerTokenFile"] == nil && endpoint["authorization"] == nil {
		t.Error("the ServiceMonitor presents no token, and the endpoint refuses a scrape without one")
	}
}

// Without --metrics-cert-path the manager serves a certificate that
// controller-runtime signs itself at startup, which no CA a Prometheus holds
// can verify. A documented monitor that verifies it fails every scrape.
func TestTheDocumentedServiceMonitorAcceptsTheSelfSignedCertificate(t *testing.T) {
	var deployment appsv1.Deployment
	builtObject(t, "Deployment", managerDeployment, &deployment)
	var args []string
	for _, c := range deployment.Spec.Template.Spec.Containers {
		if c.Name == managerContainer {
			args = c.Args
		}
	}
	if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--metrics-cert-path") }) {
		t.Skip("the manager serves a configured certificate; the monitor should verify it against its CA")
	}

	_, endpoint := documentedEndpoint(t, readCSV(t))
	tls, _ := endpoint["tlsConfig"].(map[string]any)
	if tls["insecureSkipVerify"] != true {
		t.Errorf("the ServiceMonitor verifies the metrics certificate (tlsConfig %v), "+
			"which the manager signs itself, so every scrape fails", tls)
	}
}

// The endpoint authorizes a scrape with a SubjectAccessReview for get on the
// /metrics path, which the bundle's reader ClusterRole grants. The description
// has to bind that role under the name the bundle installs it as.
func TestTheDocumentedBindingGrantsTheBundledMetricsReader(t *testing.T) {
	var reader rbacv1.ClusterRole
	builtObject(t, "ClusterRole", metricsReaderName, &reader)
	if !slices.ContainsFunc(reader.Rules, func(r rbacv1.PolicyRule) bool {
		return slices.Contains(r.NonResourceURLs, "/metrics") && slices.Contains(r.Verbs, "get")
	}) {
		t.Fatalf("the ClusterRole %s no longer grants get on /metrics", metricsReaderName)
	}

	for _, obj := range documented(t, readCSV(t).Spec.Description, "ClusterRoleBinding") {
		var binding rbacv1.ClusterRoleBinding
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &binding); err != nil {
			t.Fatal(err)
		}
		if binding.RoleRef.Kind == "ClusterRole" && binding.RoleRef.Name == metricsReaderName {
			if len(binding.Subjects) == 0 || binding.Subjects[0].Kind != rbacv1.ServiceAccountKind {
				t.Errorf("the binding of %s names no Prometheus service account: %v", metricsReaderName, binding.Subjects)
			}
			return
		}
	}
	t.Errorf("the CSV description binds no Prometheus to the ClusterRole %s, so its scrapes are refused with 403",
		metricsReaderName)
}

// The guard behind the tests above: no object in the bundle is of a
// monitoring.coreos.com kind, however it got into config/manifests, so the
// bundle still installs on a cluster that does not serve them.
func TestTheBundleCarriesNoPrometheusOperatorObject(t *testing.T) {
	for _, o := range built(t) {
		if o.GroupVersionKind().Group == "monitoring.coreos.com" {
			t.Errorf("the bundle carries %s %s: OLM fails the install plan on a cluster without the "+
				"monitoring.coreos.com CRDs", o.GetKind(), o.GetName())
		}
	}
}

// The console creates this ControlPlane after the install. A fixed namespace
// puts it outside the operator's namespace, and the webhook refuses it.
func TestTheInitializationResourceNamesNoNamespace(t *testing.T) {
	raw := readCSV(t).Metadata.Annotations["operatorframework.io/initialization-resource"]
	var resource unstructured.Unstructured
	if err := json.Unmarshal([]byte(raw), &resource.Object); err != nil {
		t.Fatalf("the initialization-resource annotation does not parse: %v", err)
	}
	if ns := resource.GetNamespace(); ns != "" {
		t.Errorf("the console's sample %s is fixed to namespace %q; with the operator in another namespace it is refused",
			resource.GetKind(), ns)
	}
}
