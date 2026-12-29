// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The control plane's Prometheus on OpenShift: the platform serves the
// monitoring.coreos.com CRDs at its own version and no ScrapeConfig, and runs a
// prometheus-operator of its own in openshift-monitoring. The Prometheus
// resource is reconciled by the namespaced prometheus-operator the operator
// installs (prerequisites.PrometheusOperatorOpenShift). The management API job
// here, in the resource's additional scrape configuration, is every cluster's.

package controlplane

import (
	"context"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
)

const (
	// prometheusControllerIDAnnotation names the prometheus-operator that is to
	// reconcile a Prometheus resource. An operator with another ID, or none,
	// leaves an annotated resource alone.
	prometheusControllerIDAnnotation = "operator.prometheus.io/controller-id"

	// prometheusScrapeSecret holds the management API job, which the Prometheus
	// resource names in spec.additionalScrapeConfigs.
	prometheusScrapeSecret = "simplyblock-prometheus-scrape"
	prometheusScrapeKey    = "management-api.yaml"

	// userMonitoringLabel on a namespace keeps OpenShift's monitoring for
	// user-defined projects from scraping its monitors.
	userMonitoringLabel    = "openshift.io/user-monitoring"
	userMonitoringDisabled = "false"

	platformMonitoringNamespace = "openshift-monitoring"
	platformPrometheusOperator  = "prometheus-operator"

	// PrometheusOperatorOverlap is the platform's prometheus-operator configured
	// to reconcile Prometheus resources in the control-plane namespace, or under
	// the controller ID of the one the operator installs.
	PrometheusOperatorOverlap = "PrometheusOperatorOverlap"
)

// openShiftPrometheus names the namespaced operator on the Prometheus and the
// Alertmanager resources.
func openShiftPrometheus(cp *simplyblockv1alpha2.ControlPlane, objects []client.Object) []client.Object {
	kept := objects[:0:0]
	for _, o := range objects {
		if u, ok := o.(*unstructured.Unstructured); ok && (u.GroupVersionKind() == prometheusGVK || u.GroupVersionKind() == alertmanagerGVK) {
			u = u.DeepCopy()
			annotations := u.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[prometheusControllerIDAnnotation] = prerequisites.OpenShiftPrometheusControllerID(cp.Namespace)
			u.SetAnnotations(annotations)
			o = u
		}
		kept = append(kept, o)
	}
	return kept
}

// withManagementAPIJob points the Prometheus resource at the job's Secret, and
// mounts the Secrets the job reads.
func withManagementAPIJob(local *simplyblockv1alpha2.LocalControlPlane, u *unstructured.Unstructured) {
	spec := u.Object["spec"].(map[string]any)
	spec["additionalScrapeConfigs"] = map[string]any{"name": prometheusScrapeSecret, "key": prometheusScrapeKey}
	spec["secrets"] = toAny(managementAPIJobSecrets(local))
}

// managementAPIJobSecrets are the Secrets the job reads its token, CA, and
// client certificate from.
func managementAPIJobSecrets(local *simplyblockv1alpha2.LocalControlPlane) []string {
	if !local.ServesTLS() {
		return []string{prometheusTokenSecret}
	}
	return []string{prometheusTokenSecret, prometheusCertSecret(local)}
}

// prometheusCertSecret is the Secret Prometheus verifies the management API
// against and, under mutual TLS, presents: its own certificate where it has one,
// and the serving one otherwise (#863).
func prometheusCertSecret(local *simplyblockv1alpha2.LocalControlPlane) string {
	if prometheusHasOwnCertificate(local) {
		return prometheusClientSecret
	}
	return ServingCertSecret
}

// prometheusScrapeConfigSecret is the management API job, through its Service
// once: a ServiceMonitor would scrape every replica, and each serves the same
// cluster-wide series.
func prometheusScrapeConfigSecret(cp *simplyblockv1alpha2.ControlPlane) *corev1.Secret {
	local := cp.Spec.Source.Local
	secretFile := func(secret, key string) string { return "/etc/prometheus/secrets/" + secret + "/" + key }

	var b strings.Builder
	b.WriteString(`- job_name: simplyblock_metrics
  scrape_interval: 30s
  scrape_timeout: 30s
  metrics_path: /api/v2/metrics
  static_configs:
    - targets: ['` + ComponentWebAPI + `:5000']
  authorization:
    type: Bearer
    credentials_file: ` + secretFile(prometheusTokenSecret, corev1.ServiceAccountTokenKey) + "\n")
	// How the API is reached, the same for both jobs. A pod is reached by its
	// address, and the certificate names the Service: server_name says which.
	var tls strings.Builder
	if local.ServesTLS() {
		certSecret := prometheusCertSecret(local)
		ca := secretFile(certSecret, "ca.crt")
		tls.WriteString("  scheme: https\n  tls_config:\n    ca_file: " + ca + "\n    server_name: " + ComponentWebAPI + "\n")
		if local.RequiresClientCertificate() {
			tls.WriteString("    cert_file: " + secretFile(certSecret, corev1.TLSCertKey) + "\n")
			tls.WriteString("    key_file: " + secretFile(certSecret, corev1.TLSPrivateKeyKey) + "\n")
		}
	}
	b.WriteString(tls.String())
	b.WriteString(apiRequestsScrapeJob(cp.Namespace, tls.String()))
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: prometheusScrapeSecret, Namespace: cp.Namespace},
		StringData: map[string]string{prometheusScrapeKey: b.String()},
	}
}

func toAny(list []string) []any {
	out := make([]any, len(list))
	for i, s := range list {
		out[i] = s
	}
	return out
}

// reconcileOpenShiftMonitoring keeps the control-plane namespace out of
// monitoring for user-defined projects, and warns when the platform's
// prometheus-operator is configured to reconcile what the namespaced one does.
func (r *ControlPlaneReconciler) reconcileOpenShiftMonitoring(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	if !r.OpenShift {
		return nil
	}
	patch := fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, userMonitoringLabel, userMonitoringDisabled)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cp.Namespace}}
	if err := r.Patch(ctx, ns, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		return fmt.Errorf("labeling namespace %s out of user workload monitoring: %w", cp.Namespace, err)
	}

	var platform appsv1.Deployment
	err := r.Get(ctx, client.ObjectKey{Namespace: platformMonitoringNamespace, Name: platformPrometheusOperator}, &platform)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("reading the platform prometheus-operator: %w", err)
	}
	if reason := platformOverlap(platform, cp.Namespace); reason != "" {
		r.emit(cp, corev1.EventTypeWarning, PrometheusOperatorOverlap, reason)
	}
	return nil
}

// platformOverlap says how the platform's prometheus-operator could reconcile
// the control plane's Prometheus, or "" when it cannot.
func platformOverlap(platform appsv1.Deployment, namespace string) string {
	var args []string
	for _, c := range platform.Spec.Template.Spec.Containers {
		if c.Name == platformPrometheusOperator {
			args = c.Args
		}
	}
	flag := func(name string) (string, bool) {
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
				return v, true
			}
		}
		return "", false
	}
	instances, scoped := flag("prometheus-instance-namespaces")
	if !scoped {
		instances, scoped = flag("namespaces")
	}
	if !scoped || slices.Contains(strings.Split(instances, ","), namespace) {
		return fmt.Sprintf("the platform prometheus-operator in %s may reconcile Prometheus resources in %s",
			platformMonitoringNamespace, namespace)
	}
	if id, _ := flag("controller-id"); id == prerequisites.OpenShiftPrometheusControllerID(namespace) {
		return fmt.Sprintf("the platform prometheus-operator in %s runs under controller ID %q, the namespaced one's",
			platformMonitoringNamespace, id)
	}
	return ""
}
