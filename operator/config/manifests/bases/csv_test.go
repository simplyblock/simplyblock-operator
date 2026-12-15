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
// install. These tests keep those manifests in step with the Service's name,
// labels, and port and with the reader ClusterRole the bundle ships.

package bases

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const (
	csvFile            = "simplyblock-operator.clusterserviceversion.yaml"
	defaultOverlay     = "../../default"
	manifestsOverlay   = ".."
	metricsServiceFile = defaultOverlay + "/metrics_service.yaml"
	metricsReaderFile  = "../../rbac/metrics_reader_role.yaml"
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

// kustomization is the part of a kustomization.yaml these tests read.
type kustomization struct {
	NamePrefix string   `json:"namePrefix"`
	Resources  []string `json:"resources"`
}

func readYAML(t *testing.T, path string, into any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(path))
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if err := yaml.Unmarshal(raw, into); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
}

var yamlBlock = regexp.MustCompile("(?s)```yaml\n(.*?)```")

// documented is every object in the description's YAML blocks.
func documented(t *testing.T, description string) []*unstructured.Unstructured {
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
			out = append(out, &unstructured.Unstructured{Object: obj})
		}
	}
	return out
}

// installedName is a name in the Kustomize sources as the bundle carries it.
func installedName(t *testing.T, name string) string {
	t.Helper()
	var k kustomization
	readYAML(t, defaultOverlay+"/kustomization.yaml", &k)
	return k.NamePrefix + name
}

func documentedOfKind(objects []*unstructured.Unstructured, kind string) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, o := range objects {
		if o.GetKind() == kind {
			out = append(out, o)
		}
	}
	return out
}

// Regression: #468. An OLM install shipped no ServiceMonitor and said nothing
// about one, so a Prometheus Operator other than the control plane's own never
// found the operator's metrics. The description now lists one, and it has to
// select the Service the bundle installs, on its port, in the namespace the
// operator runs in.
func TestTheDocumentedServiceMonitorSelectsTheMetricsService(t *testing.T) {
	var base clusterServiceVersion
	readYAML(t, csvFile, &base)
	var service corev1.Service
	readYAML(t, metricsServiceFile, &service)

	monitors := documentedOfKind(documented(t, base.Spec.Description), "ServiceMonitor")
	if len(monitors) != 1 {
		t.Fatalf("the CSV description documents %d ServiceMonitors, want 1", len(monitors))
	}
	monitor := monitors[0]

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

	endpoints, _, _ := unstructured.NestedSlice(monitor.Object, "spec", "endpoints")
	if len(endpoints) != 1 {
		t.Fatalf("the ServiceMonitor has %d endpoints, want 1", len(endpoints))
	}
	endpoint := endpoints[0].(map[string]any)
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

// The endpoint authorizes a scrape with a SubjectAccessReview for get on the
// /metrics path, which the bundle's reader ClusterRole grants. The description
// has to bind that role under the name the bundle installs it as.
func TestTheDocumentedBindingGrantsTheBundledMetricsReader(t *testing.T) {
	var base clusterServiceVersion
	readYAML(t, csvFile, &base)
	var reader rbacv1.ClusterRole
	readYAML(t, metricsReaderFile, &reader)
	if !slices.ContainsFunc(reader.Rules, func(r rbacv1.PolicyRule) bool {
		return slices.Contains(r.NonResourceURLs, "/metrics") && slices.Contains(r.Verbs, "get")
	}) {
		t.Fatalf("%s no longer grants get on /metrics", metricsReaderFile)
	}
	want := installedName(t, reader.Name)

	for _, obj := range documentedOfKind(documented(t, base.Spec.Description), "ClusterRoleBinding") {
		raw, err := yaml.Marshal(obj.Object)
		if err != nil {
			t.Fatal(err)
		}
		var binding rbacv1.ClusterRoleBinding
		if err := yaml.Unmarshal(raw, &binding); err != nil {
			t.Fatal(err)
		}
		if binding.RoleRef.Kind == "ClusterRole" && binding.RoleRef.Name == want {
			if len(binding.Subjects) == 0 || binding.Subjects[0].Kind != rbacv1.ServiceAccountKind {
				t.Errorf("the binding of %s names no Prometheus service account: %v", want, binding.Subjects)
			}
			return
		}
	}
	t.Errorf("the CSV description binds no Prometheus to the ClusterRole %s, so its scrapes are refused with 403", want)
}

// The guard behind the two tests above: nothing in the bundle is of a
// monitoring.coreos.com kind, so the bundle still installs on a cluster that
// does not serve them.
func TestTheBundleCarriesNoPrometheusOperatorObject(t *testing.T) {
	for _, overlay := range []string{defaultOverlay, manifestsOverlay} {
		var k kustomization
		readYAML(t, overlay+"/kustomization.yaml", &k)
		for _, resource := range k.Resources {
			if strings.TrimSuffix(filepath.Base(resource), "/") == "prometheus" {
				t.Errorf("%s/kustomization.yaml includes %s: OLM fails the install plan "+
					"on a cluster without the monitoring.coreos.com CRDs", overlay, resource)
			}
		}
	}
}
