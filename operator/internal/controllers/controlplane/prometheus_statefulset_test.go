// Tests for the Prometheus StatefulSet an OpenShift install runs in place of the
// prometheus-operator's Prometheus.

package controlplane

import (
	"context"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// An OpenShift install runs Prometheus itself, with the scrape jobs the
// prometheus-operator's monitors carry elsewhere, and no Thanos sidecar.
func TestOpenShiftRunsPrometheusAsAStatefulSet(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	c := openShiftMonitoringClient(t, cp)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), OpenShift: true}

	if err := r.applyEverything(ctx, cp, tasksHold{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	noMonitoringObjects(t, c)

	var set appsv1.StatefulSet
	if err := c.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: ComponentPrometheus}, &set); err != nil {
		t.Fatalf("no Prometheus StatefulSet: %v", err)
	}
	if set.Spec.ServiceName != legacyPrometheusHeadless {
		t.Errorf("serviceName = %q, want %q, which a 26.3 StatefulSet carries and cannot change",
			set.Spec.ServiceName, legacyPrometheusHeadless)
	}
	if n := len(set.Spec.VolumeClaimTemplates); n != 1 || set.Spec.VolumeClaimTemplates[0].Name != "storage-volume" {
		t.Errorf("volumeClaimTemplates = %+v, want the 26.3 storage-volume", set.Spec.VolumeClaimTemplates)
	}
	containers := set.Spec.Template.Spec.Containers
	if len(containers) != 1 || containers[0].Name != "prometheus" {
		t.Fatalf("containers = %d, want Prometheus alone", len(containers))
	}
	for _, arg := range []string{
		"--storage.tsdb.retention.time=" + prometheusRetention,
		"--storage.tsdb.retention.size=" + prometheusRetentionSize,
	} {
		if !slices.Contains(containers[0].Args, arg) {
			t.Errorf("args %v lack %s", containers[0].Args, arg)
		}
	}

	var config corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: legacyPrometheusConfig}, &config); err != nil {
		t.Fatalf("no scrape configuration: %v", err)
	}
	for _, job := range []string{"simplyblock_metrics", "fdb_metrics", "simplyblock_rebalancer_probe"} {
		if !strings.Contains(config.Data["prometheus.yml"], "job_name: '"+job+"'") {
			t.Errorf("prometheus.yml lacks the %s job", job)
		}
	}
	if set.Spec.Template.Annotations[prometheusConfigHashAnnotation] == "" {
		t.Error("the pod template carries no configuration hash, so a changed configuration is never loaded")
	}

	for _, name := range []string{ComponentPrometheus, legacyPrometheusHeadless} {
		if err := c.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, &corev1.Service{}); err != nil {
			t.Errorf("no Service %s: %v", name, err)
		}
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: prometheusTokenSecret}, &corev1.Secret{}); err == nil {
		t.Error("the token Secret only the ScrapeConfig reads was applied")
	}
}

// The control plane's status reads the StatefulSet an OpenShift install runs.
func TestObserveReadsTheOpenShiftPrometheus(t *testing.T) {
	c := newClient(t, statefulSet(ComponentPrometheus, 1, 1))

	components, err := observe(context.Background(), c, testNamespace)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	for _, status := range components {
		if status.Name == ComponentPrometheus && (status.Desired != 1 || status.Ready != 1) {
			t.Errorf("%s = %d/%d ready, want 1/1", ComponentPrometheus, status.Ready, status.Desired)
		}
	}
}
