// The Prometheus an OpenShift install runs as a StatefulSet of its own: the
// cluster's prometheus-operator reconciles only openshift-monitoring and serves
// no ScrapeConfig. The names are the 26.3 StatefulSet's, so an upgrade adopts it
// and its volume in place.

package controlplane

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	// prometheusDataVolume is the 26.3 claim template's name; the template
	// cannot change on a StatefulSet that exists.
	prometheusDataVolume = "storage-volume"
	prometheusTLSPath    = "/etc/prometheus/tls"

	// prometheusConfigHashAnnotation rolls the pod when the scrape
	// configuration changes, since Prometheus reads it only at start.
	prometheusConfigHashAnnotation = "storage.simplyblock.io/prometheus-config-hash"
)

// withPrometheusStatefulSet replaces the prometheus-operator objects with the
// StatefulSet and its configuration.
func withPrometheusStatefulSet(cp *simplyblockv1alpha2.ControlPlane, objects []client.Object) []client.Object {
	operatorObjects := map[string]bool{}
	for _, o := range prometheusObjects(cp) {
		operatorObjects[objectKey(o)] = true
	}
	kept := objects[:0:0]
	for _, o := range objects {
		if !operatorObjects[objectKey(o)] {
			kept = append(kept, o)
		}
	}
	return append(kept, prometheusStatefulSetObjects(cp)...)
}

func objectKey(o client.Object) string {
	return fmt.Sprintf("%T/%s/%s", o, o.GetObjectKind().GroupVersionKind().Kind, o.GetName())
}

// prometheusStatefulSetObjects is the account and its discovery grant, the
// scrape configuration, the server, and its two Services.
func prometheusStatefulSetObjects(cp *simplyblockv1alpha2.ControlPlane) []client.Object {
	ns := cp.Namespace
	config := prometheusStatefulSetConfig(cp)
	objects := []client.Object{
		serviceAccount(ns, prometheusServiceAccount, nil),
		prometheusRole(ns),
		prometheusRoleBinding(ns),
		config,
		prometheusStatefulSetObject(cp, hashConfigMapData(config.Data)),
		prometheusService(ns),
		prometheusHeadless(ns),
	}
	if prometheusHasOwnCertificate(cp.Spec.Source.Local) {
		objects = append(objects, prometheusClientCertificateObject(ns))
	}
	return objects
}

// prometheusStatefulSetConfig scrapes the management API once through its
// Service with the account's token, the database exporter, and the rebalancer
// probes found by their pod annotations.
func prometheusStatefulSetConfig(cp *simplyblockv1alpha2.ControlPlane) *corev1.ConfigMap {
	local := cp.Spec.Source.Local
	var b strings.Builder
	b.WriteString(`global:
  scrape_interval: 30s
  external_labels:
    monitor: 'codelab-monitor'

scrape_configs:
  - job_name: 'simplyblock_metrics'
    scrape_timeout: 30s
    static_configs:
      - targets: ['` + ComponentWebAPI + `:5000']
    metrics_path: '/api/v2/metrics'
`)
	if local.ServesTLS() {
		b.WriteString(`    scheme: https
    tls_config:
      ca_file: ` + prometheusTLSPath + `/ca.crt
      server_name: ` + ComponentWebAPI + `
`)
		if local.RequiresClientCertificate() {
			b.WriteString(`      cert_file: ` + prometheusTLSPath + `/tls.crt
      key_file: ` + prometheusTLSPath + `/tls.key
`)
		}
	}
	b.WriteString(`    authorization:
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token

  - job_name: 'fdb_metrics'
    static_configs:
      - targets: ['` + ComponentFDBExporter + `:9444']
        labels:
          namespace: ` + cp.Namespace + `
    honor_labels: true
    metrics_path: '/metrics'

  - job_name: 'simplyblock_rebalancer_probe'
    kubernetes_sd_configs:
      - role: pod
        namespaces:
          names: ['` + cp.Namespace + `']
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_annotation_prometheus_simplyblock_io_scrape]
        action: keep
        regex: 'true'
      - source_labels: [__meta_kubernetes_pod_container_port_name]
        action: keep
        regex: latency-metrics
      - source_labels: [__meta_kubernetes_pod_ip, __meta_kubernetes_pod_annotation_prometheus_simplyblock_io_port]
        action: replace
        regex: '(.+);(.+)'
        replacement: '$1:$2'
        target_label: __address__
      - source_labels: [__meta_kubernetes_pod_annotation_prometheus_simplyblock_io_path]
        action: replace
        regex: '(.+)'
        target_label: __metrics_path__
`)
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: legacyPrometheusConfig, Namespace: cp.Namespace,
			Labels: map[string]string{appLabel: ComponentPrometheus},
		},
		Data: map[string]string{"prometheus.yml": b.String()},
	}
}

// prometheusTLSVolume is Prometheus's own client Secret where it has one, and
// the shared control-plane volume otherwise.
func prometheusTLSVolume(local *simplyblockv1alpha2.LocalControlPlane) []corev1.Volume {
	if !prometheusHasOwnCertificate(local) {
		return tlsVolume(local)
	}
	return []corev1.Volume{{
		Name: tlsVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: prometheusClientSecret},
		},
	}}
}

// prometheusStatefulSetObject is one server with a volume, keeping the history
// the prometheus-operator's Prometheus keeps elsewhere.
func prometheusStatefulSetObject(cp *simplyblockv1alpha2.ControlPlane, configHash string) *appsv1.StatefulSet {
	local := cp.Spec.Source.Local
	labels := map[string]string{appLabel: ComponentPrometheus}
	const configVolume = "config"

	mounts := []corev1.VolumeMount{
		{Name: prometheusDataVolume, MountPath: "/prometheus"},
		{Name: configVolume, MountPath: "/etc/prometheus/config", ReadOnly: true},
	}
	volumes := []corev1.Volume{
		{Name: configVolume, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: legacyPrometheusConfig},
		}}},
	}
	if local.ServesTLS() {
		volumes = append(volumes, prometheusTLSVolume(local)...)
		mounts = append(mounts, corev1.VolumeMount{Name: tlsVolumeName, MountPath: prometheusTLSPath, ReadOnly: true})
	}

	spec := corev1.PodSpec{
		ServiceAccountName: prometheusServiceAccount,
		// The image runs as nobody; the group makes a fresh volume writable.
		SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To(int64(65534))},
		Volumes:         volumes,
		Containers: []corev1.Container{{
			Name:            "prometheus",
			Image:           image(prometheusImage),
			ImagePullPolicy: pullPolicyOf(local),
			Args: []string{
				"--config.file=/etc/prometheus/config/prometheus.yml",
				"--storage.tsdb.path=/prometheus",
				"--storage.tsdb.retention.time=" + prometheusRetention,
				"--storage.tsdb.retention.size=" + prometheusRetentionSize,
				"--web.enable-lifecycle",
			},
			Ports:        []corev1.ContainerPort{{Name: "web", ContainerPort: 9090}},
			VolumeMounts: mounts,
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
					Path: "/-/ready", Port: intstrFromInt(9090),
				}},
				InitialDelaySeconds: 10,
				PeriodSeconds:       10,
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
		}},
	}
	scheduling(local, &spec)

	claim := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: prometheusDataVolume},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(prometheusVolumeSize)},
			},
		},
	}
	if class := storageClassOf(cp); class != "" {
		claim.Spec.StorageClassName = ptr.To(class)
	}

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: ComponentPrometheus, Namespace: cp.Namespace, Labels: labels},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: legacyPrometheusHeadless,
			Replicas:    ptr.To(int32(1)),
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
					Annotations: map[string]string{
						utils.AnnotationLogCollector:   "true",
						prometheusConfigHashAnnotation: configHash,
					},
				},
				Spec: spec,
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{claim},
		},
	}
}

// prometheusHeadless governs the StatefulSet; a 26.3 StatefulSet names it.
func prometheusHeadless(namespace string) *corev1.Service {
	labels := map[string]string{appLabel: ComponentPrometheus}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: legacyPrometheusHeadless, Namespace: namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Selector:  labels,
			Ports:     []corev1.ServicePort{{Name: "http", Port: 9090, TargetPort: intstrFromInt(9090)}},
		},
	}
}
