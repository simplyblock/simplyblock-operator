// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The CSI driver's deployment as a Kubernetes resource: the node plugin, the
// controller plugin, their RBAC, the configuration both mount, and the core
// CSIDriver registration they produce.
//
// The kind exists because the driver's version was a property of a Helm release
// while the control plane's was something else entirely, so the two moved on two
// cadences that nothing compared. A driver ahead of the control plane it calls
// fails in the data path, at attach time, on a workload's pod. Both versions are
// fields on one object here, and the operator compares them.
//
// A Kubernetes cluster holds one of these. On every cluster that ran simplyblock
// before the kind existed, the first one adopts the deployment the chart
// installed rather than creating one.
//
// Specified by operator/docs/designs/crd-redesign/design-simplyblockdriver.md,
// whose Appendix A is this file.

package v1alpha2

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/crdtypes"
)

// SimplyblockDriverPhase is where the operator has got to with the CSI driver.
// Installing covers the applies, and the three values after it are decided by
// what the node plugins and the controller plugin report.
// +kubebuilder:validation:Enum=Installing;Ready;Degraded;Unavailable
type SimplyblockDriverPhase string

const (
	// SimplyblockDriverPhaseInstalling is a deployment whose objects are not all
	// applied yet.
	SimplyblockDriverPhaseInstalling SimplyblockDriverPhase = "Installing"
	// SimplyblockDriverPhaseReady is every plugin pod serving.
	SimplyblockDriverPhaseReady SimplyblockDriverPhase = "Ready"
	// SimplyblockDriverPhaseDegraded is a node plugin restarting while the
	// controller plugin still provisions, which strands one worker's volumes
	// rather than the namespace's.
	SimplyblockDriverPhaseDegraded SimplyblockDriverPhase = "Degraded"
	// SimplyblockDriverPhaseUnavailable is a controller plugin that is not
	// running, which is when provisioning stops.
	SimplyblockDriverPhaseUnavailable SimplyblockDriverPhase = "Unavailable"
)

// SidecarImages overrides the CSI sidecar images this deployment runs. An unset
// field takes the version this operator release ships, which is the combination
// it was tested against, and the fields exist so that a pin a Helm release made
// survives the adoption of that release's deployment.
//
// Every field carries the registry pattern Image carries. The node plugin is
// privileged and mounts /dev, /sys, and the kubelet's plugin directory from the
// host, so a sidecar beside it runs with the same access.
type SidecarImages struct {
	// Provisioner is csi-provisioner, on the controller plugin.
	// +optional
	Provisioner crdtypes.ImageReference `json:"provisioner,omitempty"`

	// Attacher is csi-attacher, on the controller plugin.
	// +optional
	Attacher crdtypes.ImageReference `json:"attacher,omitempty"`

	// Resizer is csi-resizer, on the controller plugin.
	// +optional
	Resizer crdtypes.ImageReference `json:"resizer,omitempty"`

	// Snapshotter is csi-snapshotter, on the controller plugin. It is this
	// driver's sidecar and not the cluster's snapshot-controller, whose image
	// is not overridable here because that component belongs to the cluster.
	// +optional
	Snapshotter crdtypes.ImageReference `json:"snapshotter,omitempty"`

	// HealthMonitor is csi-external-health-monitor-controller, on the
	// controller plugin.
	// +optional
	HealthMonitor crdtypes.ImageReference `json:"healthMonitor,omitempty"`

	// NodeDriverRegistrar is node-driver-registrar, on the node plugin.
	// +optional
	NodeDriverRegistrar crdtypes.ImageReference `json:"nodeDriverRegistrar,omitempty"`

	// CSIAddons is the kubernetes-csi-addons sidecar, on the controller
	// plugin. It connects to the plugin's socket, probes the csi-addons
	// Identity service for capabilities, and publishes a CSIAddonsNode so the
	// kubernetes-csi-addons controller-manager (design
	// design-csi-addons-replication.md §4.1) can reach the Replication
	// service this driver serves.
	//
	// Unlike the other sidecars above, this one's upstream home is the
	// csi-addons project's own registry (quay.io/csiaddons), not simplyblock's.
	// +optional
	CSIAddons crdtypes.ImageReference `json:"csiAddons,omitempty"`

	// SnapshotMetadata is external-snapshot-metadata, on the controller
	// plugin, present when enableSnapshotMetadata is set. It serves the
	// Kubernetes SnapshotMetadata API that backup tools read changed blocks
	// from, and passes each request on to the plugin's CSI SnapshotMetadata
	// service.
	// +optional
	SnapshotMetadata crdtypes.ImageReference `json:"snapshotMetadata,omitempty"`
}

// DriverTLS configures whether this deployment's two plugins reach the
// control plane over TLS. A field left unset follows the ControlPlane in the
// same namespace, so a driver that states nothing talks to the control plane
// the way it serves. Without a control plane this cluster hosts, unset is off.
//
// The client-certificate Secret each plugin mounts is not named here. It is
// `<object name>-csi-controller-client-tls` and
// `<object name>-csi-node-client-tls`, derived from the object's name like
// every other object this deployment creates, and a field naming them again
// would be a second place for the two to disagree.
type DriverTLS struct {
	// EnableTLS turns on TLS between both plugins and the control plane.
	// Unset follows the ControlPlane's spec.source.local.tls.enableTLS.
	// +optional
	EnableTLS *bool `json:"enableTLS,omitempty"`

	// EnableMutualTLS additionally requires each plugin to present a client
	// certificate, rather than dialing the control plane anonymously over
	// the encrypted connection EnableTLS alone provides. Ignored when
	// EnableTLS is false, the same as the Helm value it replaces. Unset follows
	// the ControlPlane's spec.source.local.tls.enableMutualTLS.
	// +optional
	EnableMutualTLS *bool `json:"enableMutualTLS,omitempty"`
}

// DriverPNFS configures pNFS support: ReadWriteMany volumes served by an NFS
// metadata server, whose clients read and write the volume's NVMe-oF namespace
// directly.
type DriverPNFS struct {
	// MDS runs the metadata server: per storage cluster, an active pod and,
	// by default, one standby on another node, each a QEMU guest running the
	// NFS server with its own kernel, so no node runs nfsd, mounts an
	// export, or needs nfs-utils. The pods need nodes with /dev/kvm. Unset,
	// no pNFS volume can be exported: its export waits in Pending until this
	// is set.
	// +optional
	MDS *DriverPNFSMDS `json:"mds,omitempty"`
}

// DriverPNFSMDS is the metadata server: an active guest and standbys on other
// nodes, one of which takes over when the active is lost.
type DriverPNFSMDS struct {
	// Image is the metadata server image: QEMU, the guest kernel, the guest
	// root filesystem, and the runner. Unset takes the operator's own registry
	// in the spdkcsi repository, tagged with the operator's tag prefixed
	// pnfs-mds-, so a deployment that states nothing runs the image belonging
	// to the operator reconciling it.
	// +optional
	Image crdtypes.ImageReference `json:"image,omitempty"`

	// Resources are each pod's requests and limits, so every standby adds
	// one pod's worth. The guest's vCPUs are the whole cores the CPU limit
	// covers, at least one, and its memory is the memory limit less 256Mi for
	// QEMU, so the memory limit has to be at least 512Mi. A CPU or memory
	// limit left unset defaults to 2 and 2Gi, and a memory request left unset
	// to 512Mi, or the limit when that is lower. The guest returns the memory
	// it frees to the node, so each pod uses about what its guest does.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// NodeSelector is merged with the kvm-capable label the pods always
	// require. No two of the guests run on one node.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations let the pods schedule onto tainted KVM nodes.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Standbys is how many standby guests run beside the active one, each on
	// its own node. A standby takes over when the active is lost, in about the
	// time a restart takes. At 0, exports stay unserved after the loss of the
	// active's node until the lost pod is deleted and started again
	// elsewhere. Each standby needs another node offering KVM, and one
	// without such a node stays pending while the active serves.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4
	// +kubebuilder:default=1
	// +optional
	Standbys *int32 `json:"standbys,omitempty"`

	// DataNetwork attaches the metadata server to the storage data network, so
	// its guests reach the storage nodes there rather than through the pod
	// network. Each pod gets a macvlan interface on whichever host interface
	// carries the subnet, and runs only on nodes that have one, preferring
	// nodes that are not storage nodes. It needs Multus and the whereabouts IPAM
	// plugin, which OpenShift ships, and a range of at least one address per
	// pod. Unset, the guests reach the storage nodes through the pod network,
	// which needs the nodes to forward traffic arriving on their data
	// interfaces. Changing it rolls every guest onto the new template, the
	// active last.
	// +optional
	DataNetwork *DriverPNFSDataNetwork `json:"dataNetwork,omitempty"`

	// UnhealthyDeadline is how long a booted guest may stay unhealthy before
	// the pod restarts. The metadata server is a singleton in the data path of
	// every pNFS volume, so a restart pauses all of them. 0s never restarts it.
	// Unset keeps the runner's default of 90s.
	// +optional
	UnhealthyDeadline *metav1.Duration `json:"unhealthyDeadline,omitempty"`
}

// DriverPNFSDataNetwork is the storage data network the metadata server is
// attached to, and the addresses it may take on it.
// +kubebuilder:validation:XValidation:rule="!isCIDR(self.subnet) || !isIP(self.rangeStart) || cidr(self.subnet).containsIP(self.rangeStart)",message="rangeStart must be an address in subnet"
// +kubebuilder:validation:XValidation:rule="!isCIDR(self.subnet) || !isIP(self.rangeEnd) || cidr(self.subnet).containsIP(self.rangeEnd)",message="rangeEnd must be an address in subnet"
type DriverPNFSDataNetwork struct {
	// Subnet is the data network in CIDR form, such as 10.10.10.0/24. A node
	// whose interface holds an address in it can run the metadata server.
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4",message="subnet must be an IPv4 CIDR"
	// +kubebuilder:validation:MaxLength=18
	// +required
	Subnet string `json:"subnet"`

	// RangeStart is the first address the metadata server pods may take. The
	// range must hold no address anything else on the network uses: one pod
	// takes one address, and a restarted pod can take another.
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="rangeStart must be an IPv4 address"
	// +kubebuilder:validation:MaxLength=15
	// +required
	RangeStart string `json:"rangeStart"`

	// RangeEnd is the last address the metadata server pods may take.
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="rangeEnd must be an IPv4 address"
	// +kubebuilder:validation:MaxLength=15
	// +required
	RangeEnd string `json:"rangeEnd"`
}

// SimplyblockDriverSpec is the CSI driver deployment: the node plugin, the
// controller plugin, their RBAC, and the CSIDriver registration they produce.
type SimplyblockDriverSpec struct {
	// Image is the CSI driver image, used by both plugins. Unset takes the
	// operator's own registry and tag with the CSI driver's repository, so a
	// deployment that states nothing runs the driver belonging to the operator
	// reconciling it, which is the pairing the release was tested as.
	// +optional
	Image crdtypes.ImageReference `json:"image,omitempty"`

	// ImagePullPolicy controls when that image is pulled. It defaults to Always
	// because the default Image is a moving tag: it follows the operator's own,
	// and a development build's tag is rebuilt in place. IfNotPresent against a
	// tag that moved leaves the workers that already pulled it running the old
	// plugin and the workers that had not running the new one, which is version
	// skew inside one deployment and invisible from the object.
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	// +kubebuilder:default=Always
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// DriverName is the CSI driver name a StorageClass provisions with. Every
	// PersistentVolume the driver created records it in spec.csi.driver and
	// every VolumeAttachment records it too, so changing it orphans every volume
	// in the namespace rather than renaming anything.
	// +kubebuilder:default=csi.simplyblock.io
	// +optional
	// +k8s:immutable
	DriverName string `json:"driverName,omitempty"`

	// ControllerReplicas is the number of controller-plugin instances.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	ControllerReplicas *int32 `json:"controllerReplicas,omitempty"`

	// NodeSelector restricts which workers run the node plugin. Empty means
	// every schedulable worker, which is the usual case: a node that cannot
	// attach a volume cannot run a workload that needs one.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations are applied to the node plugin, which usually needs to run
	// where workloads run rather than where the operator does.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// ControllerNodeSelector and ControllerTolerations place the controller
	// plugin. The unprefixed pair above is the node plugin's, because that
	// placement decides which workers can attach a volume, and this pair is
	// ordinary pod placement for the one workload that provisions them.
	// +optional
	ControllerNodeSelector map[string]string `json:"controllerNodeSelector,omitempty"`
	// +optional
	ControllerTolerations []corev1.Toleration `json:"controllerTolerations,omitempty"`

	// ControllerResources and NodeResources set requests and limits for the two
	// plugins. Unset enforces no limits.
	// +optional
	ControllerResources corev1.ResourceRequirements `json:"controllerResources,omitempty"`
	// +optional
	NodeResources corev1.ResourceRequirements `json:"nodeResources,omitempty"`

	// SidecarImages overrides the eight CSI sidecars, one field each. Unset
	// takes the version this operator release ships.
	// +optional
	SidecarImages SidecarImages `json:"sidecarImages,omitempty"`

	// EnableServiceAccountAuth makes both plugins authenticate to the management
	// API with their pod's Kubernetes service-account token instead of the
	// static cluster secret. The control plane has to list those accounts in
	// SB_K8S_ADMIN_SERVICE_ACCOUNTS for it to work, which is why this is a
	// deployment-wide switch rather than a per-plugin one.
	// +kubebuilder:default=false
	// +optional
	EnableServiceAccountAuth *bool `json:"enableServiceAccountAuth,omitempty"`

	// EnableVolumeSnapshots decides whether snapshot support is part of this
	// deployment: the VolumeSnapshotClass for DriverName, and the CRDs and a
	// controller where the cluster serves neither. False applies none of them,
	// and turning it false removes the VolumeSnapshotClass this deployment
	// applied. Existing snapshots are kept: their content carries the driver
	// and the deletion policy itself.
	// +kubebuilder:default=true
	// +optional
	EnableVolumeSnapshots *bool `json:"enableVolumeSnapshots,omitempty"`

	// EnableCSIAddons adds the kubernetes-csi-addons sidecar to the controller
	// plugin, with the Role and bindings it needs. The sidecar publishes a
	// CSIAddonsNode object, so it only works on a cluster that serves the
	// csiaddons.openshift.io CRDs. Without them it restarts in a loop, so leave
	// it false unless those CRDs are installed.
	// +kubebuilder:default=false
	// +optional
	EnableCSIAddons *bool `json:"enableCSIAddons,omitempty"`

	// EnableSnapshotMetadata adds changed block tracking: the
	// external-snapshot-metadata sidecar on the controller plugin, the Service
	// and serving certificate it is reached through, the permissions it needs,
	// a ClusterRole backup tools are bound to, and the SnapshotMetadataService
	// object that tells them where it is. It needs cert-manager and the
	// cbt.storage.k8s.io CRD; without the CRD the sidecar runs but nothing can
	// find it, and the driver says so in an event.
	// +kubebuilder:default=false
	// +optional
	EnableSnapshotMetadata *bool `json:"enableSnapshotMetadata,omitempty"`

	// DisableDeviceMapperIndirection stages new volumes directly on their NVMe
	// device instead of behind a device-mapper linear device. Without that
	// layer a volume cannot move to another NVMe subsystem while a pod uses
	// it, so it cannot join a consistency group live. The layer costs a little
	// CPU per I/O. A change applies to volumes staged after it; a volume keeps
	// the layout it was staged with until its pods stop and it is staged again.
	// +optional
	DisableDeviceMapperIndirection bool `json:"disableDeviceMapperIndirection,omitempty"`
	// EnableNVMeTCPModuleInstall loads the nvme-tcp kernel module on every
	// worker that runs the node plugin, before the plugin starts. A privileged
	// init container mounts the host's root and reads its /etc/os-release. On an
	// Ubuntu host it loads nvme-tcp, installs linux-modules-extra for the
	// running kernel with apt when the module is missing, and adds nvme-tcp to
	// /etc/modules-load.d so it loads again after a reboot. Any other host is
	// left unchanged with a warning in the init container's log. An Ubuntu
	// worker needs its apt mirror when the package is missing, which is again
	// the case after a kernel upgrade, and an install that fails holds the node
	// plugin in Init and stalls a rolling update of the DaemonSet. Turning it
	// off leaves /etc/modules-load.d/nvme-tcp.conf on the hosts. Changing it
	// restarts every node plugin.
	// +kubebuilder:default=false
	// +optional
	EnableNVMeTCPModuleInstall *bool `json:"enableNVMeTCPModuleInstall,omitempty"`

	// MaxAttachedVolumesPerWorker is how many simplyblock volumes one Kubernetes
	// worker may have attached at a time. The node plugin reports it to the
	// scheduler, which places no pod on a worker whose attached volumes would go
	// past it, so such a pod goes to a worker with room or stays Pending rather
	// than waiting on an attach the worker cannot take. It counts what a worker
	// consumes, from any storage node, and is unrelated to how many volumes one
	// storage node serves, which is StorageCluster spec.maxSubsystemCount. 0 is
	// no limit. Changing it restarts every node plugin, and a worker already
	// past a lowered limit keeps its volumes and takes no new ones.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxAttachedVolumesPerWorker int32 `json:"maxAttachedVolumesPerWorker,omitempty"`

	// TLS configures whether both plugins reach the control plane over TLS.
	// Unset is plaintext, the shape every deployment ran before this field
	// existed. Adopting a deployment that already runs TLS requires this to
	// agree with what its plugins are configured for, because it is not read
	// off the running objects.
	// +optional
	TLS DriverTLS `json:"tls,omitempty"`

	// PNFS configures pNFS support on the node plugin.
	// +optional
	PNFS DriverPNFS `json:"pnfs,omitempty"`

	// RemoteClusters are storage clusters served by a management API outside
	// this Kubernetes cluster. The operator writes one entry per item into the
	// Secret the CSI driver reads its clusters from.
	// +listType=map
	// +listMapKey=clusterID
	// +kubebuilder:validation:MaxItems=64
	// +optional
	RemoteClusters []RemoteStorageCluster `json:"remoteClusters,omitempty"`
}

// RemoteStorageClusterSite is which site a remote storage cluster belongs to,
// seen from this Kubernetes cluster.
// +kubebuilder:validation:Enum=Local;Peer
type RemoteStorageClusterSite string

const (
	// RemoteStorageClusterSiteLocal is this site's storage cluster, run by
	// another Kubernetes cluster of the site: the storage host of a cluster
	// that runs the CSI driver only.
	RemoteStorageClusterSiteLocal RemoteStorageClusterSite = "Local"

	// RemoteStorageClusterSitePeer is another site's storage cluster, on that
	// site's own control plane.
	RemoteStorageClusterSitePeer RemoteStorageClusterSite = "Peer"
)

// RemoteStorageCluster is a storage cluster whose control plane runs outside
// this Kubernetes cluster, and which the CSI driver provisions volumes on.
// +kubebuilder:validation:XValidation:rule="!has(self.caBundleSecretRef) || url(self.endpoint).getScheme() == 'https'",message="caBundleSecretRef requires an https endpoint"
type RemoteStorageCluster struct {
	// ClusterID is the storage cluster's UUID.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	ClusterID string `json:"clusterID"`

	// Endpoint is the base URL of the management API serving the cluster. An
	// HTTPS endpoint must present a certificate from a publicly trusted CA,
	// unless caBundleSecretRef names the CA that signs it.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="isURL(self) && url(self).getScheme() in ['https', 'http']",message="endpoint must be an http or https URL"
	Endpoint string `json:"endpoint"`

	// CredentialsSecretRef names a Secret in this namespace that holds the
	// cluster secret under the key cluster_secret.
	CredentialsSecretRef corev1.LocalObjectReference `json:"credentialsSecretRef"`

	// CABundleSecretRef names a Secret in this namespace that holds the PEM CA
	// bundle signing the endpoint's certificate, under the key ca.crt. When set,
	// the operator and the CSI driver trust only this bundle for the cluster,
	// and the endpoint must be an HTTPS URL.
	// +optional
	CABundleSecretRef *corev1.LocalObjectReference `json:"caBundleSecretRef,omitempty"`

	// Site is which site the cluster belongs to, for disaster recovery between
	// two sites that each run their own control plane. A cluster that runs the
	// CSI driver only lists its own site's storage cluster as Local and the
	// other site's as Peer: promoting a volume group of the Peer cluster then
	// fails it over from the copies on this site's control plane, which is
	// what a failover needs while the other site is unreachable. Unset: the
	// cluster is used as named, on its own control plane.
	// +optional
	Site RemoteStorageClusterSite `json:"site,omitempty"`
}

// RemoteStorageClusterState is the outcome of the last check of a remote cluster.
// +kubebuilder:validation:Enum=Connected;Unreachable;Unauthorized;CredentialsMissing;Conflict
type RemoteStorageClusterState string

const (
	// RemoteStorageClusterConnected is a cluster whose management API accepted
	// the cluster secret.
	RemoteStorageClusterConnected RemoteStorageClusterState = "Connected"
	// RemoteStorageClusterUnreachable is a cluster whose management API did not
	// answer. Its entry is kept, so a transient outage does not remove it.
	RemoteStorageClusterUnreachable RemoteStorageClusterState = "Unreachable"
	// RemoteStorageClusterUnauthorized is a cluster whose management API refused
	// the cluster secret. Its entry is kept.
	RemoteStorageClusterUnauthorized RemoteStorageClusterState = "Unauthorized"
	// RemoteStorageClusterCredentialsMissing is a cluster whose Secret or its
	// cluster_secret key does not exist, or whose CA bundle Secret is missing
	// or holds no certificate under ca.crt. No new entry is written for it, and
	// an entry written before is kept.
	RemoteStorageClusterCredentialsMissing RemoteStorageClusterState = "CredentialsMissing"
	// RemoteStorageClusterConflict is a cluster ID a local StorageCluster
	// already manages. The local entry stays.
	RemoteStorageClusterConflict RemoteStorageClusterState = "Conflict"
)

// RemoteStorageClusterStatus is the observed state of one remote cluster.
type RemoteStorageClusterStatus struct {
	// ClusterID is the cluster this item reports on.
	ClusterID string `json:"clusterID"`

	// State is the outcome of the last check.
	State RemoteStorageClusterState `json:"state"`

	// LastProbeTime is when the management API was last asked.
	// +optional
	LastProbeTime *metav1.Time `json:"lastProbeTime,omitempty"`

	// Message is the reason for the state, in one sentence.
	// +optional
	Message string `json:"message,omitempty"`
}

// SnapshotSupportOrigin is where the cluster's snapshot support came from, or
// that it has none.
// +kubebuilder:validation:Enum=Detected;Installed;Missing
type SnapshotSupportOrigin string

const (
	// SnapshotSupportOriginDetected is a cluster that already served
	// snapshot.storage.k8s.io/v1, so the operator applied no CRDs and no
	// controller.
	SnapshotSupportOriginDetected SnapshotSupportOrigin = "Detected"
	// SnapshotSupportOriginInstalled is a cluster where the operator applied
	// them. They are cluster-scoped and shared, so they carry no controller
	// reference and outlive this object.
	SnapshotSupportOriginInstalled SnapshotSupportOrigin = "Installed"
	// SnapshotSupportOriginMissing is a cluster that serves no snapshot API, so
	// VolumeSnapshots cannot work until the CRDs and a snapshot-controller exist.
	SnapshotSupportOriginMissing SnapshotSupportOrigin = "Missing"
)

// SimplyblockDriverOrigin is where the running deployment came from. Every
// cluster upgraded from a chart install reads Adopted, because the chart had
// applied the objects before this kind existed.
// +kubebuilder:validation:Enum=Created;Adopted
type SimplyblockDriverOrigin string

const (
	// SimplyblockDriverOriginCreated is a deployment whose objects the operator
	// applied from nothing.
	SimplyblockDriverOriginCreated SimplyblockDriverOrigin = "Created"
	// SimplyblockDriverOriginAdopted is a deployment the operator took over in
	// place, taking field ownership from Helm and removing the release's
	// metadata once the handover was verified.
	SimplyblockDriverOriginAdopted SimplyblockDriverOrigin = "Adopted"
)

// SimplyblockDriverStatus is the observed state of the CSI driver deployment.
type SimplyblockDriverStatus struct {
	// Phase is the operator's own view of the deployment.
	// +optional
	Phase SimplyblockDriverPhase `json:"phase,omitempty"`

	// SnapshotSupport is whether the cluster already had snapshot support or the
	// operator installed it, which is what says whether other drivers depend on
	// what this one applied. Empty while volume snapshots are turned off.
	// +optional
	SnapshotSupport SnapshotSupportOrigin `json:"snapshotSupport,omitempty"`

	// Origin is whether the first reconcile created this deployment's objects
	// or met ones it did not create. It is decided once and never revised,
	// because what it records is where the running deployment came from rather
	// than what the controller did most recently.
	// +optional
	Origin SimplyblockDriverOrigin `json:"origin,omitempty"`

	// Version is the version the deployed driver reports, published so that a
	// skew against ControlPlane.status.version is visible on one screen.
	// +optional
	Version string `json:"version,omitempty"`

	// NodesReady is how many workers run a ready node plugin, and NodesTotal how
	// many are expected to. Neither takes omitempty: zero ready plugins is the
	// condition worth seeing.
	// +kubebuilder:validation:Minimum=0
	NodesReady int32 `json:"nodesReady"`
	// +kubebuilder:validation:Minimum=0
	NodesTotal int32 `json:"nodesTotal"`

	// ControllerReady is whether the controller plugin is serving.
	// +optional
	ControllerReady bool `json:"controllerReady,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the deployment moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// RemoteClusters reports each remote cluster the CSI secret carries an
	// entry for on behalf of spec.remoteClusters. It is also the record of
	// which entries this driver wrote, so an item removed from the spec has its
	// entry removed.
	// +listType=map
	// +listMapKey=clusterID
	// +optional
	RemoteClusters []RemoteStorageClusterStatus `json:"remoteClusters,omitempty"`

	// RemoteClustersTotal is the number of listed remote clusters, and
	// RemoteClustersConnected how many of them are Connected.
	// +kubebuilder:validation:Minimum=0
	// +optional
	RemoteClustersTotal int32 `json:"remoteClustersTotal,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	RemoteClustersConnected int32 `json:"remoteClustersConnected,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=sbd
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=".status.version"
// +kubebuilder:printcolumn:name="NodesReady",type=integer,JSONPath=".status.nodesReady"
// +kubebuilder:printcolumn:name="NodesTotal",type=integer,JSONPath=".status.nodesTotal"
// +kubebuilder:printcolumn:name="RemoteClusters",type=integer,JSONPath=".status.remoteClustersTotal"
// +kubebuilder:printcolumn:name="Connected",type=integer,JSONPath=".status.remoteClustersConnected"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// SimplyblockDriver is the deployment of simplyblock's CSI driver: the node
// plugin, the controller plugin, their RBAC, and the core CSIDriver registration
// they produce. It is named for the brand rather than the interface because
// CSIDriver is already a kind in core storage.k8s.io/v1, and the two are not the
// same object: the core kind is the cluster's registration record, and this one
// is the deployment that produces it.
type SimplyblockDriver struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SimplyblockDriverSpec   `json:"spec,omitempty"`
	Status SimplyblockDriverStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SimplyblockDriverList contains a list of SimplyblockDriver.
type SimplyblockDriverList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SimplyblockDriver `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SimplyblockDriver{}, &SimplyblockDriverList{})
}
