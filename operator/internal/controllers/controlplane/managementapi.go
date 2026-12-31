// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The management API and the workloads beside it: what the ApplyingAPI step
// applies, and the Service status.endpoint resolves to.
//
// Four workloads share one image, one account, and one configuration, and they
// differ in what they run. The management API serves the REST surface every
// controller in this operator calls. The monitoring pool watches nodes, devices,
// volumes, and snapshots and writes what it sees. The task runner executes the
// queued work those two produce. The admin surface runs nothing and exists to be
// exec'd into, which is why its command is a sleep.
//
// The exporter is the fifth object here and is not built from that image: it
// reads FoundationDB's status JSON through the client library and publishes it
// as metrics. It sits in this step rather than the FoundationDB one because what
// it needs is the cluster file the database's own step produces, so it can only
// run once that step has finished.

package controlplane

import (
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// fdbExporterImage turns FoundationDB's machine-readable status into Prometheus
// metrics. It is upstream's exporter mirrored to simplyblock's registry, named
// with its registry like every other control-plane image, and pinned for the
// same reason the database's images are.
const fdbExporterImage = "quay.io/simplyblock-io/foundationdb-exporter:3.1.0"

// managementAPIObjects is everything the ApplyingAPI step writes, in the order it
// depends on itself: the account and the configuration, then the roles that name
// the account, then the workloads that run under it, then the Service in front
// of the one that serves, then the serving Certificate, and last the optional
// monitoring objects.
func managementAPIObjects(cp *simplyblockv1alpha2.ControlPlane) []client.Object {
	ns := cp.Namespace
	//nolint:prealloc // the literal is the declaration; the append below is the conditional set
	objects := []client.Object{
		serviceAccount(ns, serviceAccountName, eksRoleARNAnnotation(cp)),
		sharedConfigMap(ns),
		controlPlaneRole(ns),
		controlPlaneRoleBinding(ns),
		controlPlaneClusterRole(),
		controlPlaneClusterRoleBinding(ns),
		podTeardownRole(ns),
		podTeardownRoleBinding(ns),
		serviceReaderClusterRole(),
		serviceReaderClusterRoleBinding(ns),
		webAPIDeployment(cp),
		webAPIService(cp),
		webAPIDisruptionBudget(ns),
		tasksDeployment(cp),
		monitoringDeployment(cp),
		adminControlDeployment(cp),
	}
	// The exporter feeds only the monitoring stack, so a control plane without
	// one does not run it, and an air-gapped install need not mirror its image.
	if cp.Spec.Source.Local.MonitoringEnabled() {
		objects = append(objects, fdbExporterDeployment(cp), fdbExporterService(ns))
	}
	// The serving Certificate goes before the monitoring objects. Every pod
	// above mounts the Secret it issues, and monitoring is optional: an object
	// the API server refuses stops the step at that object, and it must not
	// take the management API down with it.
	objects = append(objects, servingCertificateObjects(cp)...)
	if svc := peerAPIService(cp); svc != nil {
		objects = append(objects, svc)
	}
	objects = append(objects, prometheusObjects(cp)...)
	stampEKSRole(cp, objects)
	return objects
}

// eksRoleTemplateAnnotation carries spec.source.local.eksRoleARN on the pod
// template of every workload running as serviceAccountName. Amazon EKS's
// pod-identity webhook injects the role when a pod is admitted, so a changed
// role reaches running pods only through a new template: this annotation is
// that change.
const eksRoleTemplateAnnotation = "storage.simplyblock.io/eks-role-arn"

// stampEKSRole sets eksRoleTemplateAnnotation on each Deployment among objects
// that runs as serviceAccountName, writing a copy of the annotations so a map
// shared between templates is never written through. A control plane without
// a role stamps nothing, so removing the role is a template change too.
func stampEKSRole(cp *simplyblockv1alpha2.ControlPlane, objects []client.Object) {
	role := eksRoleARNAnnotation(cp)[utils.EKSRoleARNAnnotation]
	if role == "" {
		return
	}
	for _, obj := range objects {
		d, ok := obj.(*appsv1.Deployment)
		if !ok || d.Spec.Template.Spec.ServiceAccountName != serviceAccountName {
			continue
		}
		annotations := make(map[string]string, len(d.Spec.Template.Annotations)+1)
		maps.Copy(annotations, d.Spec.Template.Annotations)
		annotations[eksRoleTemplateAnnotation] = role
		d.Spec.Template.Annotations = annotations
	}
}

// eksRoleARNAnnotation is the annotation that makes serviceAccountName
// authenticate through its IAM role on Amazon EKS, read from the local
// control plane's spec.source.local.eksRoleARN, or nil when it carries none.
func eksRoleARNAnnotation(cp *simplyblockv1alpha2.ControlPlane) map[string]string {
	local := cp.Spec.Source.Local
	if local == nil || local.EKSRoleARN == "" {
		return nil
	}
	return map[string]string{utils.EKSRoleARNAnnotation: local.EKSRoleARN}
}

// managementAPIClusterScoped is the half of that set the garbage collector will
// not remove with the ControlPlane, and which the finalizer therefore deletes.
func managementAPIClusterScoped() []client.Object {
	return []client.Object{
		controlPlaneClusterRole(),
		controlPlaneClusterRoleBinding(""),
		serviceReaderClusterRole(),
		serviceReaderClusterRoleBinding(""),
		metricsReaderClusterRole(),
		metricsReaderClusterRoleBinding(""),
	}
}

// sharedConfigMap holds the one setting every workload reads at run time. It is
// a ConfigMap rather than a field on each Deployment so that changing the log
// level of a whole control plane is one edit, and so that the reloader can roll
// the pods that read it.
func sharedConfigMap(namespace string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: configMapName, Namespace: namespace},
		Data: map[string]string{
			logLevelKey:             defaultLogLevel,
			"LOG_DELETION_INTERVAL": "3d",
		},
	}
}

// controlPlaneClusterRole is what the control plane does to Kubernetes.
//
// It reads pods and workloads in every namespace, labels nodes, and reviews the
// tokens presented to its API. What it writes in its own namespace is in
// controlPlaneRole.
func controlPlaneClusterRole() *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: clusterRoleName},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"configmaps"},
				Verbs:     []string{"get", "list", "watch", "patch", "update"},
			},
			{
				APIGroups: []string{"", "apps"},
				Resources: []string{"pods", "deployments", "statefulsets", "daemonsets"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"pods/log"},
				Verbs:     []string{"get", "list"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"nodes"},
				Verbs:     []string{"get", "list", "watch", "patch", "update"},
			},
			{
				APIGroups: []string{"storage.simplyblock.io"},
				Resources: []string{
					"pools", "lvols", "storageclusters", "storagenodesets", "devices",
					"tasks", "storagebackups",
				},
				Verbs: []string{"get", "list", "patch", "update", "watch"},
			},
			{
				APIGroups: []string{"storage.simplyblock.io"},
				Resources: []string{
					"pools/status", "lvols/status", "storageclusters/status",
					"storagenodesets/status", "devices/status", "tasks/status",
					"storagebackups/status",
				},
				Verbs: []string{"get", "patch", "update"},
			},
			{
				// rbac-justified: activating a cluster narrows the storage
				// MachineConfigPool's maxUnavailable from its bring-up width to
				// what the storage can lose at once (set_storage_mcp_max_unavailable
				// in the control plane's cluster_activate). The call is a
				// patch. Refused, it logs a 403 and the pool keeps the bring-up
				// width, so a MachineConfig rollout takes that many workers at
				// once whatever the cluster can afford. get is for the read
				// that precedes the patch once the pool carries the limit its
				// workers were under before simplyblock.
				//
				// Containment: this is patch on every pool and every field of
				// one, the master and worker pools and spec.paused and the
				// selectors included. It cannot be named down to the storage
				// pool, which is called after a cluster id that does not exist
				// when the role is written, and a rule takes no name prefix.
				// What bounds it is the rest of this role: the account already
				// execs into privileged pods and patches nodes. It gets no
				// create or delete, and nothing on MachineConfigs or
				// KubeletConfigs, which stay with the node-bootstrap Job's
				// account. The group does not exist off OpenShift, where the
				// rule grants nothing.
				APIGroups: []string{"machineconfiguration.openshift.io"},
				Resources: []string{"machineconfigpools"},
				Verbs:     []string{"get", "patch"},
			},
			{
				// A TokenReview is how the control plane authenticates a caller
				// presenting a service-account token instead of the static
				// cluster secret.
				APIGroups: []string{"authentication.k8s.io"},
				Resources: []string{"tokenreviews"},
				Verbs:     []string{"create"},
			},
		},
	}
}

// controlPlaneRole is what the control plane writes in its own namespace (#204).
func controlPlaneRole(namespace string) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: controlPlaneRoleName, Namespace: namespace},
		Rules: []rbacv1.PolicyRule{
			{
				// rbac-justified: the cluster's first activation runs `vault operator
				// init` in the KMS pod (configure_kms_on_k8s in the control plane).
				APIGroups: []string{""},
				Resources: []string{"pods/exec"},
				Verbs:     []string{"create", "get"},
			},
			{
				// An upgrade patches the image of the control plane's own workloads.
				APIGroups: []string{"", "apps"},
				Resources: []string{"pods", "deployments", "statefulsets", "daemonsets"},
				Verbs:     []string{"patch", "update"},
			},
		},
	}
}

func controlPlaneRoleBinding(namespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: controlPlaneBindingName, Namespace: namespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "Role", Name: controlPlaneRoleName,
		},
		Subjects: []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: serviceAccountName, Namespace: namespace,
		}},
	}
}

// podTeardownRole is the delete half of what the control plane does to a
// storage node's pod and Service, and it is separate because it is the half
// that never leaves the install namespace.
//
// rbac-justified: a node add that fails after spdk_process_start has already
// created snode-spdk-pod-<port>-<cluster> deletes it straight through the API
// server (_abort_started_spdk in the control plane's storage_node_ops). The node
// agent that would otherwise do it runs on the host the add is abandoning and is
// unreachable in exactly that case, so the fallback through the agent is not a
// substitute. Left behind, the pod holds the host's hugepages, so every later
// add on that host stays Pending on an "Insufficient hugepages-2Mi" event.
//
// A node on the pod network has a Service in front of that pod,
// snode-spdk-svc-<port>-<cluster>, which the agent creates before the pod so
// the pod can report the Service's address. The same abort, and a node removal,
// delete it the same way (_delete_spdk_service_via_k8s), for the same reason.
// Without the verb the teardown logs a 403 and the Service outlives the add.
//
// Containment: delete on pods and services in one namespace, with no create
// beside it. The account cannot replace what it removes, and the workloads it
// can remove are recreated by their own controllers. It is capped by the
// manager's own cluster-wide delete on pods and services, which the storage
// node and control plane reconcilers already hold.
func podTeardownRole(namespace string) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: podTeardownRoleName, Namespace: namespace},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""},
			Resources: []string{"pods", "services"},
			Verbs:     []string{"delete"},
		}},
	}
}

func podTeardownRoleBinding(namespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: podTeardownBindingName, Namespace: namespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "Role", Name: podTeardownRoleName,
		},
		Subjects: []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: serviceAccountName, Namespace: namespace,
		}},
	}
}

func controlPlaneClusterRoleBinding(namespace string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: clusterRoleBindingName},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: clusterRoleName,
		},
		Subjects: []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: serviceAccountName, Namespace: namespace,
		}},
	}
}

// serviceReaderClusterRole lets the namespace's default account resolve
// services, endpoints, and nodes. It is bound to `default` rather than to the
// control plane's own account because what needs it is the tooling run inside
// pods that did not name an account.
func serviceReaderClusterRole() *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: serviceReaderRoleName},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""},
			Resources: []string{"services", "pods", "endpoints", "nodes"},
			Verbs:     []string{"get", "list", "watch"},
		}},
	}
}

func serviceReaderClusterRoleBinding(namespace string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: serviceReaderBindingName},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: serviceReaderRoleName,
		},
		Subjects: []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: "default", Namespace: namespace,
		}},
	}
}

// webAPIDeployment is the management API: the endpoint every controller in this
// operator calls, and the one workload whose absence is an outage.
//
// Two replicas by default, spread across machines, rolled one at a time with no
// surge. That combination is what lets a pod be replaced while the control plane
// keeps answering, and three things in the design rest on it: Degraded is a
// component below its desired count while the probe still passes, a Restart
// restarts the workload after draining rather than instead of serving, and an
// Upgrade rolls this Deployment.
func webAPIDeployment(cp *simplyblockv1alpha2.ControlPlane) *appsv1.Deployment {
	managed := cp.Spec.Source.Local
	labels := map[string]string{appLabel: ComponentWebAPI}

	//nolint:prealloc // the literal is the declaration; the append below is the shared set
	env := []corev1.EnvVar{
		logLevelEnv(),
		{Name: "LVOL_NVMF_PORT_START", Value: lvolNVMfPortStart},
		{Name: "ENABLE_MONITORING", Value: strconv.FormatBool(managed.MonitoringEnabled())},
		{Name: "FLASK_DEBUG", Value: "False"},
		{Name: "FLASK_ENV", Value: "production"},
		// The operator's own account is the one caller the control plane has to
		// trust before anything else works: every controller in this process
		// authenticates with its token.
		{Name: "SB_K8S_ADMIN_SERVICE_ACCOUNTS", Value: adminServiceAccounts(cp.Namespace)},
		{Name: "SB_K8S_METRICS_SERVICE_ACCOUNTS",
			Value: "system:serviceaccount:" + cp.Namespace + ":simplyblock-prometheus"},
		// How long a stopping management API waits for the operations it is
		// running, which the grace period below is sized from.
		{Name: "SB_OPERATION_WAIT_SECONDS", Value: strconv.Itoa(webAPIOperationWaitSeconds)},
		{Name: "SB_CONNECTION_DRAIN_SECONDS", Value: strconv.Itoa(webAPIConnectionDrainSeconds)},
	}
	if ref := managed.AdminTokenSecretRef; ref != nil && ref.Name != "" {
		// Sourced from the Secret directly rather than read and copied in here,
		// so this operator never itself holds the plaintext -- the same reason
		// resolveManaged reads ManagedControlPlane.CredentialsSecretRef on the
		// other side only to attach it to a request, never to log or store it.
		env = append(env, corev1.EnvVar{
			Name: "SB_ADMIN_TOKENS",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: *ref,
					Key:                  "token",
				},
			},
		})
	}
	env = append(env, controlPlaneEnv()...)
	env = append(env, monitoringSecretEnv(managed)...)
	env = append(env, tlsEnv(managed)...)
	env = append(env, webAPITLSEnv(managed)...)

	spec := corev1.PodSpec{
		ServiceAccountName: serviceAccountName,
		Affinity:           spreadAcrossHosts(ComponentWebAPI),
		SecurityContext:    pingSecurityContext(),
		Containers: []corev1.Container{{
			Name:            "webappapi",
			Image:           localImage(cp),
			ImagePullPolicy: pullPolicyOf(managed),
			Command:         []string{"python3", "simplyblock_web/app.py"},
			Ports:           []corev1.ContainerPort{{ContainerPort: webAPIPort}},
			Env:             env,
			VolumeMounts:    append([]corev1.VolumeMount{clusterFileMount()}, tlsMount(managed)...),
			Resources:       webAPIResources(managed),
			LivenessProbe:   webAPILivenessProbe(managed),
			ReadinessProbe:  webAPIReadinessProbe(managed),
			// Removing a pod from the Service and stopping it start together, and
			// the endpoint update takes a moment to reach every node. The pod keeps
			// serving through webAPIDrainSeconds so that no request reaches a
			// process that already stopped.
			// An exec rather than the sleep action, which a cluster before
			// Kubernetes 1.30 does not admit.
			Lifecycle: &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{Command: []string{"sleep", strconv.Itoa(webAPIDrainSeconds)}},
			}},
		}},
		TerminationGracePeriodSeconds: ptr.To(int64(
			webAPIDrainSeconds + webAPIConnectionDrainSeconds +
				webAPIOperationWaitSeconds + webAPIShutdownSeconds)),
		Volumes: append([]corev1.Volume{clusterFileVolumeSource()},
			tlsVolume(managed)...),
	}
	scheduling(managed, &spec)

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ComponentWebAPI,
			Namespace: cp.Namespace,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(apiReplicas(managed)),
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxSurge:       ptr.To(intstr.FromInt32(0)),
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
				},
			},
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

// webAPIHealthPath answers whether the process itself is up, with no database
// involved. webAPIReadyPath is the one that also reads FoundationDB, so a pod
// passes it only once it can do something meaningful. Both are the v2 API's
// /_meta mount; the v1 API had one endpoint conflating the two questions.
const (
	webAPIHealthPath = "/api/v2/_meta/health"
	webAPIReadyPath  = "/api/v2/_meta/ready"
)

// webAPILivenessProbe asks only whether the process answers. It must not depend
// on FoundationDB: a stall there is the readiness probe's job to act on, and a
// liveness probe that also failed on it would restart every replica into the
// same outage instead of just taking them out of the Service.
func webAPILivenessProbe(managed *simplyblockv1alpha2.LocalControlPlane) *corev1.Probe {
	return webAPIProbe(managed, webAPIHealthPath)
}

// webAPIReadinessProbe keeps the Service from routing to a pod that does not
// answer yet. Without it a replacement pod receives connections the moment its
// container starts, before the API listens, and callers see connection refused
// for the seconds that takes; a rollout or a drain does this to every pod.
//
// Six failures five seconds apart take a pod out: a FoundationDB recovery or a
// replacement moving roles pauses the database for seconds, and a probe that
// failed both replicas on that would empty the Service and turn a slow answer
// into a refused connection. A pod that never comes up, the case the probe is
// for, still stays out of the Service until it answers.
func webAPIReadinessProbe(managed *simplyblockv1alpha2.LocalControlPlane) *corev1.Probe {
	return webAPIProbe(managed, webAPIReadyPath)
}

// webAPIProbe is the transport the liveness and readiness probes share, aimed
// at whichever of the two endpoints the caller asks for.
//
// The kubelet cannot present a client certificate, so under mutual TLS the
// probe runs curl in the container with the pod's own certificate. The server
// is not verified: the probe connects to its own pod over loopback, and the
// serving certificate does not name 127.0.0.1. Without mutual TLS the kubelet
// probes directly, over HTTPS when the API serves TLS.
func webAPIProbe(managed *simplyblockv1alpha2.LocalControlPlane, path string) *corev1.Probe {
	probe := &corev1.Probe{
		PeriodSeconds:    5,
		TimeoutSeconds:   4,
		FailureThreshold: 6,
		SuccessThreshold: 1,
	}
	switch {
	case managed.RequiresClientCertificate():
		probe.Exec = &corev1.ExecAction{Command: []string{
			"curl", "--fail", "--silent", "--show-error", "--insecure", "--max-time", "3",
			"--output", "/dev/null",
			"--cert", tlsMountPath + "/tls.crt", "--key", tlsMountPath + "/tls.key",
			"https://127.0.0.1:" + strconv.Itoa(webAPIPort) + path,
		}}
	case managed.ServesTLS():
		probe.HTTPGet = &corev1.HTTPGetAction{
			Path: path, Port: intstr.FromInt32(webAPIPort), Scheme: corev1.URISchemeHTTPS,
		}
	default:
		probe.HTTPGet = &corev1.HTTPGetAction{Path: path, Port: intstr.FromInt32(webAPIPort)}
	}
	return probe
}

// webAPIDrainSeconds is how long a stopping management API pod keeps serving,
// webAPIConnectionDrainSeconds how long its server then closes the connections
// still open, webAPIOperationWaitSeconds how long it then waits for the
// operations it is running, and webAPIShutdownSeconds what the process has
// beside that to exit.
//
// The operations are a storage node's shutdown and restart, and a cluster's
// start, shutdown, activation, and expansion. The management API answers 202
// for them and runs them on a thread of its own, so they end with the pod. A
// pod that had twenty seconds ended a node's restart, which takes three
// quarters of a minute and longer, and left the node in_restart with nothing
// working on it: every roll of this Deployment that met a restart did that
// (OpenShift, 2026-12-01, where a worker hosting FoundationDB rebooted, the
// coordinator move rolled this Deployment, and the worker's storage node was
// restarted seconds later). A coordinator move no longer rolls it (#466), and a
// rollout or a drain still does.
//
// The wait is the pod's to end early: one with nothing in flight stops as fast
// as before. It is handed to the management API in SB_OPERATION_WAIT_SECONDS,
// and the connection drain in SB_CONNECTION_DRAIN_SECONDS, so the grace period
// is the sum of the numbers the management API runs with and cannot drift
// apart from them. The drain was part of webAPIShutdownSeconds before, at the
// management API's own default.
const (
	webAPIDrainSeconds           = 10
	webAPIConnectionDrainSeconds = 10
	webAPIOperationWaitSeconds   = 270
	webAPIShutdownSeconds        = 10
)

// webAPIDisruptionBudget lets a drain take one management API pod at a time.
// The replicas are on separate nodes, but an EKS node group update drains its
// nodes one after another on a timer: without the budget the second drain can
// evict the other replica while the first one's replacement is still starting.
//
// A replica a storage node's maintenance window holds is left to that window's
// budget. It still counts toward the Deployment's replicas, so while it is held
// this budget allows no eviction of the other one either.
func webAPIDisruptionBudget(namespace string) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: ComponentWebAPI, Namespace: namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			Selector: &metav1.LabelSelector{
				MatchLabels:      map[string]string{appLabel: ComponentWebAPI},
				MatchExpressions: notHeldByAStorageNodeWindow(),
			},
		},
	}
}

// webAPIResources is what the management API asks for, or what the spec states.
//
// The default requests are the chart's. The default limits are the activation
// runner's (clusterActivateResources): a control-plane image from before
// sbcli#1881 runs the activation on a thread of the API's own process, and on 16
// storage nodes it took that process to 1.8 GiB, against a limit of 2 GiB, and
// was throttled at 500m for all of its two to three minutes. Killed there, it
// leaves the cluster in_activation. Only limits are raised, so nothing more is
// reserved on a node; an image that runs activations as tasks does not use the
// room.
func webAPIResources(managed *simplyblockv1alpha2.LocalControlPlane) corev1.ResourceRequirements {
	if managed != nil && (len(managed.Resources.Requests) > 0 || len(managed.Resources.Limits) > 0) {
		return managed.Resources
	}
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: clusterActivateResources().Limits,
	}
}

// webAPIService is what status.endpoint resolves to, and the name the CSI
// driver's configuration and the metrics scrape both carry.
func webAPIService(cp *simplyblockv1alpha2.ControlPlane) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ComponentWebAPI,
			Namespace: cp.Namespace,
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{appLabel: ComponentWebAPI},
			Ports: []corev1.ServicePort{
				{Name: "http", Port: webAPIPort, TargetPort: intstrFromInt(webAPIPort)},
			},
		},
	}
}

// monitoringServices are the watchers the control plane runs: one per subject it
// keeps state about. They are one pod rather than ten because each is a small
// polling loop and the pod is what shares the cluster file and the log level.
func monitoringServices() []service {
	return []service{
		{name: "storage-node-monitor", module: "simplyblock_core/services/storage_node_monitor.py"},
		{
			name:     "mgmt-node-monitor",
			module:   "simplyblock_core/services/mgmt_node_monitor.py",
			extraEnv: []corev1.EnvVar{{Name: "BACKEND_TYPE", Value: "k8s"}},
		},
		{name: "lvol-stats-collector", module: "simplyblock_core/services/lvol_stat_collector.py"},
		{name: "main-distr-event-collector", module: "simplyblock_core/services/main_distr_event_collector.py"},
		{name: "capacity-and-stats-collector", module: "simplyblock_core/services/capacity_and_stats_collector.py"},
		{name: "capacity-monitor", module: "simplyblock_core/services/cap_monitor.py"},
		{name: "health-check", module: "simplyblock_core/services/health_check_service.py"},
		{name: "device-monitor", module: "simplyblock_core/services/device_monitor.py"},
		{name: "lvol-monitor", module: "simplyblock_core/services/lvol_monitor.py"},
		{name: "snapshot-monitor", module: "simplyblock_core/services/snapshot_monitor.py"},
		// Two-node arbitration (sbcli docs/design/two-node-arbitration.md): the
		// arbiter decides verdicts and renews leases; the event collector
		// long-polls each node's jc_wait_events. Both run always: the component
		// model has no per-cluster gate, and both idle while no cluster is a
		// two-node cluster with arbitration on.
		{name: "two-node-arbiter", module: "simplyblock_core/services/two_node_arbiter.py"},
		// The images up to 26.4.0-beta6 ship the collector as a binary, later
		// ones as a module. The operator is upgraded before the control plane,
		// so it runs whichever the image has: a collector that names only the
		// module crash-loops on the older image, and the ControlPlane, Degraded,
		// never passes the upgrade's Preflight.
		{
			name:   "two-node-event-collector",
			module: twoNodeEventCollectorModule,
			command: []string{"/bin/sh", "-c", "if [ -e " + twoNodeEventCollectorModule + " ]; then exec python3 " +
				twoNodeEventCollectorModule + "; else exec " + twoNodeEventCollectorBinary + "; fi"},
		},
	}
}

// The two-node event collector as the images ship it: a Python module after
// 26.4.0-beta6, a binary up to it.
const (
	twoNodeEventCollectorModule = "simplyblock_core/services/two_node_event_collector.py"
	twoNodeEventCollectorBinary = "/usr/local/bin/sb-event-collector"
)

// clusterActivateModule is the cluster activation's task runner, shipped by the
// images that run activations as tasks.
const clusterActivateModule = "simplyblock_core/services/tasks_runner_cluster_activate.py"

// clusterActivateResources is the activation runner's envelope. A 16-node first
// activation added 1.07 to 1.3 GB to its process (kernel memory.peak 1,732 and
// 1,828 MiB, 2026-12-17), so the shared 1 Gi cannot hold it, and at 0.5 CPU
// the same activation ran 135 s under heavy throttling. The request stays
// small: the runner idles between activations.
func clusterActivateResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("4Gi"),
		},
	}
}

// idleWithoutModule runs the module when the image ships it, and otherwise
// waits for the pod to stop. The trap is what makes it stop promptly: a shell
// does not act on a signal while a foreground sleep runs.
func idleWithoutModule(module string) []string {
	return []string{"/bin/sh", "-c", "if [ -e " + module + " ]; then exec python3 " + module +
		"; else trap : TERM INT; sleep infinity & wait; fi"}
}

// taskServices are the runners that execute queued work. Their work is queued,
// which is what makes this component non-essential in the phase table: a runner
// at zero defers what is waiting rather than dropping it, and the queue is still
// there when it comes back.
func taskServices() []service {
	portStart := []corev1.EnvVar{{Name: "LVOL_NVMF_PORT_START", Value: lvolNVMfPortStart}}
	return []service{
		{name: "tasks-node-add-runner", module: "simplyblock_core/services/tasks_runner_node_add.py", extraEnv: portStart},
		{name: "tasks-runner-restart", module: "simplyblock_core/services/tasks_runner_restart.py"},
		{name: "tasks-runner-migration", module: "simplyblock_core/services/tasks_runner_migration.py"},
		{name: "tasks-runner-lvol-migration", module: "simplyblock_core/services/tasks_runner_lvol_migration.py"},
		{name: "tasks-runner-batch-migration", module: "simplyblock_core/services/tasks_runner_batch_migration.py"},
		{name: "tasks-runner-failed-migration", module: "simplyblock_core/services/tasks_runner_failed_migration.py"},
		{name: "tasks-runner-new-device-migration", module: "simplyblock_core/services/tasks_runner_new_dev_migration.py"},
		{name: "tasks-runner-port-allow", module: "simplyblock_core/services/tasks_runner_port_allow.py"},
		{name: "tasks-runner-jc-comp-resume", module: "simplyblock_core/services/tasks_runner_jc_comp.py"},
		{name: "tasks-runner-sync-lvol-del", module: "simplyblock_core/services/tasks_runner_sync_lvol_del.py"},
		// The cluster-expand runner leaves activations to the runner below.
		// The variable means nothing to an image from before the activation
		// task, and an image from after it falls back to serving activations
		// here when the variable is absent (an operator from before this one).
		{
			name:     "tasks-runner-cluster-expand",
			module:   "simplyblock_core/services/tasks_runner_cluster_expand.py",
			extraEnv: []corev1.EnvVar{{Name: "SB_ACTIVATION_RUNNER_DEDICATED", Value: "true"}},
		},
		// The cluster activation (sbcli#1880), the largest operation the
		// control plane runs, in a container of its own: sized for it, and
		// taking no other runner down when it outgrows that. Images from
		// before it do not ship the module; there it idles rather than
		// crash-looping, which would hold the ControlPlane Degraded through
		// the control-plane upgrade that brings the module.
		{
			name:      "tasks-runner-cluster-activate",
			module:    clusterActivateModule,
			command:   idleWithoutModule(clusterActivateModule),
			resources: ptr.To(clusterActivateResources()),
		},
		{name: "tasks-runner-node-removal", module: "simplyblock_core/services/tasks_runner_node_removal.py"},
		{name: "tasks-runner-snapshot-replication", module: "simplyblock_core/services/snapshot_replication.py"},
		{name: "tasks-runner-backup", module: "simplyblock_core/services/tasks_runner_backup.py"},
		{name: "tasks-runner-backup-merge", module: "simplyblock_core/services/backup_merge_service.py"},
		{name: "tasks-runner-replication-final", module: "simplyblock_core/services/tasks_runner_replication_final.py"},
	}
}

// monitoringDeployment and tasksDeployment are the same pod with a different
// service list. One replica each: both are pollers over shared state, and a
// second instance of either would do the same work twice.
func monitoringDeployment(cp *simplyblockv1alpha2.ControlPlane) *appsv1.Deployment {
	return servicePoolDeployment(cp, ComponentMonitoring, monitoringServices())
}

func tasksDeployment(cp *simplyblockv1alpha2.ControlPlane) *appsv1.Deployment {
	d := servicePoolDeployment(cp, ComponentTasks, taskServices())
	d.Spec.Template.Spec.Affinity = outsideTheStoragePlane()
	return d
}

// outsideTheStoragePlane is the task runner's preference for a worker that
// carries no storage node. A storage worker is drained when it joins the
// storage plane and again for every maintenance of it, and the runner on it is
// evicted with whatever add it is driving (taskshold.go). Preferred and not
// required, because on a cluster where every worker is a storage worker it has
// to run on one anyway.
//
// It keys on the storage-plane label as a whole and not on the workers still
// being added, on purpose. The term is part of the pod template, and a term
// that followed the adds would change the template, and so roll the runner, on
// every add: the restart the hold is there to prevent.
func outsideTheStoragePlane() *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
			Weight: 100,
			Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: kube.LabelStorageNodeSet, Operator: corev1.NodeSelectorOpDoesNotExist,
			}}},
		}},
	}}
}

// servicePoolDeployment builds one pod holding a list of the control plane's
// long-running processes.
func servicePoolDeployment(
	cp *simplyblockv1alpha2.ControlPlane, name string, services []service,
) *appsv1.Deployment {
	managed := cp.Spec.Source.Local
	labels := map[string]string{appLabel: name}

	spec := corev1.PodSpec{
		ServiceAccountName: serviceAccountName,
		Containers:         containers(services, managed, localImage(cp), pullPolicyOf(managed)),
		SecurityContext:    pingSecurityContext(),
		Volumes: append([]corev1.Volume{clusterFileVolumeSource()},
			tlsVolume(managed)...),
	}
	scheduling(managed, &spec)

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: cp.Namespace,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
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

// adminControlDeployment runs nothing. It is a pod with the control plane's
// tooling, its cluster file, and its account, kept alive so that an
// administrator can exec into it, which is how the command-line surface is
// reached on a deployment that has no shell access to the control plane's hosts.
func adminControlDeployment(cp *simplyblockv1alpha2.ControlPlane) *appsv1.Deployment {
	managed := cp.Spec.Source.Local
	labels := map[string]string{appLabel: ComponentAdminControl}

	//nolint:prealloc // the literal is the declaration; the append below is the shared set
	env := []corev1.EnvVar{
		{Name: "LVOL_NVMF_PORT_START", Value: lvolNVMfPortStart},
		logLevelEnv(),
	}
	env = append(env, controlPlaneEnv()...)
	env = append(env, monitoringSecretEnv(managed)...)
	env = append(env, tlsEnv(managed)...)

	spec := corev1.PodSpec{
		ServiceAccountName: serviceAccountName,
		Affinity:           spreadAcrossHosts(ComponentAdminControl),
		SecurityContext:    pingSecurityContext(),
		Containers: []corev1.Container{{
			Name:            "simplyblock-control",
			Image:           localImage(cp),
			ImagePullPolicy: pullPolicyOf(managed),
			// Trapping the two signals is what makes the pod terminate promptly
			// on a delete instead of waiting out its grace period: bash does not
			// act on a signal while a foreground sleep is running.
			Command:      []string{"/bin/bash", "-c", "trap : TERM INT; sleep infinity & wait"},
			Env:          env,
			VolumeMounts: append([]corev1.VolumeMount{clusterFileMount()}, tlsMount(managed)...),
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("600m"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
		}},
		Volumes: append([]corev1.Volume{clusterFileVolumeSource()},
			tlsVolume(managed)...),
	}
	scheduling(managed, &spec)

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ComponentAdminControl,
			Namespace: cp.Namespace,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(apiReplicas(managed)),
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxSurge:       ptr.To(intstr.FromInt32(0)),
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
				},
			},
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

// fdbExporterDeployment publishes the database's own view of itself as metrics,
// which is the half of a FoundationDB problem that pod counts cannot show: write
// latency, storage lag, and coordinator health.
func fdbExporterDeployment(cp *simplyblockv1alpha2.ControlPlane) *appsv1.Deployment {
	const tmpVolume = "tmp"
	labels := map[string]string{appLabel: ComponentFDBExporter}
	// The exporter opens the database like any other client, so peer TLS is its
	// decision too: the cluster file it is given names TLS coordinators, and a
	// client with no certificate hangs in the handshake rather than failing.
	peerTLS := fdbPeerTLS(cp)

	spec := corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot: ptr.To(true),
			RunAsUser:    ptr.To(int64(4059)),
			RunAsGroup:   ptr.To(int64(4059)),
			FSGroup:      ptr.To(int64(4059)),
		},
		Volumes: append([]corev1.Volume{
			{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			clusterFileVolumeSource(),
		}, peerVolumeIf(peerTLS)...),
		Containers: []corev1.Container{{
			Name:  "exporter",
			Image: fdbExporterImage,
			Env: append([]corev1.EnvVar{
				{Name: "FDB_CLUSTER_FILE", Value: clusterFilePath},
			}, peerEnvIf(peerTLS)...),
			Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: fdbExporterPort}},
			LivenessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{Path: "/metrics", Port: intstr.FromString("metrics")},
				},
				InitialDelaySeconds: 15,
				PeriodSeconds:       30,
			},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{Path: "/metrics", Port: intstr.FromString("metrics")},
				},
				InitialDelaySeconds: 5,
				PeriodSeconds:       10,
			},
			SecurityContext: &corev1.SecurityContext{
				ReadOnlyRootFilesystem:   ptr.To(true),
				AllowPrivilegeEscalation: ptr.To(false),
				Privileged:               ptr.To(false),
			},
			VolumeMounts: append([]corev1.VolumeMount{
				{Name: tmpVolume, MountPath: "/tmp"},
				{
					Name:      clusterFileVolume,
					MountPath: clusterFileDir,
					ReadOnly:  true,
				},
			}, peerMountIf(peerTLS)...),
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("50m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
		}},
		TerminationGracePeriodSeconds: ptr.To(int64(10)),
	}
	scheduling(cp.Spec.Source.Local, &spec)

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ComponentFDBExporter,
			Namespace: cp.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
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

func fdbExporterService(namespace string) *corev1.Service {
	labels := map[string]string{appLabel: ComponentFDBExporter}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ComponentFDBExporter,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{
				{Name: "metrics", Port: fdbExporterPort, TargetPort: intstr.FromString("metrics")},
			},
		},
	}
}

// intstrFromInt names a numeric target port, which is what every Service here
// takes except the exporter's. That one names its container port, because the
// port is declared with a name and matching on it survives a renumber.
func intstrFromInt(port int32) intstr.IntOrString {
	return intstr.FromInt32(port)
}

// extraAdminAccountsEnv names the operator's own environment variable listing
// further service accounts the management API must trust as administrators:
// the Control Center's, which reads every storage cluster through the control
// plane API on a hub whose clusters are not CRDs here. The chart sets it; an
// operator without it trusts only itself, as before.
const extraAdminAccountsEnv = "SB_EXTRA_ADMIN_SERVICE_ACCOUNTS"

// adminServiceAccounts is the operator's own account followed by the extra
// ones. An entry that is not a service account username is ignored rather than
// passed on, so a typo can only narrow who is trusted, never widen it.
func adminServiceAccounts(namespace string) string {
	accounts := []string{"system:serviceaccount:" + namespace + ":simplyblock-operator"}
	for _, a := range strings.Split(os.Getenv(extraAdminAccountsEnv), ",") {
		a = strings.TrimSpace(a)
		if strings.Count(a, ":") == 3 && strings.HasPrefix(a, "system:serviceaccount:") && !slices.Contains(accounts, a) {
			accounts = append(accounts, a)
		}
	}
	return strings.Join(accounts, ",")
}

// webAPIStartAllowance is how long a replacement management API pod is given
// to be scheduled, pull nothing new, and report ready.
const webAPIStartAllowance = 2 * time.Minute

// webAPIRollBudget is how long a roll of the management API can take at the
// worst, for the steps that wait for one to size their deadlines by.
//
// The Deployment replaces one replica at a time with no surge, and its pods
// may not share a host. On a cluster with as many eligible hosts as replicas
// the replacement has nowhere to go until the pod it replaces is gone, and
// that pod is given its whole grace period to finish the operations it
// started. So each replica costs the grace period and a start.
func webAPIRollBudget(replicas int32) time.Duration {
	grace := time.Duration(webAPIDrainSeconds+webAPIConnectionDrainSeconds+
		webAPIOperationWaitSeconds+webAPIShutdownSeconds) * time.Second
	return time.Duration(replicas) * (grace + webAPIStartAllowance)
}
