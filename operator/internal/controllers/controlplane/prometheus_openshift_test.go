// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the control plane's Prometheus on OpenShift: the prometheus-operator
// it wants there, and the objects it applies on the platform's CRDs.

package controlplane

import (
	"context"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
)

// OpenShift gets the namespaced prometheus-operator, and no other cluster does.
func TestOpenShiftWantsTheNamespacedPrometheusOperator(t *testing.T) {
	for _, openShift := range []bool{true, false} {
		names := map[string]bool{}
		for _, w := range wantedPrerequisites(localControlPlane(), false, openShift) {
			names[w.Name] = true
		}
		if names[prerequisites.PrometheusOperatorOpenShift.Name] != openShift ||
			names[prerequisites.PrometheusOperator.Name] == openShift {
			t.Errorf("OpenShift=%v wants %v", openShift, names)
		}
	}
}

// On OpenShift the management API is scraped through the Prometheus resource's
// additional scrape configuration, since the platform serves no ScrapeConfig.
func TestOpenShiftScrapesTheManagementAPIWithoutAScrapeConfig(t *testing.T) {
	off := false
	for name, tls := range map[string]simplyblockv1alpha2.ControlPlaneTLS{
		"plain":               {EnableTLS: &off},
		"mutual cert-manager": {},
	} {
		t.Run(name, func(t *testing.T) {
			cp := aLocalControlPlane(tls)
			objects := openShiftPrometheus(cp, managementAPIObjects(cp))

			for _, o := range objects {
				if u, ok := o.(*unstructured.Unstructured); ok && u.GetKind() == "ScrapeConfig" {
					t.Fatal("a ScrapeConfig is applied, a kind OpenShift does not serve")
				}
			}
			prom := findUnstructured(t, objects, "Prometheus", prometheusName)
			if id := prom.GetAnnotations()[prometheusControllerIDAnnotation]; id != prerequisites.OpenShiftPrometheusControllerID(cp.Namespace) {
				t.Errorf("controller ID = %q, want the namespaced operator's", id)
			}
			ref, _, _ := unstructured.NestedStringMap(prom.Object, "spec", "additionalScrapeConfigs")
			secret := findTyped[*corev1.Secret](t, objects, ref["name"])
			job := secret.StringData[ref["key"]]
			for _, want := range []string{
				"job_name: simplyblock_metrics",
				ComponentWebAPI + ":5000",
				"credentials_file: /etc/prometheus/secrets/" + prometheusTokenSecret + "/token",
			} {
				if !strings.Contains(job, want) {
					t.Errorf("the job lacks %q:\n%s", want, job)
				}
			}
			mounted, _, _ := unstructured.NestedStringSlice(prom.Object, "spec", "secrets")
			if !slices.Contains(mounted, prometheusTokenSecret) {
				t.Errorf("spec.secrets = %v, want the token Secret mounted", mounted)
			}
			if cp.Spec.Source.Local.RequiresClientCertificate() {
				if !strings.Contains(job, "cert_file: /etc/prometheus/secrets/"+prometheusClientSecret+"/tls.crt") {
					t.Errorf("under mutual TLS the job presents no client certificate:\n%s", job)
				}
				if !slices.Contains(mounted, prometheusClientSecret) {
					t.Errorf("spec.secrets = %v, want the client certificate mounted", mounted)
				}
			}
		})
	}
}

// Off OpenShift the Prometheus resource carries no controller ID, since the
// prometheus-operator there may be the customer's own.
func TestOnlyOpenShiftAnnotatesTheControllerID(t *testing.T) {
	prom := findUnstructured(t, managementAPIObjects(localControlPlane()), "Prometheus", prometheusName)
	if _, ok := prom.GetAnnotations()[prometheusControllerIDAnnotation]; ok {
		t.Error("the Prometheus resource names a controller ID off OpenShift")
	}
}

// On OpenShift the control-plane namespace is kept out of monitoring for
// user-defined projects.
func TestOpenShiftLabelsTheNamespaceOutOfUserMonitoring(t *testing.T) {
	cp := localControlPlane()
	ns := &corev1.Namespace{}
	ns.Name = cp.Namespace
	c := newClient(t, ns)
	r := &ControlPlaneReconciler{Images: imagestest.Resolver(t), Client: c, Scheme: testScheme(t), OpenShift: true}

	if err := r.reconcileOpenShiftMonitoring(context.Background(), cp); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if err := c.Get(context.Background(), client.ObjectKey{Name: cp.Namespace}, ns); err != nil {
		t.Fatal(err)
	}
	if ns.Labels[userMonitoringLabel] != userMonitoringDisabled {
		t.Errorf("namespace labels = %v, want %s=%s", ns.Labels, userMonitoringLabel, userMonitoringDisabled)
	}
}

// The platform's prometheus-operator overlaps only when it may reconcile
// Prometheus resources in the control-plane namespace, or runs under the
// namespaced operator's controller ID.
func TestPlatformOverlapIsReportedOnlyWhenItCanReconcileOurs(t *testing.T) {
	const ns = "simplyblock"
	platform := func(args ...string) appsv1.Deployment {
		d := appsv1.Deployment{}
		d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "kube-rbac-proxy"}, {Name: platformPrometheusOperator, Args: args}}
		return d
	}
	for name, tc := range map[string]struct {
		platform appsv1.Deployment
		overlap  bool
	}{
		"scoped to openshift-monitoring, own ID": {platform(
			"--prometheus-instance-namespaces=openshift-monitoring",
			"--controller-id=openshift-monitoring/prometheus-operator"), false},
		"instance namespaces include ours": {platform(
			"--prometheus-instance-namespaces=openshift-monitoring,"+ns,
			"--controller-id=openshift-monitoring/prometheus-operator"), true},
		"unscoped": {platform("--controller-id=openshift-monitoring/prometheus-operator"), true},
		"our controller ID": {platform(
			"--prometheus-instance-namespaces=openshift-monitoring",
			"--controller-id="+prerequisites.OpenShiftPrometheusControllerID(ns)), true},
	} {
		if got := platformOverlap(tc.platform, ns) != ""; got != tc.overlap {
			t.Errorf("%s: overlap = %v, want %v", name, got, tc.overlap)
		}
	}
}

// A cluster without the platform's prometheus-operator is no overlap and no error.
func TestNoPlatformPrometheusOperatorIsNotAnError(t *testing.T) {
	cp := localControlPlane()
	ns := &corev1.Namespace{}
	ns.Name = cp.Namespace
	r := &ControlPlaneReconciler{Images: imagestest.Resolver(t), Client: newClient(t, ns), Scheme: testScheme(t), OpenShift: true}
	if err := r.reconcileOpenShiftMonitoring(context.Background(), cp); err != nil {
		t.Errorf("reconcile: %v", err)
	}
}

// The job's Secret is applied before the Prometheus resource that reads it, so
// the prometheus-operator never syncs against a Secret that does not exist yet.
func TestTheScrapeSecretIsAppliedBeforeThePrometheusResource(t *testing.T) {
	cp := localControlPlane()
	secret, prom := -1, -1
	for i, o := range openShiftPrometheus(cp, managementAPIObjects(cp)) {
		switch {
		case o.GetName() == prometheusScrapeSecret:
			secret = i
		case o.GetName() == prometheusName && o.GetObjectKind().GroupVersionKind() == prometheusGVK:
			prom = i
		}
	}
	if secret < 0 || prom < 0 || secret > prom {
		t.Errorf("Secret at %d, Prometheus at %d, want the Secret first", secret, prom)
	}
}
