// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The pieces every workload built from the control plane's own image shares.
//
// Three of the four workloads in the management API step are the same thing with
// a different entry point: the same image, the same account, the same cluster
// file mounted at the same path, the same log level read out of the same
// ConfigMap, and the same resource envelope. The monitoring pool and the task
// runner are that shape repeated ten and seventeen times inside one pod, which
// is why the services they run are a table here rather than a wall of container
// literals.
//
// The chart expressed the shared half as the `simplyblock.commonContainer`
// template, and this is the same set of decisions in Go. Where a value came from
// a chart value with no field on the ControlPlane spec, the chart's default is
// the constant below and the reason it is not configurable is stated beside it.

package controlplane

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The environment the control plane reads that has no field on the ControlPlane
// spec.
//
// design-controlplane.md's LocalControlPlane carries the image, the sizing,
// and the scheduling, and nothing else: the rest of what the chart took as
// values is either about the observability half this install does not apply or
// is a constant the control plane and the operator have to agree on. These are
// the second kind, so they are constants rather than fields nobody would set
// differently.
const (
	// lvolNVMfPortStart is the first port of the range logical volumes are
	// published on. The storage nodes and the control plane have to agree on it,
	// and the operator's own workloads are built from the same number.
	lvolNVMfPortStart = "9110"

	// prometheusHost and prometheusPort are where the control plane pushes the
	// metrics it collects: the Prometheus this install runs.
	prometheusHost = ComponentPrometheus
	prometheusPort = "9090"

	// logLevelKey is the key in the shared ConfigMap every workload reads its
	// log level from, and defaultLogLevel is what the install writes there. The
	// default is named because a workload that runs before the ConfigMap exists
	// carries it literally, and the two have to say the same thing.
	logLevelKey     = "LOG_LEVEL"
	defaultLogLevel = "DEBUG"
)

// serviceResources is the envelope every service container runs in. It is the
// chart's commonContainer block: small requests, because a monitoring pod runs
// ten of these and a task pod seventeen, and a limit high enough that one of
// them doing real work is not throttled.
func serviceResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("300m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}
}

// activationResources is the envelope of a container a cluster activation runs
// in: the management API, where the activate request runs it today, and the
// cluster-expand runner, which serves it as a task. An activation is the largest
// thing the control plane does and grows with the cluster: on 16 storage nodes
// it added between 1.1 and 1.3 GiB to the process it ran in, which reached
// 1.8 GiB in a container limited to 2 GiB, and at a 500m limit it was throttled
// for all of its two to three minutes. Killed there, it leaves the cluster
// in_activation. The limits are that measurement with room for a cluster about
// twice that size; the requests stay small, because the room is used for
// minutes in a cluster's life.
func activationResources(requestCPU, requestMemory string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(requestCPU),
			corev1.ResourceMemory: resource.MustParse(requestMemory),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("4Gi"),
		},
	}
}

// pingSecurityContext lets any group ping without sudo or CAP_NET_RAW. Despite
// its name, the sysctl covers ICMPv6 as well. OpenShift's CRI-O and containerd
// 2.0+ set it by default. containerd 1.x and upstream CRI-O do not.
func pingSecurityContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		Sysctls: []corev1.Sysctl{{Name: "net.ipv4.ping_group_range", Value: "0 2147483647"}},
	}
}

// logLevelEnv reads the shared log level, which is what makes changing it one
// ConfigMap edit rather than a rebuild of every workload.
func logLevelEnv() corev1.EnvVar {
	return corev1.EnvVar{
		Name: "SIMPLYBLOCK_LOG_LEVEL",
		ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: configMapName},
				Key:                  logLevelKey,
			},
		},
	}
}

// controlPlaneEnv is the environment every container running the control
// plane's image carries, and the only place it is built. The control plane's
// shared code reads all of it at import time, so a container missing a variable
// runs with that variable's default. For K8S_NAMESPACE the default is the
// namespace named simplyblock, which in any other release namespace sends every
// Kubernetes call the process makes to the wrong place.
func controlPlaneEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		{
			// The namespace the pod runs in, which is how the control plane
			// addresses the Kubernetes objects it manages.
			Name: "K8S_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
			},
		},
		// Where a container pushes what it measures, carried also by the
		// containers that measure nothing.
		{Name: "PROMETHEUS_URL", Value: prometheusHost},
		{Name: "PROMETHEUS_PORT", Value: prometheusPort},
	}
}

// monitoringSecretKey is the key the monitoring stack's admin password is read
// from in the Secret the spec names. The chart's Secret carries it under this
// key, and the control plane reads an environment variable of the same name.
const monitoringSecretKey = "MONITORING_SECRET"

// monitoringSecretEnv hands the monitoring stack's admin password to a container
// that provisions it: the management API, which opens the Graylog input and
// creates the Grafana user when the first cluster is created, and the admin pod,
// whose command-line tooling does the same for a management node. Nothing is
// returned when the spec names no Secret.
func monitoringSecretEnv(managed *simplyblockv1alpha2.LocalControlPlane) []corev1.EnvVar {
	ref := managed.MonitoringSecretRef()
	if ref == nil {
		return nil
	}
	return []corev1.EnvVar{{
		Name: monitoringSecretKey,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: *ref,
				Key:                  monitoringSecretKey,
			},
		},
	}}
}

// clusterFileMount is how a container reaches FoundationDB. The ConfigMap behind
// it is written by the FoundationDB operator and re-written when the
// coordinators change, which is why the workloads that mount it are annotated
// for restart on its change.
func clusterFileMount() corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      clusterFileVolume,
		MountPath: clusterFilePath,
		SubPath:   clusterFileSubURL,
	}
}

// clusterFileVolumeSource projects the single key of that ConfigMap to the file
// name the client library expects.
func clusterFileVolumeSource() corev1.Volume {
	return corev1.Volume{
		Name: clusterFileVolume,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: clusterFileConfigMapName},
				Items: []corev1.KeyToPath{
					{Key: clusterFileKey, Path: clusterFileSubURL},
				},
			},
		},
	}
}

// service is one long-running control-plane process: a name, the module that is
// its entry point, and whatever environment it needs beyond the shared set.
type service struct {
	// name is the container's name, and what a `kubectl logs -c` names.
	name string

	// module is the Python module run as the container's command, relative to
	// the image's working directory.
	module string

	// command, when set, replaces "python3 <module>": for a service that is not
	// shipped as a Python module by every image the operator meets (the two-node
	// event collector, a binary up to 26.4.0-beta6).
	command []string

	// extraEnv is what this one service needs that the shared set does not
	// carry. Most of them need nothing.
	extraEnv []corev1.EnvVar

	// resources, when set, replaces serviceResources: for the one service whose
	// work does not fit the shared envelope.
	resources *corev1.ResourceRequirements
}

// container builds one service container from the shared shape.
func (s service) container(
	local *simplyblockv1alpha2.LocalControlPlane, image string, pullPolicy corev1.PullPolicy,
) corev1.Container {
	env := append([]corev1.EnvVar{}, s.extraEnv...)
	env = append(env, controlPlaneEnv()...)
	env = append(env, logLevelEnv())
	// These processes are clients of the management API rather than servers, and
	// SB_TLS_CONNECT is what tells them so: a pool left plaintext while the API
	// it calls requires a certificate is a control plane that cannot run its own
	// tasks.
	env = append(env, tlsEnv(local)...)

	resources := serviceResources()
	if s.resources != nil {
		resources = *s.resources
	}

	return corev1.Container{
		Name:            s.name,
		Image:           image,
		ImagePullPolicy: pullPolicy,
		Command:         s.cmd(),
		Env:             env,
		VolumeMounts:    append([]corev1.VolumeMount{clusterFileMount()}, tlsMount(local)...),
		Resources:       resources,
	}
}

// cmd is the container's command: the binary when one is named, else the module.
func (s service) cmd() []string {
	if len(s.command) > 0 {
		return append([]string{}, s.command...)
	}
	return []string{"python3", s.module}
}

// containers builds every service of a pool, in the order they are declared, so
// that the apply produces a stable list rather than one that reorders between
// passes and rolls the Deployment for nothing.
func containers(
	services []service,
	local *simplyblockv1alpha2.LocalControlPlane,
	image string,
	pullPolicy corev1.PullPolicy,
) []corev1.Container {
	out := make([]corev1.Container, 0, len(services))
	for _, s := range services {
		out = append(out, s.container(local, image, pullPolicy))
	}
	return out
}

// scheduling is what every pod the install creates carries from the spec: where
// it may run and what it tolerates. It is one function so that a pod added later
// cannot silently miss the fields an operator set.
func scheduling(local *simplyblockv1alpha2.LocalControlPlane, spec *corev1.PodSpec) {
	if local == nil {
		return
	}
	if len(local.NodeSelector) > 0 {
		spec.NodeSelector = local.NodeSelector
	}
	if len(local.Tolerations) > 0 {
		spec.Tolerations = local.Tolerations
	}
}

// spreadAcrossHosts keeps the replicas of a workload on different machines. It
// is required rather than preferred for the management API and the admin
// surface, which is what makes a second replica worth having: two instances on
// one machine survive a process crash and not the machine.
func spreadAcrossHosts(app string) *corev1.Affinity {
	return &corev1.Affinity{
		PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: app}},
				TopologyKey:   "kubernetes.io/hostname",
			}},
		},
	}
}

// pullPolicyOf is the spec's pull policy, or the default the API declares. A
// zero value reaches this only from an object written before the default landed
// or built in a test, and IfNotPresent is what the marker says.
func pullPolicyOf(local *simplyblockv1alpha2.LocalControlPlane) corev1.PullPolicy {
	if local == nil || local.ImagePullPolicy == "" {
		return corev1.PullIfNotPresent
	}
	return local.ImagePullPolicy
}
