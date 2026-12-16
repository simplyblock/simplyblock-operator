// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The objects of the control plane's local storage driver,
// controlplane-storage.csi.simplyblock.io: its namespace, RBAC, CSIDriver,
// DaemonSet, StorageClass, and the admission policy that reserves the class
// (design-controlplane-storage.md §6.1 to §6.5 and §7). The builders here are
// pure, and the install steps of the ControlPlane's machine apply them.

package controlplane

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/csisidecars"
	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
)

const (
	// LocalStorageNamespace is where the plugin runs. It never shares a
	// namespace with a pod using its volumes, because deleting that namespace
	// would remove the plugin before the volumes are unmounted (§6.1).
	LocalStorageNamespace = "simplyblock-controlplane-storage"
	// LocalStorageDriverName is the CSI driver's name.
	LocalStorageDriverName = "controlplane-storage.csi.simplyblock.io"
	// LocalStorageClassName is the class the control plane's claims name.
	LocalStorageClassName = "simplyblock-controlplane-storage"

	// localStorageName names the DaemonSet, its ServiceAccount, and its
	// namespaced RBAC.
	localStorageName = "controlplane-storage"
	// localStorageClusterName names the cluster-scoped RBAC and the policy,
	// which share a namespace of names with everything else on the cluster.
	localStorageClusterName = "simplyblock-controlplane-storage"
	// localStorageSCCBinding binds the plugin to the privileged SCC (§7.2).
	localStorageSCCBinding = "controlplane-storage-scc-privileged"

	localStoragePluginContainer = "controlplane-storage"
	localStorageRoot            = "/var/lib/simplyblock/controlplane-storage"
	localStorageEntrypoint      = "/app/controlplane-storage"
	// csiDriverRepository is the image the plugin ships in, beside the
	// operator's in the same registry.
	csiDriverRepository = "spdkcsi"

	// hostEtcMount is where the plugin sees the host's /etc.
	hostEtcMount = "/host/etc"

	kubeletDir             = "/var/lib/kubelet"
	csiSocketDir           = "/csi"
	csiSocket              = "unix:///csi/csi.sock"
	csiSocketPath          = "/csi/csi.sock"
	defaultClassAnnotation = "storageclass.kubernetes.io/is-default-class"
)

// localStorageObjects is every object of the driver, in the order they are
// applied: the namespace first, then the operator's own grant to write the
// DaemonSet, the RBAC before the workload that runs under it, and the policy before the class it reserves, so a claim naming the class
// is never admitted unreserved.
func localStorageObjects(
	cp *simplyblockv1alpha2.ControlPlane, openShift bool, volumeNodes []string, operator rbacv1.Subject,
) ([]client.Object, error) {
	ds, err := localStorageDaemonSet(cp, volumeNodes)
	if err != nil {
		return nil, err
	}
	objects := []client.Object{
		localStorageNamespace(openShift),
		localStorageInstallerRole(),
		localStorageInstallerBinding(operator),
		localStorageServiceAccount(),
		localStorageClusterRole(),
		localStorageClusterRoleBinding(),
		localStorageRole(),
		localStorageRoleBinding(),
	}
	if openShift {
		objects = append(objects, localStorageSCCRoleBinding())
	}
	return append(objects,
		localStorageCSIDriver(),
		localStoragePolicy(),
		localStoragePolicyBinding(cp.Namespace),
		ds,
		localStorageClass(),
	), nil
}

// localStorageNamespace admits the privileged plugin. On OpenShift the label
// synchronization is turned off, which would otherwise replace the enforcement
// level with the one the namespace's SCCs imply.
func localStorageNamespace(openShift bool) *corev1.Namespace {
	labels := map[string]string{
		"pod-security.kubernetes.io/enforce": "privileged",
		"pod-security.kubernetes.io/audit":   "privileged",
		"pod-security.kubernetes.io/warn":    "privileged",
	}
	if openShift {
		labels["security.openshift.io/scc.podSecurityLabelSync"] = "false"
	}
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: LocalStorageNamespace, Labels: labels}}
}

// localStorageInstaller names the Role that lets the operator write the
// plugin's DaemonSet.
const localStorageInstaller = "controlplane-storage-installer"

// localStorageInstallerRole lets the operator write the plugin's DaemonSet. Its
// own DaemonSet writes are confined to its namespace (#204), and the plugin
// runs outside it (§6.1), so the operator grants itself exactly this DaemonSet
// in exactly this namespace, which its escalate and bind permissions on roles
// allow. Create takes no resource name, so it is its own rule.
func localStorageInstallerRole() *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageInstaller, Namespace: LocalStorageNamespace},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"apps"}, Resources: []string{"daemonsets"},
			ResourceNames: []string{localStorageName}, Verbs: []string{"update", "patch", "delete"},
		}, {
			APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, Verbs: []string{"create"},
		}},
	}
}

// localStorageInstallerBinding binds the installer Role to the operator's own
// account, as a SelfSubjectReview names it.
func localStorageInstallerBinding(operator rbacv1.Subject) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageInstaller, Namespace: LocalStorageNamespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: localStorageInstaller},
		Subjects:   []rbacv1.Subject{operator},
	}
}

func localStorageServiceAccount() *corev1.ServiceAccount {
	return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: LocalStorageNamespace}}
}

// localStorageClusterRole is what a distributed external-provisioner reads and
// writes cluster-wide (§7.3).
func localStorageClusterRole() *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageClusterName},
		Rules: []rbacv1.PolicyRule{
			// A claim is updated to send it back to the scheduler after its
			// node refused it for capacity.
			{APIGroups: []string{""}, Resources: []string{"persistentvolumeclaims"},
				Verbs: []string{"get", "list", "watch", "update"}},
			{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{"storage.k8s.io"}, Resources: []string{"storageclasses", "csinodes"},
				Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{""}, Resources: []string{"persistentvolumes"},
				Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
			{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"create", "patch"}},
		},
	}
}

func localStorageClusterRoleBinding() *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageClusterName},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: localStorageClusterName},
		Subjects:   []rbacv1.Subject{localStorageSubject()},
	}
}

// localStorageRole is the capacity tracking's: the CSIStorageCapacity objects
// in the plugin's namespace, and the pod and DaemonSet the provisioner names as
// their owner.
func localStorageRole() *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: LocalStorageNamespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"storage.k8s.io"}, Resources: []string{"csistoragecapacities"},
				Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}},
			{APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, Verbs: []string{"get"}},
		},
	}
}

func localStorageRoleBinding() *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: LocalStorageNamespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: localStorageName},
		Subjects:   []rbacv1.Subject{localStorageSubject()},
	}
}

// localStorageSCCRoleBinding lets the plugin use OpenShift's privileged SCC.
func localStorageSCCRoleBinding() *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageSCCBinding, Namespace: LocalStorageNamespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:openshift:scc:privileged",
		},
		Subjects: []rbacv1.Subject{localStorageSubject()},
	}
}

func localStorageSubject() rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: localStorageName, Namespace: LocalStorageNamespace}
}

// localStorageCSIDriver is §6.3's. SELinux mounts are off because a directory
// volume is a bind mount, which takes no context= option.
func localStorageCSIDriver() *storagev1.CSIDriver {
	return &storagev1.CSIDriver{
		ObjectMeta: metav1.ObjectMeta{Name: LocalStorageDriverName},
		Spec: storagev1.CSIDriverSpec{
			AttachRequired:       ptr.To(false),
			PodInfoOnMount:       ptr.To(false),
			StorageCapacity:      ptr.To(true),
			FSGroupPolicy:        ptr.To(storagev1.FileFSGroupPolicy),
			SELinuxMount:         ptr.To(false),
			VolumeLifecycleModes: []storagev1.VolumeLifecycleMode{storagev1.VolumeLifecyclePersistent},
		},
	}
}

// localStorageClass binds a claim only once its pod is scheduled, since a
// volume lives on one node, and is never the cluster's default.
func localStorageClass() *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: LocalStorageClassName},
		Provisioner:          LocalStorageDriverName,
		VolumeBindingMode:    ptr.To(storagev1.VolumeBindingWaitForFirstConsumer),
		ReclaimPolicy:        ptr.To(corev1.PersistentVolumeReclaimDelete),
		AllowVolumeExpansion: ptr.To(false),
		Parameters:           map[string]string{"csi.storage.k8s.io/fstype": "ext4"},
	}
}

// unmarkLocalStorageClassDefault removes the default-class annotation from the
// class when something else set it. A server-side apply leaves an annotation
// another manager owns in place, so the removal is a patch of its own.
func unmarkLocalStorageClassDefault(ctx context.Context, c client.Client) error {
	var sc storagev1.StorageClass
	err := c.Get(ctx, client.ObjectKey{Name: LocalStorageClassName}, &sc)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the StorageClass %s: %w", LocalStorageClassName, err)
	}
	if _, ok := sc.Annotations[defaultClassAnnotation]; !ok {
		return nil
	}
	base := sc.DeepCopy()
	delete(sc.Annotations, defaultClassAnnotation)
	if err := c.Patch(ctx, &sc, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("remove the default mark from the StorageClass %s: %w", LocalStorageClassName, err)
	}
	return nil
}

// localStoragePolicy refuses a new claim naming the class. Its binding exempts
// the control plane's namespace, so the claim is rejected where it is created
// rather than left Pending until the driver refuses it (§6.5).
func localStoragePolicy() *admissionregistrationv1.ValidatingAdmissionPolicy {
	return &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageClusterName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups: []string{""}, APIVersions: []string{"v1"},
							Resources: []string{"persistentvolumeclaims"},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "!has(object.spec.storageClassName) || object.spec.storageClassName != '" +
					LocalStorageClassName + "'",
				Message: "the StorageClass " + LocalStorageClassName +
					" holds the simplyblock control plane's volumes and is reserved for its namespace",
			}},
		},
	}
}

func localStoragePolicyBinding(controlPlaneNamespace string) *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageClusterName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        localStorageClusterName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			MatchResources: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn,
					Values: []string{controlPlaneNamespace},
				}}},
			},
		},
	}
}

// localStorageDaemonSet runs the plugin on every node a claim of the class can
// be scheduled to, and on every node still holding one of its volumes (§6.2).
func localStorageDaemonSet(cp *simplyblockv1alpha2.ControlPlane, volumeNodes []string) (*appsv1.DaemonSet, error) {
	plugin, err := ownimage.SiblingOfOperator(csiDriverRepository)
	if err != nil {
		return nil, fmt.Errorf("choose the control plane's storage driver image: %w", err)
	}
	labels := map[string]string{"app.kubernetes.io/name": localStorageName}
	spec := corev1.PodSpec{
		ServiceAccountName: localStorageName,
		PriorityClassName:  "system-node-critical",
		Affinity:           localStorageAffinity(cp, volumeNodes),
		Tolerations:        localStorageTolerations(cp),
		Containers: []corev1.Container{
			localStoragePlugin(cp, image(plugin)),
			localStorageProvisioner(),
			localStorageRegistrar(),
		},
		Volumes: []corev1.Volume{
			hostPathVolume("socket-dir", kubeletDir+"/plugins/"+LocalStorageDriverName, corev1.HostPathDirectoryOrCreate),
			hostPathVolume("registration-dir", kubeletDir+"/plugins_registry", corev1.HostPathDirectory),
			hostPathVolume("pods-dir", kubeletDir+"/pods", corev1.HostPathDirectory),
			hostPathVolume("plugins-dir", kubeletDir+"/plugins", corev1.HostPathDirectory),
			hostPathVolume("dev", "/dev", corev1.HostPathDirectory),
			hostPathVolume("modules", "/lib/modules", ""),
			// The host's modprobe configuration, read below its /etc, which every
			// node has. /etc/modprobe.d itself may be missing, and Talos mounts /etc
			// read-only, so a typeless mount of it could not be created there.
			hostPathVolume("host-etc", "/etc", corev1.HostPathDirectory),
			hostPathVolume("root", localStorageRoot, corev1.HostPathDirectoryOrCreate),
		},
	}
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: LocalStorageNamespace, Labels: labels},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
				Type: appsv1.RollingUpdateDaemonSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDaemonSet{
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
				},
			},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec},
		},
	}, nil
}

// localStoragePlugin is the privileged container. It mounts into other pods'
// volume directories, which needs Bidirectional propagation, and the kubelet
// allows that in a privileged container only (§7.1).
func localStoragePlugin(cp *simplyblockv1alpha2.ControlPlane, ref string) corev1.Container {
	reserve := cp.Spec.Source.Local.LocalStorage.ReservePercentOrDefault()
	bidirectional := ptr.To(corev1.MountPropagationBidirectional)
	return corev1.Container{
		Name:  localStoragePluginContainer,
		Image: ref,
		// The operator's tag is a moving one on a development build, so the
		// plugin is pulled the way the control plane's images are.
		ImagePullPolicy: pullPolicyOf(cp.Spec.Source.Local),
		Command:         []string{localStorageEntrypoint},
		Args: []string{
			"--endpoint=" + csiSocket,
			"--node-id=$(NODE_NAME)",
			"--root=" + localStorageRoot,
			"--allowed-namespace=" + cp.Namespace,
			"--reserve-percent=" + strconv.Itoa(int(reserve)),
		},
		Env:             []corev1.EnvVar{nodeNameEnv()},
		SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "socket-dir", MountPath: csiSocketDir},
			{Name: "pods-dir", MountPath: kubeletDir + "/pods", MountPropagation: bidirectional},
			{Name: "plugins-dir", MountPath: kubeletDir + "/plugins", MountPropagation: bidirectional},
			{Name: "dev", MountPath: "/dev"},
			{Name: "modules", MountPath: "/lib/modules", ReadOnly: true},
			{Name: "host-etc", MountPath: hostEtcMount, ReadOnly: true},
			{Name: "root", MountPath: localStorageRoot},
		},
	}
}

// localStorageProvisioner runs the provisioner on every node, for the claims
// scheduled to that node, publishing the node's capacity owned by the
// DaemonSet. The claim's namespace reaches CreateVolume as a parameter, which
// is what the driver's namespace check reads.
func localStorageProvisioner() corev1.Container {
	return corev1.Container{
		Name:  "csi-provisioner",
		Image: image(csisidecars.Provisioner),
		Args: []string{
			"--csi-address=" + csiSocketPath,
			"--node-deployment=true",
			"--enable-capacity=true",
			"--capacity-ownerref-level=1",
			"--extra-create-metadata=true",
			"--feature-gates=Topology=true",
			"--timeout=120s",
			"--v=2",
		},
		Env: []corev1.EnvVar{
			nodeNameEnv(),
			fieldEnv("NAMESPACE", "metadata.namespace"),
			fieldEnv("POD_NAME", "metadata.name"),
		},
		VolumeMounts: []corev1.VolumeMount{{Name: "socket-dir", MountPath: csiSocketDir}},
	}
}

func localStorageRegistrar() corev1.Container {
	return corev1.Container{
		Name:  "node-driver-registrar",
		Image: image(csisidecars.NodeDriverRegistrar),
		Args: []string{
			"--csi-address=" + csiSocketPath,
			"--kubelet-registration-path=" + kubeletDir + "/plugins/" + LocalStorageDriverName + "/csi.sock",
			"--v=2",
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "socket-dir", MountPath: csiSocketDir},
			{Name: "registration-dir", MountPath: "/registration"},
		},
	}
}

// localStorageAffinity is the union of the FoundationDB processes' placement
// and the control plane's own, plus the nodes holding a volume of the driver.
// Either placement being unconstrained means every node, and then there is no
// affinity at all.
func localStorageAffinity(cp *simplyblockv1alpha2.ControlPlane, volumeNodes []string) *corev1.Affinity {
	controlPlane, fdb := cp.Spec.Source.Local.NodeSelector, foundationDBNodeSelector(cp)
	if len(controlPlane) == 0 || len(fdb) == 0 {
		return nil
	}
	terms := []corev1.NodeSelectorTerm{selectorTerm(controlPlane)}
	if !maps.Equal(controlPlane, fdb) {
		terms = append(terms, selectorTerm(fdb))
	}
	if len(volumeNodes) > 0 {
		names := slices.Compact(slices.Sorted(slices.Values(volumeNodes)))
		terms = append(terms, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{
			Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: names,
		}}})
	}
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
	}}
}

// selectorTerm is a node selector as one term: every label required.
func selectorTerm(selector map[string]string) corev1.NodeSelectorTerm {
	var term corev1.NodeSelectorTerm
	for _, key := range slices.Sorted(maps.Keys(selector)) {
		term.MatchExpressions = append(term.MatchExpressions, corev1.NodeSelectorRequirement{
			Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{selector[key]},
		})
	}
	return term
}

// localStorageTolerations is the union of both placements' tolerations, the
// control plane's first, each one once.
func localStorageTolerations(cp *simplyblockv1alpha2.ControlPlane) []corev1.Toleration {
	var out []corev1.Toleration
	for _, t := range slices.Concat(cp.Spec.Source.Local.Tolerations, foundationDBTolerations(cp)) {
		if !slices.ContainsFunc(out, func(o corev1.Toleration) bool { return o.MatchToleration(&t) }) {
			out = append(out, t)
		}
	}
	return out
}

func hostPathVolume(name, path string, kind corev1.HostPathType) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
		HostPath: &corev1.HostPathVolumeSource{Path: path, Type: ptr.To(kind)},
	}}
}

func nodeNameEnv() corev1.EnvVar { return fieldEnv("NODE_NAME", "spec.nodeName") }

func fieldEnv(name, path string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{
		FieldRef: &corev1.ObjectFieldSelector{FieldPath: path},
	}}
}
