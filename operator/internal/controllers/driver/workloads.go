// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The two plugins: a node DaemonSet on every schedulable worker, and a
// controller StatefulSet that provisions.
//
// The controller runs one or more replicas, of which one acts (issue #1136):
// every sidecar and the plugin's own background work elect a leader through a
// Lease, the replicas are spread across nodes, and a disruption budget lets a
// drain take one at a time. A pod on a node that died is not replaced until
// somebody deletes it or taints the node out of service, but a standby on
// another node takes the Leases over once they expire, so provisioning goes
// on without it.
//
// Both pod specs reproduce what the chart renders, because adoption reconciles
// toward the state that is running and a field invented here is a rolling
// restart of every node plugin in the cluster on the reconcile that adopts.
// csi-link is the deliberate exception: it is always on, so adopting a
// deployment that lacks it adds it, once.
//
// Specified by operator/docs/designs/crd-redesign/design-simplyblockdriver.md
// §4.1.

package driver

import (
	"fmt"
	"slices"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/simplyblock/atlas/nqn"
	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	// socketDir is where both plugins put their Unix socket. The node plugin's
	// is a hostPath the kubelet also opens; the controller plugin's is an
	// in-memory emptyDir shared only with its sidecars.
	socketDir = "/csi"

	// nodeSocketPath and controllerSocketPath differ, and the sidecars are
	// addressed to the controller's.
	nodeSocketPath       = "unix:///csi/csi.sock"
	controllerSocketPath = "unix:///csi/csi-provisioner.sock"

	// kubeletPluginsDir is where the kubelet looks for a driver's socket. The
	// registration path under it is per driver name, which is what makes two
	// drivers on one worker contend below the level any object name reaches.
	kubeletPluginsDir = "/var/lib/kubelet/plugins"

	verbosity = "--v=5"

	// stackRecordsHostDir and stackRecordsMountDir back the per-volume stack
	// records design-node-volume-stack.md §6 specifies: written before the
	// first side effect, so a plugin restart mid-bring-up finds what the
	// previous process built. Every volume kind has one, not only the ones
	// carrying client-side compression.
	stackRecordsHostDir  = "/var/lib/simplyblock/stacks"
	stackRecordsMountDir = "/var/run/simplyblock/stacks"
)

// nodeRegistrationPath is the socket the kubelet is told to open, which is under
// a directory named for the driver rather than for the deployment.
func nodeRegistrationPath(driver string) string {
	return kubeletPluginsDir + "/" + driver + "/csi.sock"
}

// nodePluginHostDir is the same directory, as the node plugin mounts it.
func nodePluginHostDir(driver string) string {
	return kubeletPluginsDir + "/" + driver
}

func nodeDaemonSet(d *simplyblockv1alpha2.SimplyblockDriver, image string) *appsv1.DaemonSet {
	n := names(d)
	s := sidecars(d)
	driver := n.csiDriver
	labels := map[string]string{"app": n.nodeDaemonSet}

	volumes := nodeVolumes(n, driver)
	if v := tlsVolume(d, n.nodeClientSecret); v != nil {
		volumes = append(volumes, *v)
	}
	volumes = append(volumes, linkVolumes()...)

	var initContainers []corev1.Container
	if nvmeTCPModuleInstall(d) {
		initContainers = append(initContainers, nvmeTCPModuleContainer(image, pullPolicy(d)))
		volumes = append(volumes, hostRootVolume())
	}

	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: n.nodeDaemonSet, Namespace: d.Namespace},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: map[string]string{utils.AnnotationLogCollector: "true"},
				},
				Spec: corev1.PodSpec{
					ServiceAccountName: n.nodeServiceAccount,
					NodeSelector:       d.Spec.NodeSelector,
					Tolerations:        d.Spec.Tolerations,
					// An NVMe connect opens its sockets in the caller's network
					// namespace, but a reconnect runs from a kernel thread in the
					// host's, so a pod that connects is moved to the host on the
					// first reset. The plugin also reads the host's interfaces.
					HostNetwork:    true,
					DNSPolicy:      corev1.DNSClusterFirstWithHostNet,
					InitContainers: initContainers,
					Containers: []corev1.Container{
						nodeRegistrarContainer(d, s, driver),
						nodePluginContainer(d, image),
					},
					Volumes: volumes,
				},
			},
		},
	}
}

func nodeRegistrarContainer(
	d *simplyblockv1alpha2.SimplyblockDriver, s resolvedSidecars, driver string,
) corev1.Container {
	return corev1.Container{
		Name:            "csi-registrar",
		Image:           s.nodeDriverRegistrar,
		ImagePullPolicy: pullPolicy(d),
		SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
		Args: []string{
			verbosity,
			"--csi-address=" + nodeSocketPath,
			"--kubelet-registration-path=" + nodeRegistrationPath(driver),
			"--health-port=9809",
		},
		Ports: []corev1.ContainerPort{{ContainerPort: 9809, Name: "healthz"}},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: named("healthz")},
			},
			InitialDelaySeconds: 20,
			TimeoutSeconds:      10,
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "socket-dir", MountPath: socketDir},
			{Name: "registration-dir", MountPath: "/registration"},
		},
	}
}

func nodePluginContainer(d *simplyblockv1alpha2.SimplyblockDriver, image string) corev1.Container {
	bidirectional := corev1.MountPropagationBidirectional

	return corev1.Container{
		Name:            "csi-node",
		Image:           image,
		ImagePullPolicy: pullPolicy(d),
		SecurityContext: &corev1.SecurityContext{
			Privileged:               ptr.To(true),
			AllowPrivilegeEscalation: ptr.To(true),
			Capabilities:             &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN", "SYS_MODULE"}},
		},
		Args: append([]string{
			verbosity,
			"--endpoint=" + nodeSocketPath,
			"--nodeid=$(NODE_ID)",
			"--node",
		}, slices.Concat(linkArgs(d), attachedVolumeLimitArgs(d))...),
		Env: slices.Concat([]corev1.EnvVar{
			fieldRefEnv("NODE_ID", "spec.nodeName"),
			{Name: "GUARDIAN_MIN_BROKEN_FOR", Value: "30s"},
		}, linkEnv(), serviceAccountAuthEnv(d), tlsEnv(d), dmIndirectionEnv(d)),
		Lifecycle: &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{Command: []string{"/bin/sh", "-c", nodePostStartScript}},
		}},
		Resources: d.Spec.NodeResources,
		VolumeMounts: append([]corev1.VolumeMount{
			{Name: "socket-dir", MountPath: socketDir},
			{Name: "plugin-dir", MountPath: kubeletPluginsDir, MountPropagation: &bidirectional},
			{Name: "pod-dir", MountPath: "/var/lib/kubelet/pods", MountPropagation: &bidirectional},
			{Name: "nvme-hostid-dir", MountPath: "/var/lib/nvme", MountPropagation: &bidirectional},
			{Name: "host-dev", MountPath: "/dev"},
			{Name: "host-sys", MountPath: "/sys"},
			{Name: "csi-nodeserver-config", MountPath: "/etc/spdkcsi-nodeserver-config/", ReadOnly: true},
			{Name: "csi-config", MountPath: "/etc/spdkcsi-config/", ReadOnly: true},
			{Name: "csi-secret", MountPath: "/etc/spdkcsi-secret/", ReadOnly: true},
			{Name: "host-modules", MountPath: "/lib/modules", ReadOnly: true},
			{Name: "guardian-state", MountPath: "/var/run/simplyblock/guardian"},
			{Name: "stack-records", MountPath: stackRecordsMountDir},
		}, slices.Concat(tlsVolumeMount(d), linkVolumeMounts())...),
	}
}

// nodePostStartScript loads the NVMe-oF transports and gives the host a stable
// NVMe host identity. The hostid is generated once and kept on the host, because
// a host that comes back with a new NQN is a host the control plane does not
// recognize as the one holding its connections.
//
// The vdo-capable probe used to ride this hook and no longer does. A hook's
// output goes nowhere a reader can reach it, so a probe that ran and answered
// no left no trace of having run: the node plugin does it instead, in the same
// privileged container, where what it finds lands in the pod's log
// (csi-driver/internal/csi/node/capability.go).
//
// The NQN it writes is the one the node plugin reads back with nqn.DefaultHost,
// so the paths and the format come from that package.
var nodePostStartScript = `modprobe nvme-tcp || echo failed to modprobe nvme-tcp && ` +
	`modprobe nvme-rdma || echo failed to modprobe nvme-rdma && ` +
	`if [ ! -f ` + nqn.PersistedHostIDFile + ` ]; then uuidgen > ` + nqn.PersistedHostIDFile + `; fi && ` +
	`cp ` + nqn.PersistedHostIDFile + ` /etc/nvme/hostid && ` +
	`echo "` + nqn.NVMeHost("$(cat /etc/nvme/hostid)") + `" > ` + nqn.DefaultHostNQNFile

func nodeVolumes(n objectNames, driver string) []corev1.Volume {
	dirOrCreate := corev1.HostPathDirectoryOrCreate
	dir := corev1.HostPathDirectory

	return []corev1.Volume{
		hostPathVolume("socket-dir", nodePluginHostDir(driver), &dirOrCreate),
		hostPathVolume("registration-dir", kubeletPluginsDir+"_registry/", &dir),
		hostPathVolume("plugin-dir", kubeletPluginsDir, &dir),
		hostPathVolume("pod-dir", "/var/lib/kubelet/pods", &dir),
		hostPathVolume("nvme-hostid-dir", "/var/lib/nvme", &dirOrCreate),
		hostPathVolume("host-dev", "/dev", nil),
		hostPathVolume("host-sys", "/sys", nil),
		hostPathVolume("host-modules", "/lib/modules", nil),
		hostPathVolume("guardian-state", "/var/lib/simplyblock/guardian", &dirOrCreate),
		// What each volume's node-side stack was built from. It is a host path
		// because a plugin restart is an ordinary event, and the record is the
		// only thing that tells the restarted process what the previous one
		// built.
		hostPathVolume("stack-records", stackRecordsHostDir, &dirOrCreate),
		configMapVolume("csi-nodeserver-config", n.nodeServerConfigMap, true),
		configMapVolume("csi-config", n.configMap, false),
		credentialsVolume(n.secretV2),
	}
}

// controllerLabels select the controller's pods: the StatefulSet's selector,
// the anti-affinity, and the disruption budget. They are the chart's, and a
// StatefulSet's selector cannot change after it is created.
func controllerLabels() map[string]string {
	return map[string]string{"app": utils.CSIControllerAppLabel}
}

// leaderElectionArgs make a sidecar, or the plugin, act only while it holds
// its Lease. The lease timings are the sidecars' defaults, which bound a
// takeover at about 15 to 40 seconds.
func leaderElectionArgs() []string {
	return []string{"--leader-election=true", "--leader-election-namespace=$(POD_NAMESPACE)"}
}

// leaderElectionEnv is what $(POD_NAMESPACE) expands from. The kubelet
// expands a variable in args only from the container's own environment, so
// every electing container carries it.
func leaderElectionEnv() []corev1.EnvVar {
	return []corev1.EnvVar{fieldRefEnv("POD_NAMESPACE", "metadata.namespace")}
}

func controllerStatefulSet(d *simplyblockv1alpha2.SimplyblockDriver, image string) *appsv1.StatefulSet {
	n := names(d)
	s := sidecars(d)
	labels := controllerLabels()

	sidecarMount := []corev1.VolumeMount{{Name: "socket-dir", MountPath: socketDir}}
	containers := []corev1.Container{
		controllerSidecar(d, "csi-provisioner", s.provisioner, sidecarMount, []string{
			verbosity,
			"--csi-address=" + controllerSocketPath,
			"--timeout=180s",
			"--kube-api-qps=50",
			"--kube-api-burst=100",
			"--worker-threads=1",
			"--retry-interval-start=2s",
			"--extra-create-metadata=true",
			"--feature-gates=Topology=true",
		}),
		controllerSidecar(d, "csi-snapshotter", s.snapshotter, sidecarMount, []string{
			"--csi-address=" + controllerSocketPath,
			verbosity,
			"--timeout=150s",
			// Names the VolumeSnapshotContent in CreateSnapshot, which a striped
			// snapshot is sealed on so a retry answers it (striped_seal.go).
			"--extra-create-metadata=true",
			// VolumeGroupSnapshot support (design-consistency-groups.md §9,
			// P0-4): the sidecar calls the driver's GroupController for a
			// VolumeGroupSnapshot only behind this gate.
			"--feature-gates=CSIVolumeGroupSnapshot=true",
		}),
		controllerSidecar(d, "csi-attacher", s.attacher, sidecarMount, []string{
			verbosity,
			"--csi-address=" + controllerSocketPath,
		}),
		controllerSidecar(d, "csi-resizer", s.resizer, sidecarMount, []string{
			verbosity,
			"--csi-address=" + controllerSocketPath,
		}),
		controllerSidecar(d, "csi-health-monitor", s.healthMonitor, sidecarMount, []string{
			verbosity,
			"--csi-address=" + controllerSocketPath,
		}),
		controllerPluginContainer(d, image),
	}
	// Last, so the positional tweak below stays pointed at the snapshotter.
	// Present only when the deployment asks for it: the
	// sidecar publishes a CSIAddonsNode and restarts in a loop on a cluster that
	// serves no csiaddons.openshift.io CRDs.
	if csiAddonsEnabled(d) {
		containers = append(containers, csiAddonsSidecarContainer(d, s.csiAddons, sidecarMount))
	}
	if snapshotMetadataEnabled(d) {
		containers = append(containers, snapshotMetadataSidecar(d, s.snapshotMetadata))
	}
	// The snapshotter runs privileged in the chart, which is a property of the
	// container rather than of the loop above.
	containers[1].SecurityContext = &corev1.SecurityContext{Privileged: ptr.To(true)}

	volumes := []corev1.Volume{
		{
			Name: "socket-dir",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory},
			},
		},
		configMapVolume("csi-config", n.configMap, false),
		credentialsVolume(n.secretV2),
	}
	if v := tlsVolume(d, n.controllerClientSecret); v != nil {
		volumes = append(volumes, *v)
	}
	volumes = append(volumes, linkVolumes()...)
	if snapshotMetadataEnabled(d) {
		volumes = append(volumes, snapshotMetadataVolume(d))
	}

	// serviceName and the default podManagementPolicy are what earlier
	// releases applied, and a StatefulSet refuses a change to either. The
	// default rolling update replaces one pod at a time and starts no extra
	// one, which the required anti-affinity needs.
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: n.controllerStatefulSet, Namespace: d.Namespace},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: n.controllerStatefulSet,
			Replicas:    d.Spec.ControllerReplicas,
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: map[string]string{utils.AnnotationLogCollector: "true"},
				},
				Spec: corev1.PodSpec{
					ServiceAccountName: n.controllerServiceAccount,
					NodeSelector:       d.Spec.ControllerNodeSelector,
					Tolerations:        d.Spec.ControllerTolerations,
					Affinity:           controllerAntiAffinity(),
					Containers:         containers,
					Volumes:            volumes,
				},
			},
		},
	}
}

// controllerAntiAffinity puts each replica on its own node. It is required
// rather than preferred: two replicas on one node are one node failure from
// none, which is the outage the replicas are there to prevent.
func controllerAntiAffinity() *corev1.Affinity {
	return &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: controllerLabels()},
			TopologyKey:   corev1.LabelHostname,
		}},
	}}
}

// controllerPodDisruptionBudget lets a drain evict one controller replica at a
// time, so a standby is serving while the evicted one is rescheduled. With one
// replica it allows that replica's eviction, as for a pod with no budget.
func controllerPodDisruptionBudget(d *simplyblockv1alpha2.SimplyblockDriver) *policyv1.PodDisruptionBudget {
	maxUnavailable := intstr.FromInt32(1)
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: names(d).controllerStatefulSet, Namespace: d.Namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: &maxUnavailable,
			Selector:       &metav1.LabelSelector{MatchLabels: controllerLabels()},
		},
	}
}

// controllerSidecar is one of the CSI sidecars. Each elects its own leader, so
// of several replicas one acts on each kind of object.
func controllerSidecar(
	d *simplyblockv1alpha2.SimplyblockDriver, name, image string,
	mounts []corev1.VolumeMount, args []string,
) corev1.Container {
	c := corev1.Container{
		Name:            name,
		Image:           image,
		ImagePullPolicy: pullPolicy(d),
		Args:            slices.Concat(args, leaderElectionArgs()),
		Env:             leaderElectionEnv(),
		VolumeMounts:    mounts,
		Resources:       d.Spec.ControllerResources,
	}
	for _, m := range utils.CSISidecarMetricsPorts {
		if m.Container == name {
			c.Args = append(c.Args, fmt.Sprintf("--http-endpoint=:%d", m.Port))
			c.Ports = []corev1.ContainerPort{{ContainerPort: m.Port, Name: m.PortName, Protocol: corev1.ProtocolTCP}}
		}
	}
	return c
}

// csiAddonsControllerPort is where this sidecar's own gRPC server listens for
// the kubernetes-csi-addons controller-manager (design
// design-csi-addons-replication.md §4.1). The manager never hardcodes it: it
// reads the endpoint the sidecar published on its own CSIAddonsNode, so this
// number only has to be free and to agree with the container port below it.
const csiAddonsControllerPort int32 = 9070

// csiAddonsSidecarContainer runs the kubernetes-csi-addons sidecar (upstream
// quay.io/csiaddons/k8s-sidecar), which is a separate binary from the
// controller-manager P0-5 already vendored: it connects to this pod's own CSI
// socket to probe the csi-addons Identity/Replication services this driver
// now serves alongside its CSI ones (driver.go), publishes a CSIAddonsNode
// naming this pod so the manager can find it, and leader-elects across
// replicas of this StatefulSet before serving controller requests.
//
// The endpoint the sidecar advertises MUST be the pod://<pod>.<namespace>
// form, never a bare ip:port: the controller-manager's own resolveEndpoint
// (internal/controller/csiaddons/csiaddonsnode_controller.go, v0.15.0)
// hard-requires url.Parse's Scheme to equal "pod" and rejects everything
// else with "endpoint scheme %q not supported" -- confirmed against a live
// cluster, where passing --controller-ip produced the OTHER branch of the
// sidecar's own BuildEndpointURL (a bare <ip>:<port> with no scheme at all)
// and the controller-manager failed every connection attempt with "first
// path segment in URL cannot contain colon" until it gave up and deleted
// the CSIAddonsNode. Omitting --controller-ip is the fix, not a missing
// feature: the manager resolves the pod's CURRENT IP itself via a live API
// read at connection time (see resolveEndpoint), which is more robust than
// baking a static IP into the object anyway -- it survives the pod
// restarting with a new IP without anyone having to update anything.
func csiAddonsSidecarContainer(
	d *simplyblockv1alpha2.SimplyblockDriver, image string, mounts []corev1.VolumeMount,
) corev1.Container {
	return corev1.Container{
		Name:            "csi-addons",
		Image:           image,
		ImagePullPolicy: pullPolicy(d),
		Args: []string{
			verbosity,
			"--csi-addons-address=" + controllerSocketPath,
			"--node-id=$(NODE_ID)",
			"--controller-port=" + strconv.Itoa(int(csiAddonsControllerPort)),
			"--pod=$(POD_NAME)",
			"--namespace=$(POD_NAMESPACE)",
			"--pod-uid=$(POD_UID)",
			"--leader-election-namespace=$(POD_NAMESPACE)",
		},
		Env: []corev1.EnvVar{
			// Required, not cosmetic: csiaddonsnode.Manager.Node ("the
			// hostname of the system where the sidecar is running") rejects
			// an empty value with "invalid configuration: missing node"
			// before it ever creates the CSIAddonsNode object.
			fieldRefEnv("NODE_ID", "spec.nodeName"),
			fieldRefEnv("POD_NAME", "metadata.name"),
			fieldRefEnv("POD_NAMESPACE", "metadata.namespace"),
			fieldRefEnv("POD_UID", "metadata.uid"),
		},
		Ports: []corev1.ContainerPort{
			{ContainerPort: csiAddonsControllerPort, Name: "csi-addons", Protocol: corev1.ProtocolTCP},
		},
		Resources:    d.Spec.ControllerResources,
		VolumeMounts: mounts,
	}
}

func controllerPluginContainer(d *simplyblockv1alpha2.SimplyblockDriver, image string) corev1.Container {
	return corev1.Container{
		Name:            "csi-controller",
		Image:           image,
		ImagePullPolicy: pullPolicy(d),
		Args: append([]string{
			verbosity,
			"--endpoint=" + controllerSocketPath,
			"--nodeid=$(NODE_ID)",
			"--controller",
		}, slices.Concat(leaderElectionArgs(), linkArgs(d))...),
		Env: slices.Concat([]corev1.EnvVar{
			fieldRefEnv("NODE_ID", "spec.nodeName"),
		}, leaderElectionEnv(), linkEnv(), serviceAccountAuthEnv(d), tlsEnv(d)),
		Resources: d.Spec.ControllerResources,
		VolumeMounts: append([]corev1.VolumeMount{
			{Name: "socket-dir", MountPath: socketDir},
			{Name: "csi-config", MountPath: "/etc/spdkcsi-config/", ReadOnly: true},
			{Name: "csi-secret", MountPath: "/etc/spdkcsi-secret/", ReadOnly: true},
		}, slices.Concat(tlsVolumeMount(d), linkVolumeMounts())...),
	}
}

// serviceAccountAuthEnv points the plugin at its projected service-account
// token. The token is mounted by the kubelet at a fixed path in every pod, so
// enabling this adds an environment variable and no volume.
func serviceAccountAuthEnv(d *simplyblockv1alpha2.SimplyblockDriver) []corev1.EnvVar {
	if d.Spec.EnableServiceAccountAuth == nil || !*d.Spec.EnableServiceAccountAuth {
		return nil
	}
	return []corev1.EnvVar{{
		Name:  "SPDKCSI_API_TOKEN_PATH",
		Value: "/var/run/secrets/kubernetes.io/serviceaccount/token",
	}}
}

// attachedVolumeLimitArgs hands the node plugin the number of volumes its
// worker may have attached, which it reports to the scheduler. No limit renders
// no flag, so a driver that sets none keeps the node plugin's template as it was.
func attachedVolumeLimitArgs(d *simplyblockv1alpha2.SimplyblockDriver) []string {
	if d.Spec.MaxAttachedVolumesPerWorker <= 0 {
		return nil
	}
	return []string{"--max-attached-volumes-per-worker=" + strconv.Itoa(int(d.Spec.MaxAttachedVolumesPerWorker))}
}

// dmIndirectionEnv turns the node plugin's device-mapper indirection off. The
// plugin has it on by default, so a driver that leaves it on renders nothing,
// and an operator upgrade does not change the node plugin's template.
func dmIndirectionEnv(d *simplyblockv1alpha2.SimplyblockDriver) []corev1.EnvVar {
	if !d.Spec.DisableDeviceMapperIndirection {
		return nil
	}
	return []corev1.EnvVar{{Name: "SPDKCSI_DM_INDIRECTION", Value: "false"}}
}

// pullPolicy applies the CRD's default, so that an object written before
// admission defaulted the field does not produce an empty policy the API server
// then fills in differently from the spec a reader sees.
func pullPolicy(d *simplyblockv1alpha2.SimplyblockDriver) corev1.PullPolicy {
	if d.Spec.ImagePullPolicy != "" {
		return d.Spec.ImagePullPolicy
	}
	return corev1.PullAlways
}
