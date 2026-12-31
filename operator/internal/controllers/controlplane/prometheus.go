// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Prometheus a managed control plane runs through the prometheus-operator,
// applied with the management API: a Prometheus resource that keeps its own
// history, and one monitor per scrape job.

package controlplane

import (
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// The prometheus-operator kinds the install applies.
var (
	prometheusGVK     = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "Prometheus"}
	serviceMonitorGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}
	podMonitorGVK     = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "PodMonitor"}
)

const (
	prometheusImage = "quay.io/simplyblock-io/prometheus:v2.51.0@sha256:5ccad477d0057e62a7cd1981ffcc43785ac10c5a35522dc207466ff7e7ec845f"

	// prometheusServiceAccount is the account the management API trusts for
	// scrapes, through SB_K8S_METRICS_SERVICE_ACCOUNTS.
	prometheusServiceAccount = "simplyblock-prometheus"
	// prometheusTokenSecret holds the account's token, which the management API
	// job presents.
	prometheusTokenSecret = "simplyblock-prometheus-token"

	// prometheusName is the Prometheus resource. The prometheus-operator derives
	// its StatefulSet's name and its claim's name from it.
	prometheusName        = "simplyblock"
	prometheusStatefulSet = "prometheus-" + prometheusName
	prometheusClaim       = "prometheus-" + prometheusName + "-db-" + prometheusStatefulSet + "-0"
	prometheusVolumeSize  = "20Gi"
	// prometheusRetention is the history the Thanos compactor kept, capped by
	// prometheusRetentionSize so the volume never fills.
	prometheusRetention     = "90d"
	prometheusRetentionSize = "18GB"

	// scrapedByLabel marks the monitors this Prometheus selects.
	scrapedByLabel = "storage.simplyblock.io/scraped-by"

	// prometheusClientCertificate and its Secret are the names the chart issued
	// them under, so an install that came from the chart already has the Secret.
	prometheusClientCertificate = "simplyblock-prometheus-client"
	prometheusClientSecret      = "simplyblock-prometheus-client-tls"

	// operatorMetricsMonitorName is the ServiceMonitor that scrapes the
	// operator's own /metrics endpoint.
	operatorMetricsMonitorName = "simplyblock-operator"
)

// The Prometheus a 26.3 install ran as a StatefulSet of its own, replaced on
// upgrade (prometheus_migration.go).
const (
	legacyPrometheusClaim    = "storage-volume-" + ComponentPrometheus + "-0"
	legacyPrometheusPod      = ComponentPrometheus + "-0"
	legacyPrometheusConfig   = "simplyblock-prometheus-config"
	legacyPrometheusHeadless = "simplyblock-prometheus-headless"
)

// prometheusObjects is the account, its token, its discovery grant, the
// monitors, the Prometheus resource, its Service, its alert rules, the
// Alertmanager the alerts go to (alertmanager.go), and the account's grant to
// scrape the operator's own metrics. That grant and the operator's monitor
// come last: an object the API server refuses stops the step at that object,
// and the server itself must not wait on them.
func prometheusObjects(cp *simplyblockv1alpha2.ControlPlane) []client.Object {
	ns := cp.Namespace
	//nolint:prealloc // the literal is the declaration; the appends below keep the order
	objects := []client.Object{
		serviceAccount(ns, prometheusServiceAccount, nil),
		prometheusToken(ns),
		prometheusRole(ns),
		prometheusRoleBinding(ns),
		rebalancerProbeMonitor(ns),
		mdsMonitor(ns),
		csiSidecarMonitor(ns),
		// The job's Secret goes first: the operator syncs the resource at once,
		// and fails against a Secret that does not exist yet.
		prometheusScrapeConfigSecret(cp),
		prometheusResource(cp),
		prometheusService(ns),
		prometheusDisruptionBudget(ns),
		problemRules(ns),
		reconcileLagRules(ns),
		stateRules(ns),
	}
	objects = append(objects, alertmanagerObjects(cp)...)
	objects = append(objects,
		metricsReaderClusterRole(),
		metricsReaderClusterRoleBinding(ns),
		operatorMetricsMonitor(ns),
	)
	if cp.Spec.Source.Local.MonitoringEnabled() {
		objects = append(objects, fdbExporterMonitor(ns))
	}
	if prometheusHasOwnCertificate(cp.Spec.Source.Local) {
		objects = append(objects, prometheusClientCertificateObject(ns))
	}
	return objects
}

// prometheusHasOwnCertificate says whether Prometheus presents a client
// certificate of its own.
func prometheusHasOwnCertificate(local *simplyblockv1alpha2.LocalControlPlane) bool {
	return local.RequiresClientCertificate()
}

// prometheusClientCertificateObject is Prometheus's client identity under
// mutual TLS: client auth only, so it cannot serve as the management API.
func prometheusClientCertificateObject(namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "Certificate",
		"metadata":   map[string]any{"name": prometheusClientCertificate, "namespace": namespace},
		"spec": map[string]any{
			"commonName": prometheusServiceAccount,
			"secretName": prometheusClientSecret,
			"issuerRef": map[string]any{
				"kind": "ClusterIssuer",
				"name": utils.CertManagerClusterIssuerName,
			},
			"usages": []any{"digital signature", "client auth"},
		},
	}}
}

// prometheusRole lets the server discover the monitors' targets in its own
// namespace and nothing else.
func prometheusRole(namespace string) *rbacv1.Role {
	read := []string{"get", "list", "watch"}
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: prometheusServiceAccount, Namespace: namespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"pods", "services", "endpoints"}, Verbs: read},
			{APIGroups: []string{"discovery.k8s.io"}, Resources: []string{"endpointslices"}, Verbs: read},
		},
	}
}

func prometheusRoleBinding(namespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: prometheusServiceAccount, Namespace: namespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "Role", Name: prometheusServiceAccount,
		},
		Subjects: []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: prometheusServiceAccount, Namespace: namespace,
		}},
	}
}

// prometheusToken is a long-lived token of the account the management API
// trusts for scrapes. Kubernetes fills it in.
func prometheusToken(namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: prometheusTokenSecret, Namespace: namespace,
			Annotations: map[string]string{corev1.ServiceAccountNameKey: prometheusServiceAccount},
		},
		Type: corev1.SecretTypeServiceAccountToken,
	}
}

// monitoringObject is a prometheus-operator object this Prometheus selects.
func monitoringObject(gvk schema.GroupVersionKind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(namespace)
	u.SetName(name)
	u.SetLabels(map[string]string{scrapedByLabel: prometheusName})
	return u
}

// fdbExporterMonitor scrapes the database exporter, keeping the labels it sets.
func fdbExporterMonitor(namespace string) *unstructured.Unstructured {
	return monitoringObject(serviceMonitorGVK, namespace, ComponentFDBExporter, map[string]any{
		"selector": map[string]any{"matchLabels": map[string]any{appLabel: ComponentFDBExporter}},
		"endpoints": []any{map[string]any{
			"port": "metrics", "path": "/metrics", "honorLabels": true,
		}},
	})
}

// operatorMetricsService is the labels of the operator's metrics Service on
// every install path: the Kustomize Service (config/default/metrics_service.yaml),
// the OLM bundle built from it, and the Helm chart's copy of it. The Service's
// port named operatorMetricsPort serves controller-runtime's /metrics.
func operatorMetricsService() map[string]any {
	return map[string]any{
		"control-plane":          "controller-manager",
		"app.kubernetes.io/name": "simplyblock-operator",
	}
}

const operatorMetricsPort = "https"

// operatorMetricsMonitor scrapes the operator's own /metrics endpoint, which
// the reconcile lag rules read. It finds the Service only where the operator
// runs in the control plane's namespace, and finds nothing where an install
// does not serve the endpoint.
//
// The endpoint authenticates the scrape with a TokenReview and authorizes it
// with a SubjectAccessReview, so the monitor presents the Prometheus account's
// token, which metricsReaderClusterRoleBinding lets get /metrics.
// controller-runtime serves it with a certificate it signs itself at start,
// which no CA the install holds can verify.
func operatorMetricsMonitor(namespace string) *unstructured.Unstructured {
	return monitoringObject(serviceMonitorGVK, namespace, operatorMetricsMonitorName, map[string]any{
		"selector": map[string]any{"matchLabels": operatorMetricsService()},
		"endpoints": []any{map[string]any{
			"port":   operatorMetricsPort,
			"path":   "/metrics",
			"scheme": "https",
			"authorization": map[string]any{
				"type": "Bearer",
				"credentials": map[string]any{
					"name": prometheusTokenSecret, "key": corev1.ServiceAccountTokenKey,
				},
			},
			"tlsConfig": map[string]any{"insecureSkipVerify": true},
		}},
	})
}

// metricsReaderClusterRole grants get on the /metrics path and nothing else.
// A path is not a namespaced resource, so only a ClusterRole can grant it.
func metricsReaderClusterRole() *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: metricsReaderRoleName},
		Rules: []rbacv1.PolicyRule{{
			NonResourceURLs: []string{"/metrics"},
			Verbs:           []string{"get"},
		}},
	}
}

func metricsReaderClusterRoleBinding(namespace string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: metricsReaderBindingName},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: metricsReaderRoleName,
		},
		Subjects: []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: prometheusServiceAccount, Namespace: namespace,
		}},
	}
}

// rebalancerProbeMonitor scrapes the rebalancer probes, found by the
// annotations the webhook sets on them.
func rebalancerProbeMonitor(namespace string) *unstructured.Unstructured {
	return monitoringObject(podMonitorGVK, namespace, "simplyblock-rebalancer-probe", map[string]any{
		"selector": map[string]any{},
		"podMetricsEndpoints": []any{map[string]any{
			"port": "latency-metrics",
			"relabelings": []any{
				map[string]any{
					"sourceLabels": []any{"__meta_kubernetes_pod_annotation_prometheus_simplyblock_io_scrape"},
					"action":       "keep", "regex": "true",
				},
				map[string]any{
					"sourceLabels": []any{"__meta_kubernetes_pod_annotation_prometheus_simplyblock_io_path"},
					"regex":        "(.+)", "targetLabel": "__metrics_path__",
				},
			},
		}},
	})
}

// mdsMonitor scrapes the pNFS metadata servers, on the port their probes use.
// It finds them only where the driver runs in the control plane's namespace.
func mdsMonitor(namespace string) *unstructured.Unstructured {
	return monitoringObject(podMonitorGVK, namespace, "simplyblock-pnfs-mds", map[string]any{
		"selector": map[string]any{"matchExpressions": []any{
			map[string]any{"key": utils.LabelMDSClusterID, "operator": "Exists"},
		}},
		"podMetricsEndpoints": []any{map[string]any{
			"port": "probes",
			"path": "/metrics",
			"relabelings": []any{map[string]any{
				"sourceLabels": []any{"__meta_kubernetes_pod_label_storage_simplyblock_io_cluster_id"},
				"targetLabel":  "cluster",
			}},
		}},
	})
}

// csiSidecarMonitor scrapes the CSI controller's sidecars, which report every
// CSI call they make and its result as csi_sidecar_operations_seconds. It finds
// them only where the driver runs in the control plane's namespace.
func csiSidecarMonitor(namespace string) *unstructured.Unstructured {
	endpoints := make([]any, 0, len(utils.CSISidecarMetricsPorts))
	for _, m := range utils.CSISidecarMetricsPorts {
		endpoints = append(endpoints, map[string]any{"port": m.PortName, "path": "/metrics"})
	}
	return monitoringObject(podMonitorGVK, namespace, "simplyblock-csi-sidecars", map[string]any{
		"selector":            map[string]any{"matchLabels": map[string]any{"app": utils.CSIControllerAppLabel}},
		"podMetricsEndpoints": endpoints,
	})
}

// prometheusResource is one server with a volume. It runs
// the image and user the StatefulSet it replaces ran, so a copied volume is
// readable, and carries the label the Service selects.
//
// The volume is mounted whole, not by the subdirectory the prometheus-operator
// would use: a local-path volume is not mounted by subPath. A subPath is a
// directory the kubelet makes where the kubelet sees the volume, and on Talos
// the kubelet runs in a container that does not have
// /var/local-path-provisioner mounted. The directory it made was not on the
// volume and was root's; Prometheus crash-looped on "open
// /prometheus/queries.active: permission denied" and the ControlPlane stayed
// Degraded (Talos lab, 2026-12-02). Where the kubelet sees the volume the
// subPath works: it is made with the volume's own mode, which
// local-path-provisioner sets to 0777.
func prometheusResource(cp *simplyblockv1alpha2.ControlPlane) *unstructured.Unstructured {
	local := cp.Spec.Source.Local
	selector := map[string]any{"matchLabels": map[string]any{scrapedByLabel: prometheusName}}
	claim := map[string]any{
		"accessModes": []any{"ReadWriteOnce"},
		"resources":   map[string]any{"requests": map[string]any{"storage": prometheusVolumeSize}},
	}
	if class := storageClassOf(cp); class != "" {
		claim["storageClassName"] = class
	}
	spec := map[string]any{
		"replicas":           int64(2),
		"affinity":           toUnstructured(spreadAcrossHosts(ComponentPrometheus)),
		"image":              image(prometheusImage),
		"version":            "v2.51.0",
		"imagePullPolicy":    string(pullPolicyOf(local)),
		"serviceAccountName": prometheusServiceAccount,
		"securityContext": map[string]any{
			"runAsUser": int64(65534), "runAsGroup": int64(65534), "fsGroup": int64(65534), "runAsNonRoot": true,
		},
		"podMetadata": map[string]any{
			"labels":      map[string]any{appLabel: ComponentPrometheus},
			"annotations": map[string]any{utils.AnnotationLogCollector: "true"},
		},
		"scrapeInterval":         "30s",
		"externalLabels":         map[string]any{"monitor": "codelab-monitor"},
		"retention":              prometheusRetention,
		"retentionSize":          prometheusRetentionSize,
		"serviceMonitorSelector": selector,
		"podMonitorSelector":     selector,
		"ruleSelector":           selector,
		"alerting":               prometheusAlerting(cp.Namespace),
		"resources":              resources("100m", "512Mi", "500m", "1Gi"),
		"storage": map[string]any{
			// Marked deprecated in the prometheus-operator's CRD (v0.95.2:
			// "subPath usage will be removed in a future release"). A CRD
			// that drops the field prunes it without a word and the subPath
			// is back: check for it when the bundled operator is updated.
			"disableMountSubPath": true,
			"volumeClaimTemplate": map[string]any{"spec": claim},
		},
	}
	if len(local.NodeSelector) > 0 {
		spec["nodeSelector"] = toUnstructured(local.NodeSelector)
	}
	if len(local.Tolerations) > 0 {
		spec["tolerations"] = toUnstructured(local.Tolerations)
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(prometheusGVK)
	u.SetNamespace(cp.Namespace)
	u.SetName(prometheusName)
	withManagementAPIJob(local, u)
	return u
}

// prometheusDisruptionBudget lets a drain take one replica at a time.
func prometheusDisruptionBudget(namespace string) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: ComponentPrometheus, Namespace: namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: ComponentPrometheus}},
		},
	}
}

func resources(cpu, memory, cpuLimit, memoryLimit string) map[string]any {
	return map[string]any{
		"requests": map[string]any{"cpu": cpu, "memory": memory},
		"limits":   map[string]any{"cpu": cpuLimit, "memory": memoryLimit},
	}
}

// toUnstructured turns a typed value into the plain form an unstructured
// object holds.
func toUnstructured(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}
	return out
}

// prometheusService publishes the server, which Grafana and the operator query.
func prometheusService(namespace string) *corev1.Service {
	labels := map[string]string{appLabel: ComponentPrometheus}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: ComponentPrometheus, Namespace: namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 9090, TargetPort: intstrFromInt(9090)},
			},
		},
	}
}
