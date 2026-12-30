// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The objects of the control plane's local storage driver,
// controlplane-storage.csi.simplyblock.io: its RBAC, CSIDriver, DaemonSet, StorageClass, and the admission policy that reserves the class
// (design-controlplane-storage.md §6.1 to §6.5 and §7). The builders here are
// pure, and the install steps of the ControlPlane's machine apply them.

package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	// LocalStorageDriverName is the CSI driver's name.
	LocalStorageDriverName = "controlplane-storage.csi.simplyblock.io"
	// LocalStorageClassName is the class the control plane's claims name.
	LocalStorageClassName = "simplyblock-controlplane-storage"

	// localStorageName names every object of the plugin: the DaemonSet, its
	// ServiceAccount, its RBAC, and the class's policy. The plugin runs in the
	// control plane's namespace (§6.1), beside the operator's other workloads.
	localStorageName = "simplyblock-controlplane-storage"
	// localStorageSCCBinding binds the plugin to the privileged SCC (§7.2).
	localStorageSCCBinding = "simplyblock-controlplane-storage-scc-privileged"

	// localStorageKEKSecret holds the key-encryption keys of encrypted
	// volumes (§6.10).
	localStorageKEKSecret = "simplyblock-controlplane-storage-kek"

	// localStorageRecoverySecret is where an administrator puts the private
	// recovery key during a recovery (design §5.9.4). The operator never
	// creates or reads it.
	localStorageRecoverySecret = "simplyblock-controlplane-storage-recovery"
	// localStorageKMIPCredentials is where the plugin finds the KMIP client
	// certificate, mounted from encryption.kmip.credentialsSecretRef.
	localStorageKMIPCredentials = "/etc/simplyblock/kmip"
	localStorageKMIPVolume      = "kmip-credentials"
	// defaultKMIPKeyName is kmip.keyName's default, for an object the API
	// server did not default.
	defaultKMIPKeyName = "simplyblock-controlplane-storage"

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
// applied: the RBAC before the workload that runs under it, and the policy
// before the class it reserves, so a claim naming the class is never admitted
// unreserved.
func localStorageObjects(
	cp *simplyblockv1alpha2.ControlPlane, openShift bool, volumeNodes []string,
) ([]client.Object, error) {
	ds, err := localStorageDaemonSet(cp, volumeNodes)
	if err != nil {
		return nil, err
	}
	objects := []client.Object{
		localStorageServiceAccount(cp.Namespace),
		localStorageClusterRole(),
		localStorageClusterRoleBinding(cp.Namespace),
		localStorageRole(cp.Namespace),
		localStorageRoleBinding(cp.Namespace),
	}
	if openShift {
		objects = append(objects, localStorageSCCRoleBinding(cp.Namespace))
	}
	return append(objects,
		localStorageCSIDriver(),
		localStoragePolicy(),
		localStoragePolicyBinding(cp.Namespace),
		ds,
		localStorageClass(),
	), nil
}

func localStorageServiceAccount(namespace string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: namespace}}
}

// localStorageClusterRole is what a distributed external-provisioner reads and
// writes cluster-wide (§7.3).
func localStorageClusterRole() *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName},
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

func localStorageClusterRoleBinding(namespace string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: localStorageName},
		Subjects:   []rbacv1.Subject{localStorageSubject(namespace)},
	}
}

// localStorageRole is the capacity tracking's: the CSIStorageCapacity objects
// in the control plane's namespace, and the pod and DaemonSet the provisioner names as
// their owner.
func localStorageRole(namespace string) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: namespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"storage.k8s.io"}, Resources: []string{"csistoragecapacities"},
				Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}},
			{APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, Verbs: []string{"get"}},
			// The key store reads the KEK Secret of §6.10, and a recovery the
			// private recovery key of §5.9.4. No other Secret.
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"},
				ResourceNames: []string{localStorageKEKSecret, localStorageRecoverySecret}},
		},
	}
}

func localStorageRoleBinding(namespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: localStorageName},
		Subjects:   []rbacv1.Subject{localStorageSubject(namespace)},
	}
}

// localStorageSCCRoleBinding lets the plugin use OpenShift's privileged SCC.
func localStorageSCCRoleBinding(namespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageSCCBinding, Namespace: namespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:openshift:scc:privileged",
		},
		Subjects: []rbacv1.Subject{localStorageSubject(namespace)},
	}
}

func localStorageSubject(namespace string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: localStorageName, Namespace: namespace}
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
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName},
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
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        localStorageName,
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
	spec.Volumes = append(spec.Volumes, localStorageKMIPVolumes(cp)...)
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: cp.Namespace, Labels: labels},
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
	plugin := corev1.Container{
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
			// Always set, so volumes encrypted before encryption was turned
			// off still stage (§4.6).
			"--kek-secret=" + localStorageKEKSecret,
			// Always set, so a lost KEK can be recovered whatever the field
			// says now (§5.9.4).
			"--recovery-secret=" + localStorageRecoverySecret,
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
	if ls := cp.Spec.Source.Local.LocalStorage; ls != nil && ls.Encryption != nil {
		plugin.Args = append(plugin.Args, "--key-store="+string(ls.Encryption.KeyStore))
		if key := ls.Encryption.RecoveryKey; key != "" {
			plugin.Args = append(plugin.Args, "--recovery-key="+key)
		}
		// Set while kmip is, whatever the key store of new volumes, so the
		// volumes the KMIP store wrapped still stage (§4.6).
		if kmip := ls.Encryption.KMIP; kmip != nil {
			keyName := kmip.KeyName
			if keyName == "" {
				keyName = defaultKMIPKeyName
			}
			plugin.Args = append(plugin.Args,
				"--kmip-endpoint="+kmip.Endpoint,
				"--kmip-key-name="+keyName,
				"--kmip-credentials="+localStorageKMIPCredentials,
			)
			if kmip.KeyExchange != "" {
				plugin.Args = append(plugin.Args, "--kmip-key-exchange="+string(kmip.KeyExchange))
			}
			plugin.VolumeMounts = append(plugin.VolumeMounts, corev1.VolumeMount{
				Name: localStorageKMIPVolume, MountPath: localStorageKMIPCredentials, ReadOnly: true,
			})
		}
	}
	return plugin
}

// localStorageKMIPVolumes is the KMIP client certificate's Secret, mounted
// while kmip is set. A missing Secret keeps the plugin's pods from starting
// (§6.10).
func localStorageKMIPVolumes(cp *simplyblockv1alpha2.ControlPlane) []corev1.Volume {
	ls := cp.Spec.Source.Local.LocalStorage
	if ls == nil || ls.Encryption == nil || ls.Encryption.KMIP == nil {
		return nil
	}
	return []corev1.Volume{{Name: localStorageKMIPVolume, VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{
			SecretName:  ls.Encryption.KMIP.CredentialsSecretRef.Name,
			DefaultMode: ptr.To[int32](0o400),
		},
	}}}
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
	// One term for each holder. A requirement on metadata.name takes exactly
	// one value, and the API server refuses the whole DaemonSet over a second.
	for _, name := range slices.Compact(slices.Sorted(slices.Values(volumeNodes))) {
		terms = append(terms, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{
			Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{name},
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

// ensureLocalStorageKEK creates the Secret holding the key-encryption key of
// encrypted volumes when encryption is configured and the Secret does not
// exist (§6.10). It never changes or deletes one that exists, and gives it no
// owner, because every encrypted volume needs the key for as long as it
// exists, whatever happens to the ControlPlane or its encryption block.
func ensureLocalStorageKEK(ctx context.Context, c client.Client, cp *simplyblockv1alpha2.ControlPlane) error {
	ls := cp.Spec.Source.Local.LocalStorage
	if ls == nil || ls.Encryption == nil || ls.Encryption.KeyStore != simplyblockv1alpha2.ControlPlaneKeyStoreSecret {
		return nil
	}
	var existing corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: localStorageKEKSecret}, &existing)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("reading the key-encryption key Secret %s: %w", localStorageKEKSecret, err)
	}
	kek := make([]byte, 32)
	suffix := make([]byte, 4)
	if _, err := rand.Read(kek); err != nil {
		return fmt.Errorf("drawing a key-encryption key: %w", err)
	}
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Errorf("drawing a key-encryption key ID: %w", err)
	}
	// The ID's random part tells this key apart from one created again under
	// version 1 after the Secret was lost (design §5.9.3).
	// It does not carry storage.simplyblock.io/managed-by, which marks an
	// object the operator may delete.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: localStorageKEKSecret, Namespace: cp.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "simplyblock-operator",
				"app.kubernetes.io/part-of":    localStorageName,
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"1-" + hex.EncodeToString(suffix): kek},
	}
	if err := c.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating the key-encryption key Secret %s: %w", localStorageKEKSecret, err)
	}
	return nil
}
