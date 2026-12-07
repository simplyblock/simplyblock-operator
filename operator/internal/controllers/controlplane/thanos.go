// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Thanos Query in front of the Prometheus replicas: it merges them and fills
// one replica's gap from the other, so every query sees the same history.

package controlplane

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	thanosImage   = "quay.io/simplyblock-io/thanos:v0.31.0@sha256:e7d337d6ac2aea3f0f9314ec9830291789e16e2b480b9d353be02d05ce7f2a7e"
	thanosVersion = "v0.31.0"

	// prometheusReplicaLabel is the external label the prometheus-operator puts
	// on each replica's series. Thanos Query deduplicates on it.
	prometheusReplicaLabel = "prometheus_replica"
)

// thanosSidecar serves each replica's data over gRPC. It has no object store.
func thanosSidecar() map[string]any {
	return map[string]any{
		"image":     image(thanosImage),
		"version":   thanosVersion,
		"resources": resources("50m", "64Mi", "200m", "256Mi"),
	}
}

// thanosQueryDeployment answers on Prometheus's port, so the Service keeps its
// name and port and no client changes.
func thanosQueryDeployment(cp *simplyblockv1alpha2.ControlPlane) *appsv1.Deployment {
	labels := map[string]string{appLabel: ComponentThanosQuery}
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromString("http")},
			},
			PeriodSeconds: 10,
		}
	}
	spec := corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true)},
		Affinity:        spreadAcrossHosts(ComponentThanosQuery),
		Containers: []corev1.Container{{
			Name:            "thanos-query",
			Image:           image(thanosImage),
			ImagePullPolicy: pullPolicyOf(cp.Spec.Source.Local),
			Args: []string{
				"query",
				"--http-address=0.0.0.0:" + prometheusPort,
				"--grpc-address=0.0.0.0:10901",
				"--endpoint=dnssrv+_grpc._tcp.prometheus-operated." + cp.Namespace + ".svc",
				"--query.replica-label=" + prometheusReplicaLabel,
			},
			Ports: []corev1.ContainerPort{
				{Name: "http", ContainerPort: 9090},
				{Name: "grpc", ContainerPort: 10901},
			},
			LivenessProbe:  probe("/-/healthy"),
			ReadinessProbe: probe("/-/ready"),
			SecurityContext: &corev1.SecurityContext{
				ReadOnlyRootFilesystem:   ptr.To(true),
				AllowPrivilegeEscalation: ptr.To(false),
				Privileged:               ptr.To(false),
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("50m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			},
		}},
	}
	scheduling(cp.Spec.Source.Local, &spec)

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: ComponentThanosQuery, Namespace: cp.Namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(apiReplicas(cp.Spec.Source.Local)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: map[string]string{utils.AnnotationLogCollector: "true"},
				},
				Spec: spec,
			},
		},
	}
}

// oneAtATime lets a drain evict one pod of app at a time.
func oneAtATime(namespace, app string) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: app, Namespace: namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: app}},
		},
	}
}
