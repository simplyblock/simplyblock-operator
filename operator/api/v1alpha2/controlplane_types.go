// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// ControlPlane in the shape design-controlplane.md settles: FoundationDB
// together with the management API, either installed here by the operator or
// owned by a remote control plane, expressed as one object.
//
// Two things distinguish it from the registered kind it replaces. spec.source
// says which control plane the object means, so naming a remote one is a field
// rather than the SIMPLYBLOCK_WEBAPI_BASE_URL environment variable (§5.2). And status.endpoint publishes the resolved base URL, which the
// operator's control-plane clients resolve per call, so one object answers where
// the control plane is and a change to it reaches every caller without a
// Deployment rollout (§3.3).
//
// design-controlplane.md Appendix A is the specification for this file.

package v1alpha2

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/crdtypes"
	"github.com/simplyblock/atlas/statemachine"
)

// ControlPlanePhase is where the operator has got to with this control plane.
// +kubebuilder:validation:Enum=Installing;Available;Degraded;Unavailable
type ControlPlanePhase string

const (
	// ControlPlanePhaseInstalling is a control plane that has not worked yet.
	ControlPlanePhaseInstalling ControlPlanePhase = "Installing"
	// ControlPlanePhaseAvailable is one whose readiness probe passes and whose
	// workload pods are settled.
	ControlPlanePhaseAvailable ControlPlanePhase = "Available"
	// ControlPlanePhaseDegraded is one whose readiness probe passes while a
	// management API or FoundationDB pod is restarting. It answers every
	// request, so nothing holds on it and it exists to be read by a person. A
	// control plane the operator does not manage never reaches it, because the
	// operator owns no pods there to watch.
	ControlPlanePhaseDegraded ControlPlanePhase = "Degraded"
	// ControlPlanePhaseUnavailable is one whose readiness probe fails: it
	// worked and stopped, which is a different situation from one that never
	// started, and it is what downstream controllers hold on. The word claims
	// only what the probe observed, since a failing probe cannot tell a crashed
	// process from a wedged one or from a partition.
	ControlPlanePhaseUnavailable ControlPlanePhase = "Unavailable"
)

// ControlPlaneStep is one step of the installation path. There is one graph
// rather than a MultiConfig, because an entity has no spec.action to key one on.
// +kubebuilder:validation:Enum=ApplyingStorage;AwaitingStorage;ApplyingFoundationDB;AwaitingFoundationDB;BuildingIndices;ApplyingAPI;AwaitingAPI;Installed
type ControlPlaneStep string

const (
	// ControlPlaneStepApplyingStorage decides the class of the control plane's
	// volumes and, where that class is simplyblock-controlplane-storage, applies
	// the driver serving it. It is the first step, because every later one
	// claims volumes of that class.
	ControlPlaneStepApplyingStorage ControlPlaneStep = "ApplyingStorage"
	// ControlPlaneStepAwaitingStorage holds until the driver serves enough
	// nodes for FoundationDB's first claims. With a class the platform
	// provides, it finishes at once.
	ControlPlaneStepAwaitingStorage ControlPlaneStep = "AwaitingStorage"
	// ControlPlaneStepApplyingFoundationDB applies the FoundationDBCluster, the
	// accounts and roles its pods need, and the FoundationDB operator itself
	// where the Kubernetes cluster does not already run one.
	ControlPlaneStepApplyingFoundationDB ControlPlaneStep = "ApplyingFoundationDB"
	// ControlPlaneStepAwaitingFoundationDB holds until that cluster reports
	// itself available, which is the step that can take the longest and the one
	// whose deadline matters.
	ControlPlaneStepAwaitingFoundationDB ControlPlaneStep = "AwaitingFoundationDB"
	// ControlPlaneStepBuildingIndices runs the control plane's own index
	// backfill against the database that just became available, and holds until
	// it reports success. It sits here because the secondary indices belong to
	// the database rather than to a cluster, and a deployment whose tables are
	// still empty is the one point where every index is complete the moment it
	// is declared ready.
	ControlPlaneStepBuildingIndices ControlPlaneStep = "BuildingIndices"
	// ControlPlaneStepApplyingAPI applies the management API's workload, the
	// services beside it, its account and configuration, and its Service.
	ControlPlaneStepApplyingAPI ControlPlaneStep = "ApplyingAPI"
	// ControlPlaneStepAwaitingAPI holds until the readiness probe succeeds,
	// which is what ends the installation.
	ControlPlaneStepAwaitingAPI ControlPlaneStep = "AwaitingAPI"
	// ControlPlaneStepInstalled is the terminal step: the installation is
	// complete, and the phase reports the control plane's health from here on.
	ControlPlaneStepInstalled ControlPlaneStep = "Installed"
)

// The condition types status.conditions carries, and the reasons each takes.
const (
	// ControlPlaneConditionFoundationDBScaled is True while the database runs
	// the coordinator count and redundancy mode spec.source.local.foundationDB
	// asks for, and False while a change is under way or held.
	ControlPlaneConditionFoundationDBScaled = "FoundationDBScaled"
	// ControlPlaneConditionFaultTolerant is True while the control plane
	// survives the loss of one worker: at least three coordinators, so the
	// database keeps two copies, the data fully replicated to them, and at
	// least two management API replicas. It is judged by what the FoundationDB
	// operator reports the database runs, not by the count last handed to it,
	// so it turns True only once a grow has been carried out.
	ControlPlaneConditionFaultTolerant = "FaultTolerant"
	// ControlPlaneConditionFaultDomainApplied is written while
	// spec.source.local.foundationDB.faultDomainLabel is set. True is a
	// database whose fault domain is that label and whose workers all carry
	// it. False is a label the workers do not support: one that was refused,
	// the database keeping the fault domain it had, or one in use on a fleet
	// that no longer supports it.
	ControlPlaneConditionFaultDomainApplied = "FaultDomainApplied"

	// ControlPlaneReasonFaultDomainLabel is FaultDomainApplied True.
	ControlPlaneReasonFaultDomainLabel = "FaultDomainLabel"
	// ControlPlaneReasonFaultDomainRefused is a label not applied to a running
	// database, because a worker the database may run on does not carry it.
	ControlPlaneReasonFaultDomainRefused = "FaultDomainRefused"
	// ControlPlaneReasonFaultDomainTooFewDomains is a label on a fleet with
	// fewer failure domains than coordinators: the pods are spread over the
	// domains there are and the worker stays the database's fault domain,
	// until the fleet has a domain per coordinator.
	ControlPlaneReasonFaultDomainTooFewDomains = "TooFewFailureDomains"
	// ControlPlaneReasonFaultDomainUnsupported is a label in use that the
	// workers stopped supporting, for the same two causes.
	ControlPlaneReasonFaultDomainUnsupported = "FaultDomainUnsupported"

	// ControlPlaneReasonReconciled is FoundationDBScaled True: the FoundationDB
	// operator reports the generation it was given reconciled and the
	// database fully replicated.
	ControlPlaneReasonReconciled = "Reconciled"
	// ControlPlaneReasonScaling is a change handed to the FoundationDB
	// operator and not finished: processes being recruited or excluded, the
	// redundancy mode being changed, or the coordinators being re-elected.
	ControlPlaneReasonScaling = "Scaling"
	// ControlPlaneReasonHostMaintenanceActive is a change held because a
	// HostMaintenance window has the coordinators moved off a worker and its
	// zone in maintenance mode. The window ending releases it.
	ControlPlaneReasonHostMaintenanceActive = "HostMaintenanceActive"
	// ControlPlaneReasonOperationActive is a change held because another
	// ControlPlaneOps holds status.activeOpsRef. The operation ending
	// releases it.
	ControlPlaneReasonOperationActive = "OperationActive"
	// ControlPlaneReasonDatabaseNotSettled is a change held because the
	// database is not available, not fully replicated, or still carrying out
	// an earlier change: a shrink then would remove copies the data still
	// needs, and a grow would be configured on a database that cannot accept
	// it. The database becoming whole releases it.
	ControlPlaneReasonDatabaseNotSettled = "DatabaseNotSettled"
	// ControlPlaneReasonNotEnoughWorkers is a grow held because fewer workers
	// may run the database than coordinators are asked for. The FoundationDB
	// operator elects one coordinator per worker and never two, so the grow
	// would leave it electing forever. Workers joining release it.
	ControlPlaneReasonNotEnoughWorkers = "NotEnoughWorkers"

	// ControlPlaneReasonRedundant is FaultTolerant True.
	ControlPlaneReasonRedundant = "Redundant"
	// ControlPlaneReasonSingleCoordinator is one coordinator with single
	// redundancy: the data has one copy, and the loss of its worker stops the
	// control plane until the worker is back.
	ControlPlaneReasonSingleCoordinator = "SingleCoordinator"
	// ControlPlaneReasonSingleAPIReplica is one management API replica: every
	// restart of it is an outage of every controller in the operator.
	ControlPlaneReasonSingleAPIReplica = "SingleAPIReplica"
	// ControlPlaneReasonNoRedundancy is both at once, which is what a one-node
	// cluster runs.
	ControlPlaneReasonNoRedundancy = "NoRedundancy"
	// ControlPlaneReasonNotFullyReplicated is a database that runs enough
	// coordinators and has not copied its data to every copy its redundancy
	// mode keeps: after a worker was lost, or while a grow copies the data to
	// the new processes. Until it has, some data has one copy, and the loss of
	// the worker holding it stops the control plane.
	ControlPlaneReasonNotFullyReplicated = "NotFullyReplicated"
)

// FoundationDBSpec is the sizing of the FoundationDB the operator installs.
type FoundationDBSpec struct {
	// Replicas is the number of coordinators. Three is the smallest count that
	// survives one loss, which is why it is the default.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// StorageClassName is the class the coordinators' volumes are provisioned
	// from. It cannot be a class this operator provides, because the control
	// plane has to exist before any simplyblock volume can.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// Resources sets requests and limits for the coordinator pods.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// NodeSelector pins the database's own processes, and nothing else the
	// control plane runs. Unset leaves them wherever the control plane as a
	// whole is placed.
	//
	// It is stated apart from that placement because the database is the part
	// whose host matters to something else: adding a storage node reboots its
	// worker, and a worker running a FoundationDB process is added on its own
	// however many nodes the cluster's provisioning budget allows at once.
	// Confining the database to a few workers is what leaves the rest of the
	// fleet free to be added together.
	//
	// It has to select at least as many workers as
	// spec.source.local.foundationDB.replicas, because the worker is the
	// database's fault domain unless faultDomainLabel names another, in which
	// case it has to select workers in that many domains. The anti-affinity between processes of one class
	// is a preference rather than a requirement, so a narrower selector places
	// the coordinators anyway, several to a worker, where one worker's loss
	// takes more of them than the redundancy mode was configured to survive.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations are applied to the database's own processes, and nothing else
	// the control plane runs. Unset leaves them with the control plane's
	// tolerations, spec.source.local.tolerations. When set, they replace those
	// for the database rather than adding to them, the rule NodeSelector
	// follows: the database confined to tainted workers tolerates their taint,
	// and the rest of the control plane does not follow it there.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// FaultDomainLabel is the Node label whose value is the database's fault
	// domain. It is optional, and it is for a deployment whose storage cluster
	// runs in failure-domain mode (enableFailureDomains) on a fleet spread over
	// zones, racks, or power feeds: name the label that cluster's failure
	// domains are read from, topology.kubernetes.io/zone unless discovery was
	// told another. Unset, the fault domain is the worker, which is right for
	// every other deployment. Nothing sets it for you.
	//
	// With it, each process reads the label of the Node it runs on, FoundationDB
	// keeps the copies of its data and of its log in different domains, and the
	// coordinators are one to a domain, so the loss of a whole domain is one
	// loss. Without it, two workers of one domain can hold two of three
	// processes of a class and two of three coordinators, and the loss of that
	// domain stops the control plane for as long as it lasts.
	//
	// Every worker the database may run on has to carry the label. Otherwise
	// the label is refused: an install stops before it creates the database,
	// and a running database keeps the fault domain it has; either way the
	// message names the workers without the label, and the FaultDomainApplied
	// condition is False.
	//
	// The domain is the database's fault domain only with at least as many
	// domains as spec.source.local.foundationDB.replicas, three by default,
	// because the coordinators are one to a domain. With fewer, two for
	// instance, the control plane is deployed all the same: the database's pods
	// are spread over the domains there are, the worker stays its fault domain,
	// and FaultDomainApplied is False with reason TooFewFailureDomains. One
	// domain then holds most of the coordinators, and its loss stops the
	// control plane; a small worker in a third domain is what removes that.
	// When the fleet gets a domain per coordinator the label becomes the fault
	// domain by itself. That, like setting or changing the label on a running
	// control plane, restarts every database process, one at a time.
	// +kubebuilder:validation:MaxLength=317
	// +optional
	FaultDomainLabel string `json:"faultDomainLabel,omitempty"`
}

// ControlPlaneTLSVersion is the lowest TLS protocol version a server accepts.
// +kubebuilder:validation:Enum="1.2";"1.3"
type ControlPlaneTLSVersion string

const (
	// ControlPlaneTLS12 admits TLS 1.2 clients, which get classical key
	// exchange only.
	ControlPlaneTLS12 ControlPlaneTLSVersion = "1.2"

	// ControlPlaneTLS13 admits TLS 1.3 clients only, the version post-quantum
	// key exchange requires.
	ControlPlaneTLS13 ControlPlaneTLSVersion = "1.3"
)

// ControlPlaneTLS is how a control plane this operator installs serves, and what
// it requires of the clients that reach it.
//
// The field names are DriverTLS's, because they are the same three decisions
// about the same connection seen from its two ends, and a reader who knows one
// should not have to learn the other. What differs is the default: the CSI
// driver's fields were added to describe deployments that already existed and
// default off, and these default on. An installed control plane holds every
// cluster definition, node registration, and volume record, and is reached over
// the pod network by the operator, the CSI driver, and the metrics scrape alike,
// so plaintext is a decision to state rather than the state a deployment lands
// in by leaving the block out.
type ControlPlaneTLS struct {
	// EnableTLS serves the management API over TLS. Unset is on.
	// +kubebuilder:default=true
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tls.enableTLS is immutable once the control plane exists"
	// +optional
	EnableTLS *bool `json:"enableTLS,omitempty"`

	// EnableMutualTLS additionally requires a caller to present a certificate
	// of its own, rather than reaching the control plane anonymously over the
	// encrypted connection EnableTLS alone provides. Ignored when EnableTLS is
	// false, the same as on DriverTLS. Unset is on.
	// +kubebuilder:default=true
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tls.enableMutualTLS is immutable once the control plane exists"
	// +optional
	EnableMutualTLS *bool `json:"enableMutualTLS,omitempty"`

	// MinVersion is the lowest TLS version the management API accepts. "1.2"
	// admits clients whose TLS library lacks TLS 1.3, at the cost of classical
	// key exchange for them. Every other control-plane server requires TLS 1.3
	// regardless. Ignored when EnableTLS is false. Unset is "1.3".
	// +kubebuilder:default="1.3"
	// +optional
	MinVersion ControlPlaneTLSVersion `json:"minVersion,omitempty"`
}

// ServesTLS reports whether the installed control plane serves over TLS.
//
// It answers from the unset value rather than from a defaulted field, because an
// object built in a test or read through a cache never went past admission, and
// a TLS decision that depends on the API server having run is one that reads as
// plaintext exactly where it is not checked.
func (l *LocalControlPlane) ServesTLS() bool {
	return l == nil || l.TLS.EnableTLS == nil || *l.TLS.EnableTLS
}

// RequiresClientCertificate reports whether a caller has to present one. Mutual
// TLS is meaningless without serving TLS, so disabling the serving disables this
// too rather than leaving the two to contradict each other.
func (l *LocalControlPlane) RequiresClientCertificate() bool {
	if !l.ServesTLS() {
		return false
	}
	return l == nil || l.TLS.EnableMutualTLS == nil || *l.TLS.EnableMutualTLS
}

// TLSMinVersion is the management API's lowest accepted TLS version, with the
// default applied.
func (l *LocalControlPlane) TLSMinVersion() ControlPlaneTLSVersion {
	if l == nil || l.TLS.MinVersion == "" {
		return ControlPlaneTLS13
	}
	return l.TLS.MinVersion
}

// ControlPlanePeerExposure is the Service type that publishes the management
// API to another site.
// +kubebuilder:validation:Enum=LoadBalancer;NodePort
type ControlPlanePeerExposure string

const (
	// ControlPlanePeerExposureLoadBalancer publishes the API on the address a
	// load-balancer implementation assigns to the Service.
	ControlPlanePeerExposureLoadBalancer ControlPlanePeerExposure = "LoadBalancer"

	// ControlPlanePeerExposureNodePort publishes the API on a node port of every
	// node. The address the other site uses is then advertisedAddress.
	ControlPlanePeerExposureNodePort ControlPlanePeerExposure = "NodePort"
)

// DefaultPeerAPIPort is the port the peer API is published on when port is
// unset.
const DefaultPeerAPIPort int32 = 15000

// ControlPlanePeerAPI publishes the management API to the control plane of
// another site, which calls it to replicate volumes between the two sites.
// +kubebuilder:validation:XValidation:rule="!has(self.expose) || self.expose != 'NodePort' || has(self.advertisedAddress)",message="peerAPI.advertisedAddress is required with expose NodePort: a node port has no address of its own to report"
type ControlPlanePeerAPI struct {
	// Expose is how the API is published. LoadBalancer needs a load-balancer
	// implementation in the cluster. NodePort publishes it on a port of every
	// node and needs advertisedAddress. Unset is LoadBalancer.
	// +kubebuilder:default=LoadBalancer
	// +optional
	Expose ControlPlanePeerExposure `json:"expose,omitempty"`

	// Port is the load balancer's port. It cannot be 5000, the port every
	// storage node's own API listens on: a load balancer that publishes its port
	// on the nodes would take those calls. Ignored with NodePort, where the
	// cluster assigns the port. Unset is 15000.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:validation:XValidation:rule="self != 5000",message="peerAPI.port cannot be 5000, the port of the storage nodes' own API"
	// +optional
	Port *int32 `json:"port,omitempty"`

	// AdvertisedAddress is the host, or host:port, the other site connects to,
	// when it is not the load balancer's own address: behind NAT, under a DNS
	// name, or with NodePort. Without a port, the published port is added. The
	// host is also added to the management API's certificate.
	// +kubebuilder:validation:MaxLength=261
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9.-]+(:[0-9]{1,5})?$`
	// +optional
	AdvertisedAddress string `json:"advertisedAddress,omitempty"`
}

// PeerPort is Port with its default applied.
func (p *ControlPlanePeerAPI) PeerPort() int32 {
	if p == nil || p.Port == nil {
		return DefaultPeerAPIPort
	}
	return *p.Port
}

// PeerExposure is Expose with its default applied.
func (p *ControlPlanePeerAPI) PeerExposure() ControlPlanePeerExposure {
	if p == nil || p.Expose == "" {
		return ControlPlanePeerExposureLoadBalancer
	}
	return p.Expose
}

// ControlPlanePeerAPIStatus is where another site reaches the management API.
type ControlPlanePeerAPIStatus struct {
	// Endpoint is the URL another site's control plane calls, such as
	// https://203.0.113.7:15000. Empty until the address is known.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// Message says why Endpoint is empty. Empty when it is set.
	// +optional
	Message string `json:"message,omitempty"`

	// TrustedPeerCAs is the number of other sites' certificate authorities the
	// management API accepts client certificates from: one for each distinct
	// "ca.crt" in the credentials Secrets of the ReplicationPairs naming a peer.
	// It stays zero without mutual TLS, which asks no client for a certificate.
	// +optional
	TrustedPeerCAs int32 `json:"trustedPeerCAs,omitempty"`
}

// LocalControlPlane is a control plane this cluster hosts, installed and owned
// by the operator. Its objects carry a controller reference to the ControlPlane,
// so the ownership spine starts at a real edge rather than at a Helm release.
// +kubebuilder:validation:XValidation:rule="(has(self.foundationDB) && has(self.foundationDB.storageClassName)) == (has(oldSelf.foundationDB) && has(oldSelf.foundationDB.storageClassName)) && (!(has(self.foundationDB) && has(self.foundationDB.storageClassName)) || self.foundationDB.storageClassName == oldSelf.foundationDB.storageClassName)",message="spec.source.local.foundationDB.storageClassName is immutable: it is in the claim templates of the control plane's StatefulSets, which the API server refuses to change, so a new class would fail every later apply"
type LocalControlPlane struct {
	// Image is the management API and control-plane image.
	// Any registry is accepted, mirrors included, as long as the value is a
	// well-formed reference carrying a tag, a digest, or both. Digest pinning
	// (@sha256:...) is recommended.
	//
	// It is set when the ControlPlane is created. Afterward, the operator writes
	// it: a ControlPlaneOps of action Upgrade, which checks the control plane is
	// Available and drains before it applies the image, or the chart's
	// bootstrap apply of a changed image value. An edit by anyone else would
	// skip that check and that drain, so it is refused.
	// +kubebuilder:validation:Required
	// +simplyblock:operatorManaged
	Image crdtypes.ImageReference `json:"image"`

	// ImagePullPolicy controls when that image is pulled.
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	// +kubebuilder:default=IfNotPresent
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// FoundationDB sizes the FoundationDB the management API stores its state in.
	// +optional
	FoundationDB *FoundationDBSpec `json:"foundationDB,omitempty"`

	// LocalStorage configures the control plane's own storage driver, which
	// serves the control plane's volumes where the platform provides no
	// block-storage driver. It is consulted only while the class in use is
	// simplyblock-controlplane-storage.
	// +optional
	LocalStorage *ControlPlaneLocalStorage `json:"localStorage,omitempty"`

	// Replicas is the number of management API instances. Two is what the chart
	// ships and what the phases assume: a single instance makes Degraded
	// unreachable for this component and every restart an outage.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=2
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Resources sets requests and limits for the management API pods.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Tolerations are applied to every pod the operator installs for the control
	// plane.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// NodeSelector pins every pod the operator installs for the control plane.
	// It is a selector rather than an affinity term because that is what the
	// chart it replaces took, and a deployment migrating off the chart has the
	// value already written down.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// TLS is how this control plane serves and what it asks of its callers.
	//
	// The block is defaulted to its own zero value rather than left absent, so
	// that the field defaults inside it are applied to an object that does not
	// mention TLS at all.
	//
	// Its serving and mutual decisions cannot change once the object
	// exists. The database and every storage node are built with them, so
	// turning TLS off on a live control plane leaves peers that still demand it
	// and callers that no longer present anything. Changing them means
	// recreating the control plane, which deletes the FoundationDB behind it.
	// MinVersion is exempt: it only restarts the management API.
	// +kubebuilder:default={}
	// +optional
	TLS ControlPlaneTLS `json:"tls,omitempty"`

	// PeerAPI publishes the management API to the control plane of another
	// site, for replication between two sites that each run their own. Absent,
	// the API is reachable inside this cluster only.
	// +optional
	PeerAPI *ControlPlanePeerAPI `json:"peerAPI,omitempty"`

	// AdminTokenSecretRef names a Secret in this namespace holding a static
	// admin bearer token this control plane accepts, under the `token` key, in
	// addition to this deployment's own Kubernetes identity
	// (SB_K8S_ADMIN_SERVICE_ACCOUNTS). It is what lets a cluster this control
	// plane manages remotely (spec.source.managed there,
	// ManagedControlPlane.CredentialsSecretRef naming the same value)
	// authenticate a CreateCluster call, since a Kubernetes TokenReview can
	// never cross a cluster boundary.
	//
	// The Secret is projected into the management API container's environment
	// with secretKeyRef, so this operator never itself reads the plaintext.
	// Absent grants no credential beyond the operator's own service account.
	// +optional
	AdminTokenSecretRef *corev1.LocalObjectReference `json:"adminTokenSecretRef,omitempty"`
	// Observability connects this control plane to the monitoring stack
	// installed beside it: Graylog, Grafana, and OpenSearch. Absent leaves
	// monitoring off.
	// +optional
	Observability *ControlPlaneObservability `json:"observability,omitempty"`

	// Alerting configures the Alertmanager that receives the alerts the
	// control plane's Prometheus evaluates. It runs whenever that Prometheus
	// does. Absent runs it with the default configuration, which groups and
	// deduplicates the alerts but delivers them to no receiver.
	// +optional
	Alerting *ControlPlaneAlerting `json:"alerting,omitempty"`

	// Prerequisites says which cluster add-ons the operator installs when the
	// cluster lacks them. One left false is checked for and never installed.
	// +kubebuilder:default={}
	// +optional
	Prerequisites ControlPlanePrerequisites `json:"prerequisites,omitempty"`

	// EKSRoleARN is the IAM role this control plane's pods and every
	// StorageCluster's storage-node pods in this namespace assume, through a
	// service account annotated with it (eks.amazonaws.com/role-arn). Amazon
	// EKS's pod-identity webhook reads that annotation and injects the
	// credentials the AWS SDK's default provider chain picks up from there,
	// which is what lets a StorageCluster's backup.credentials name
	// ProviderChain on EKS.
	//
	// Left unset, the service accounts this operator creates carry no such
	// annotation, which is correct off Amazon EKS and on an EKS cluster whose
	// pods authenticate another way.
	//
	// The webhook injects the role when a pod is admitted, so a changed role
	// reaches only new pods. The control plane's own workloads roll out on
	// the change. Storage-node pods are not restarted, since a restart
	// interrupts the data path: each StorageCluster records an EKSRoleChanged
	// event, and a StorageClusterOps rolling restart applies the new role.
	// +kubebuilder:validation:Pattern=`^arn:aws[a-zA-Z0-9-]*:iam::[0-9]{12}:role/.+$`
	// +optional
	EKSRoleARN string `json:"eksRoleARN,omitempty"`
}

// ControlPlanePrerequisites lists the add-ons a control plane needs before
// installing. Each is detected first and installed only when it is missing and
// its flag is on; with the flag off, a missing add-on holds the install.
// Installed add-ons are cluster-wide and outlive the ControlPlane.
type ControlPlanePrerequisites struct {
	// InstallFoundationDBCRDs applies the apps.foundationdb.org CRDs when
	// apps.foundationdb.org/v1beta2 is not served. Unset is on.
	// +kubebuilder:default=true
	// +optional
	InstallFoundationDBCRDs *bool `json:"installFoundationDBCRDs,omitempty"`

	// InstallCertManager installs cert-manager when cert-manager.io/v1 is not
	// served. It is consulted only when the control plane serves TLS issued by
	// cert-manager. Unset is on.
	// +kubebuilder:default=true
	// +optional
	InstallCertManager *bool `json:"installCertManager,omitempty"`

	// InstallLocalPathProvisioner is deprecated. The operator no longer
	// installs local-path-provisioner. While this is on, it keeps upgrading one
	// it installed earlier for as long as a PersistentVolume of
	// rancher.io/local-path exists. Off, it leaves an existing one alone. Unset
	// is on.
	// +kubebuilder:default=true
	// +optional
	InstallLocalPathProvisioner *bool `json:"installLocalPathProvisioner,omitempty"`

	// InstallSnapshotController installs the CSI snapshot CRDs and
	// snapshot-controller when snapshot.storage.k8s.io/v1 is not served. Unset
	// is on.
	// +kubebuilder:default=true
	// +optional
	InstallSnapshotController *bool `json:"installSnapshotController,omitempty"`

	// InstallEBSCSIDriver installs the AWS EBS CSI driver on Amazon EKS when
	// the cluster has no CSIDriver ebs.csi.aws.com, neither the EKS add-on nor
	// a driver installed some other way. It is consulted only on EKS, and only
	// while the control plane's volumes name no StorageClass. The node role, or
	// the role in eksRoleARN, needs the AWS managed policy
	// AmazonEBSCSIDriverPolicy. Unset is on.
	// +kubebuilder:default=true
	// +optional
	InstallEBSCSIDriver *bool `json:"installEBSCSIDriver,omitempty"`

	// InstallEBSStorageClass creates the gp3 StorageClass simplyblock-gp3 on
	// Amazon EKS when no StorageClass of the EBS CSI driver provisions gp3
	// volumes. An existing one, under any name, is used instead. The class is
	// made the default only when the cluster has no default class. Unset is on.
	// +kubebuilder:default=true
	// +optional
	InstallEBSStorageClass *bool `json:"installEBSStorageClass,omitempty"`

	// InstallPrometheusOperator installs the prometheus-operator and its CRDs
	// when monitoring.coreos.com/v1 is not served. The control plane's
	// Prometheus runs through it. A missing one does not hold the install; the
	// control plane then runs without Prometheus. Unset is on.
	// +kubebuilder:default=true
	// +optional
	InstallPrometheusOperator *bool `json:"installPrometheusOperator,omitempty"`
}

// on reads a defaulted-true flag, treating unset as true.
func on(b *bool) bool { return b == nil || *b }

// InstallsFoundationDBCRDs reports whether missing FoundationDB CRDs are installed.
func (p ControlPlanePrerequisites) InstallsFoundationDBCRDs() bool {
	return on(p.InstallFoundationDBCRDs)
}

// InstallsCertManager reports whether a missing cert-manager is installed.
func (p ControlPlanePrerequisites) InstallsCertManager() bool { return on(p.InstallCertManager) }

// InstallsLocalPathProvisioner reports whether a missing local-path-provisioner is installed.
func (p ControlPlanePrerequisites) InstallsLocalPathProvisioner() bool {
	return on(p.InstallLocalPathProvisioner)
}

// InstallsSnapshotController reports whether a missing snapshot controller is installed.
func (p ControlPlanePrerequisites) InstallsSnapshotController() bool {
	return on(p.InstallSnapshotController)
}

// InstallsEBSCSIDriver reports whether a missing EBS CSI driver is installed on EKS.
func (p ControlPlanePrerequisites) InstallsEBSCSIDriver() bool { return on(p.InstallEBSCSIDriver) }

// InstallsEBSStorageClass reports whether a missing gp3 StorageClass is created on EKS.
func (p ControlPlanePrerequisites) InstallsEBSStorageClass() bool {
	return on(p.InstallEBSStorageClass)
}

// InstallsPrometheusOperator reports whether a missing prometheus-operator is installed.
func (p ControlPlanePrerequisites) InstallsPrometheusOperator() bool {
	return on(p.InstallPrometheusOperator)
}

// NeedsCertManager reports whether this control plane's TLS needs cert-manager
// installed. cert-manager is the only issuer, so this is ServesTLS.
func (l *LocalControlPlane) NeedsCertManager() bool {
	return l.ServesTLS()
}

// ControlPlaneLocalStorage configures the driver behind
// simplyblock-controlplane-storage.
type ControlPlaneLocalStorage struct {
	// ReservePercent is the share of each node's root filesystem that volumes
	// of simplyblock-controlplane-storage never take, so the kubelet's
	// eviction threshold is not reached by them. A change applies to the
	// capacity published and the volumes created from then on. Unset is 15.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=90
	// +kubebuilder:default=15
	// +optional
	ReservePercent *int32 `json:"reservePercent,omitempty"`

	// Encryption encrypts the volumes of simplyblock-controlplane-storage
	// created from then on with LUKS2, each under its own key wrapped by a
	// key-encryption key. Unset leaves new volumes unencrypted. A change
	// never converts an existing volume, and an encrypted volume stays
	// readable after the block is removed.
	// +optional
	Encryption *ControlPlaneLocalStorageEncryption `json:"encryption,omitempty"`
}

// ControlPlaneKeyStore is where the key-encryption key of the control plane's
// encrypted volumes is kept.
// +kubebuilder:validation:Enum=Secret;KMIP
type ControlPlaneKeyStore string

const (
	// ControlPlaneKeyStoreSecret keeps the key-encryption key in the Secret
	// simplyblock-controlplane-storage-kek in the control plane's namespace,
	// which the operator creates and never deletes.
	ControlPlaneKeyStoreSecret ControlPlaneKeyStore = "Secret"
	// ControlPlaneKeyStoreKMIP keeps the key-encryption key on a KMIP server,
	// which wraps and unwraps every volume key itself.
	ControlPlaneKeyStoreKMIP ControlPlaneKeyStore = "KMIP"
)

// ControlPlaneKMIPKeyStore configures the KMIP key store.
type ControlPlaneKMIPKeyStore struct {
	// Endpoint is the KMIP server, host:port, for example
	// kmip.example.com:5696. An IPv6 address is written in brackets, as in
	// [2001:db8::1]:5696. The port is 1 to 65535.
	// +kubebuilder:validation:Pattern=`^([a-zA-Z0-9.-]+|\[[0-9a-fA-F:.]+\]):([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$`
	// +kubebuilder:validation:Required
	Endpoint string `json:"endpoint"`

	// KeyName is the KMIP Name of the key-encryption key: an active AES-256
	// key the administrator creates on the server, and rotates by rekeying
	// it. The operator never creates it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:default=simplyblock-controlplane-storage
	// +optional
	KeyName string `json:"keyName,omitempty"`

	// CredentialsSecretRef names a Secret in this namespace holding the
	// plugin's client certificate as tls.crt and tls.key, and optionally the
	// server's CA as ca.crt. A renewed certificate is used without a restart.
	// +kubebuilder:validation:XValidation:rule="size(self.name) > 0",message="credentialsSecretRef needs the name of a Secret"
	// +kubebuilder:validation:Required
	CredentialsSecretRef corev1.LocalObjectReference `json:"credentialsSecretRef"`

	// KeyExchange is the TLS key exchange with the KMIP server, whose
	// connection carries the volume keys. PostQuantumPreferred offers
	// X25519MLKEM768 and accepts a classical exchange, PostQuantumRequired
	// refuses one.
	// +kubebuilder:default=PostQuantumPreferred
	// +optional
	KeyExchange ControlPlaneKMIPKeyExchange `json:"keyExchange,omitempty"`
}

// ControlPlaneKMIPKeyExchange is how the plugin agrees TLS keys with the KMIP
// server.
// +kubebuilder:validation:Enum=PostQuantumPreferred;PostQuantumRequired
type ControlPlaneKMIPKeyExchange string

const (
	// ControlPlaneKMIPKeyExchangePostQuantumPreferred offers X25519MLKEM768
	// first and accepts a classical exchange, reported once with the Warning
	// event ControlPlaneKMSKeyExchangeClassical on the node.
	ControlPlaneKMIPKeyExchangePostQuantumPreferred ControlPlaneKMIPKeyExchange = "PostQuantumPreferred"
	// ControlPlaneKMIPKeyExchangePostQuantumRequired offers X25519MLKEM768
	// alone, over TLS 1.3, and refuses a server without it.
	ControlPlaneKMIPKeyExchangePostQuantumRequired ControlPlaneKMIPKeyExchange = "PostQuantumRequired"
)

// ControlPlaneLocalStorageEncryption configures the encryption of the control
// plane's volumes.
// +kubebuilder:validation:XValidation:rule="self.keyStore != 'KMIP' || has(self.kmip)",message="keyStore KMIP needs the kmip block"
type ControlPlaneLocalStorageEncryption struct {
	// KeyStore keeps the key-encryption key of the volumes created from
	// then on. Secret keeps it in a Secret, which is protected at rest only
	// as far as the API server encrypts Secrets in etcd. KMIP keeps it on the
	// KMIP server kmip names.
	// +kubebuilder:validation:Required
	KeyStore ControlPlaneKeyStore `json:"keyStore"`

	// KMIP configures the KMIP key store. Required while keyStore is KMIP,
	// and kept while volumes it wrapped exist, because they cannot stage
	// without it.
	// +optional
	KMIP *ControlPlaneKMIPKeyStore `json:"kmip,omitempty"`

	// RecoveryKey is the public half of a recovery key, in base64, as
	// "simplyblock-recovery keygen" prints it. Every volume key is
	// also wrapped under it, so a volume whose key-encryption key is lost is
	// recovered with the private half. Removing it keeps the copies that
	// exist, and replacing it replaces them.
	// It is the 1216 bytes of an MLKEM768-X25519 public key, 1624 characters.
	// +kubebuilder:validation:MinLength=1624
	// +kubebuilder:validation:MaxLength=1624
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9+/]+==$`
	// +optional
	RecoveryKey string `json:"recoveryKey,omitempty"`
}

// DefaultReservePercent is ReservePercent when it is unset: the kubelet's
// default nodefs eviction threshold of 10%, plus five points for logs, images,
// and the system.
const DefaultReservePercent int32 = 15

// ReservePercentOrDefault is the reserve in effect, DefaultReservePercent when
// nothing sets it.
func (l *ControlPlaneLocalStorage) ReservePercentOrDefault() int32 {
	if l == nil || l.ReservePercent == nil {
		return DefaultReservePercent
	}
	return *l.ReservePercent
}

// ControlPlaneLocalStorageStatus is the state of the control plane's volumes on
// simplyblock-controlplane-storage, derived from their PersistentVolumes on
// every pass.
type ControlPlaneLocalStorageStatus struct {
	// UnboundedNodes lists, sorted, every node holding at least one of the
	// control plane's volumes with Directory backing: a directory whose size
	// nothing enforces, because the node provided no loop devices when the
	// volume was created. Empty when every volume is a loop file.
	// +listType=set
	// +optional
	UnboundedNodes []string `json:"unboundedNodes,omitempty"`
}

// ControlPlaneObservability is whether the control plane provisions the
// monitoring stack, and the credential it does that with.
//
// The control plane provisions it once, when the first storage cluster is
// created: it opens the Graylog input the log collector ships to, creates the
// Grafana user every cluster's dashboards use, and widens the OpenSearch result
// window. It records the decision with the deployment, so enabling monitoring
// after the first cluster exists sets the environment but does not provision
// anything.
// +kubebuilder:validation:XValidation:rule="!has(self.secretRef) || (has(self.secretRef.name) && size(self.secretRef.name) > 0)",message="secretRef.name must not be empty: a pod reading a Secret with no name does not start"
// +kubebuilder:validation:XValidation:rule="!has(self.enableMonitoring) || !self.enableMonitoring || has(self.secretRef)",message="enableMonitoring requires secretRef: the control plane cannot provision the monitoring stack without its admin password"
type ControlPlaneObservability struct {
	// EnableMonitoring provisions the monitoring stack when the first storage
	// cluster is created. Unset is off.
	// +optional
	EnableMonitoring bool `json:"enableMonitoring,omitempty"`

	// SecretRef names a Secret in this namespace holding the monitoring stack's
	// admin password under the key MONITORING_SECRET. Required when
	// EnableMonitoring is set, and its name must not be empty. A pod naming a
	// Secret that does not exist does not start.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`
}

// ControlPlaneAlerting is where the Alertmanager sends what Prometheus fires.
//
// Receivers are the usual way: each one names a channel, and the operator
// writes the AlertmanagerConfig that delivers to it. ConfigSecretRef replaces
// the whole configuration instead. Either way, the prometheus-operator also
// merges in every AlertmanagerConfig in this namespace labelled
// storage.simplyblock.io/alertmanager=simplyblock, which is how a channel the
// receivers do not offer is added.
// +kubebuilder:validation:XValidation:rule="!has(self.configSecretRef) || (has(self.configSecretRef.name) && size(self.configSecretRef.name) > 0)",message="configSecretRef.name must not be empty"
type ControlPlaneAlerting struct {
	// ConfigSecretRef names a Secret in this namespace holding a complete
	// Alertmanager configuration under the key alertmanager.yaml. It replaces
	// the default configuration, including its grouping and inhibition rules.
	// +optional
	ConfigSecretRef *corev1.LocalObjectReference `json:"configSecretRef,omitempty"`

	// Receivers are the channels the alerts are delivered to: Slack, Microsoft
	// Teams, email, PagerDuty, or a webhook. Every receiver gets every alert of
	// its severities, so two receivers both get an alert both match. Absent
	// delivers nowhere unless an AlertmanagerConfig or ConfigSecretRef does.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Receivers []AlertReceiver `json:"receivers,omitempty"`
}

// AlertReceiver is one channel alerts are delivered to. Exactly one of slack,
// msteams, email, pagerduty and webhook is set. Credentials, webhook URLs
// included, are read from Secrets in this namespace, never written here.
// +kubebuilder:validation:XValidation:rule="[has(self.slack), has(self.msteams), has(self.email), has(self.pagerduty), has(self.webhook)].filter(x, x).size() == 1",message="a receiver sets exactly one of slack, msteams, email, pagerduty and webhook"
type AlertReceiver struct {
	// Name identifies the receiver. The operator names the receiver's
	// AlertmanagerConfig simplyblock-alerts-<name>.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Severities are the alert severities delivered to this receiver. Absent
	// delivers both.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Enum=critical;warning
	Severities []string `json:"severities,omitempty"`

	// SendResolved also notifies when an alert stops firing. Absent sends it.
	// +optional
	SendResolved *bool `json:"sendResolved,omitempty"`

	// Slack posts to a Slack channel through an incoming webhook.
	// +optional
	Slack *SlackAlertReceiver `json:"slack,omitempty"`

	// MSTeams posts to a Microsoft Teams channel through a Workflows webhook
	// (Power Automate), which takes adaptive cards. Office 365 connector
	// webhooks, which Microsoft retired, are not supported.
	// +optional
	MSTeams *MSTeamsAlertReceiver `json:"msteams,omitempty"`

	// Email sends mail through an SMTP server.
	// +optional
	Email *EmailAlertReceiver `json:"email,omitempty"`

	// PagerDuty opens incidents through the Events API v2.
	// +optional
	PagerDuty *PagerDutyAlertReceiver `json:"pagerduty,omitempty"`

	// Webhook posts the Alertmanager's JSON payload to a URL.
	// +optional
	Webhook *WebhookAlertReceiver `json:"webhook,omitempty"`
}

// AlertSecretKeyRef is one key of a Secret in the ControlPlane's namespace.
type AlertSecretKeyRef struct {
	// Name is the Secret's name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Key is the key in the Secret's data.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// SlackAlertReceiver is a Slack incoming webhook.
type SlackAlertReceiver struct {
	// WebhookURL is the Secret key holding the incoming webhook's URL.
	WebhookURL AlertSecretKeyRef `json:"webhookURL"`
	// Channel overrides the webhook's default channel, as #channel or @user.
	// +optional
	Channel string `json:"channel,omitempty"`
}

// MSTeamsAlertReceiver is a Microsoft Teams Workflows webhook.
type MSTeamsAlertReceiver struct {
	// WebhookURL is the Secret key holding the workflow's webhook URL.
	WebhookURL AlertSecretKeyRef `json:"webhookURL"`
}

// EmailAlertReceiver is mail through an SMTP server.
type EmailAlertReceiver struct {
	// To is the address, or the comma-separated addresses, mail goes to.
	// +kubebuilder:validation:MinLength=1
	To string `json:"to"`
	// From is the sender's address.
	// +kubebuilder:validation:MinLength=1
	From string `json:"from"`
	// Smarthost is the SMTP server as host:port.
	// +kubebuilder:validation:Pattern=`^[^:\s]+:[0-9]+$`
	Smarthost string `json:"smarthost"`
	// AuthUsername is the SMTP user. Absent sends without authenticating.
	// +optional
	AuthUsername string `json:"authUsername,omitempty"`
	// AuthPassword is the Secret key holding the SMTP user's password.
	// +optional
	AuthPassword *AlertSecretKeyRef `json:"authPassword,omitempty"`
	// RequireTLS refuses a server that does not offer STARTTLS. Absent requires it.
	// +optional
	RequireTLS *bool `json:"requireTLS,omitempty"`
}

// PagerDutyAlertReceiver is a PagerDuty Events API v2 integration.
type PagerDutyAlertReceiver struct {
	// RoutingKey is the Secret key holding the integration's routing key.
	RoutingKey AlertSecretKeyRef `json:"routingKey"`
}

// WebhookAlertReceiver is any HTTP endpoint that takes the Alertmanager's
// webhook payload.
type WebhookAlertReceiver struct {
	// URL is the Secret key holding the URL to post to. It is a Secret because
	// such URLs commonly carry a token.
	URL AlertSecretKeyRef `json:"url"`
}

// AlertmanagerConfigSecret is the Secret holding the Alertmanager's own
// configuration, or "" for the default one the operator writes.
func (l *LocalControlPlane) AlertmanagerConfigSecret() string {
	if l == nil || l.Alerting == nil || l.Alerting.ConfigSecretRef == nil {
		return ""
	}
	return l.Alerting.ConfigSecretRef.Name
}

// AlertReceivers are the receivers the operator writes AlertmanagerConfigs for.
func (l *LocalControlPlane) AlertReceivers() []AlertReceiver {
	if l == nil || l.Alerting == nil {
		return nil
	}
	return l.Alerting.Receivers
}

// MonitoringEnabled reports whether the control plane is to provision the
// monitoring stack.
func (l *LocalControlPlane) MonitoringEnabled() bool {
	return l != nil && l.Observability != nil && l.Observability.EnableMonitoring
}

// MonitoringSecretRef is the Secret holding the monitoring stack's admin
// password, or nil when none is named.
func (l *LocalControlPlane) MonitoringSecretRef() *corev1.LocalObjectReference {
	if l == nil || l.Observability == nil {
		return nil
	}
	return l.Observability.SecretRef
}

// ManagedControlPlane is a control plane somewhere else, which this cluster's
// storage is managed by rather than hosting. The operator installs nothing and
// owns nothing here: it resolves the endpoint, probes it, and reports.
//
// The word is about what manages the storage clusters rather than about who
// runs the operator. A deployment in this mode registers its clusters with a
// control plane it does not host, so the fleet is administered from there.
type ManagedControlPlane struct {
	// Endpoint is the management API's base URL. It is validated against the
	// same outbound-URL guard every other outbound endpoint in this group uses,
	// so a loopback or link-local address is rejected.
	// +kubebuilder:validation:Pattern=`^https?://[a-zA-Z0-9.-]+(:[0-9]{1,5})?(/.*)?$`
	// +kubebuilder:validation:Required
	Endpoint string `json:"endpoint"`

	// CredentialsSecretRef names a Secret in this namespace holding the bearer
	// token the operator authenticates with. It is a reference rather than a
	// field because a token in a spec is a token in every `kubectl get -o yaml`.
	//
	// Absent means the endpoint is reached without one, which is the in-cluster
	// case: a control plane the Helm chart installed answers on a ClusterIP
	// Service in this namespace and does not require a token for the readiness
	// read. Naming a Secret that does not exist stays an error, because naming
	// one is a statement that the control plane needs it.
	// +optional
	CredentialsSecretRef *corev1.LocalObjectReference `json:"credentialsSecretRef,omitempty"`

	// CABundleSecretRef names a Secret holding the CA certificate the endpoint
	// is verified against. Absent means the system trust store.
	// +optional
	CABundleSecretRef *corev1.LocalObjectReference `json:"caBundleSecretRef,omitempty"`

	// StorageNodeImage is the storage-node image a StorageCluster on this
	// Kubernetes cluster defaults to when its own spec.storageNodes.image is
	// unset. A local control plane's own spec.source.local.image doubles as
	// this default (StorageNodeWorkloadReconciler.image), because a
	// self-hosted deployment's control plane and its storage nodes are one
	// release. A managed one is a different Kubernetes cluster's install and
	// says nothing about what this cluster's storage nodes should run, so
	// there is no equivalent to fall back to without this field -- every
	// StorageCluster on a managed deployment must get an image from here or
	// from its own spec.
	// +optional
	StorageNodeImage crdtypes.ImageReference `json:"storageNodeImage,omitempty"`
}

// ControlPlaneSource selects whether this cluster hosts its control plane or is
// managed by one elsewhere. Exactly one member is set, which is what makes the
// two modes siblings rather than two unrelated top-level fields.
//
// Which member it is cannot change afterward, while the members themselves stay
// editable: changing spec.source.local.image is what a ControlPlaneOps upgrade
// performs, so the image is operator-managed rather than frozen.
// +kubebuilder:validation:XValidation:rule="(has(self.local) ? 1 : 0) + (has(self.managed) ? 1 : 0) == 1",message="set exactly one of local or managed"
// +kubebuilder:validation:XValidation:rule="has(self.local) == has(oldSelf.local) && has(self.managed) == has(oldSelf.managed)",message="spec.source is immutable: a control plane the operator installed and one it did not are different deployments, and the clusters and their volumes live in the FoundationDB behind the old one"
type ControlPlaneSource struct {
	// Local is a control plane the operator installs.
	// +optional
	Local *LocalControlPlane `json:"local,omitempty"`

	// Managed is a control plane that already exists.
	// +optional
	Managed *ManagedControlPlane `json:"managed,omitempty"`
}

// ControlPlaneSpec is the desired state of the simplyblock control plane for one
// namespace.
type ControlPlaneSpec struct {
	// Source selects whether this cluster hosts its control plane or is managed
	// by one elsewhere. Switching a live deployment between the two is not a
	// reconfiguration, because the clusters and their volumes live in the
	// FoundationDB behind the old one, so which mode is chosen is frozen at
	// creation. What is inside the chosen mode stays editable.
	//
	// Both rules are declared on ControlPlaneSource rather than here. See the
	// type for why.
	// +kubebuilder:validation:Required
	Source ControlPlaneSource `json:"source"`
}

// ControlPlaneComponentStatus is one workload of a managed control plane and how
// much of it is running. The phase is the worst verdict across these and the
// readiness probe, and only an essential component at zero ready can make it
// Unavailable.
type ControlPlaneComponentStatus struct {
	// Name is the workload's name, as applied.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Desired is how many replicas the component should have. For the component
	// carrying its own operator it is that resource's own count, because a
	// FoundationDBCluster reports quorum rather than replicas.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Desired int32 `json:"desired"`

	// Ready is how many of them are.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Ready int32 `json:"ready"`

	// Essential states whether this component at zero ready makes the control
	// plane Unavailable rather than Degraded. It is decided by the operator
	// rather than by a user, and it is reported here so that a phase can be
	// explained.
	// +optional
	Essential bool `json:"essential,omitempty"`
}

// ControlPlaneStatus is the observed state of the control plane.
type ControlPlaneStatus struct {
	// Phase is the operator's own view of the control plane.
	// +optional
	Phase ControlPlanePhase `json:"phase,omitempty"`

	// Step is the position of the installation machine, and Installed once the
	// installation is complete. The rule repeats the ControlPlaneStep enum
	// because a marker cannot reach a field of the shared snapshot type.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['ApplyingStorage','AwaitingStorage','ApplyingFoundationDB','AwaitingFoundationDB','BuildingIndices','ApplyingAPI','AwaitingAPI','Installed']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// Endpoint is the resolved management API base URL, derived in the local
	// case and echoed in the managed one. It is what every controller in the
	// operator reads to reach the control plane, so that one object answers
	// where it is.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// Version is the version the management API reports.
	// +optional
	Version string `json:"version,omitempty"`

	// StorageClassName is the StorageClass the operator chose for the control
	// plane's volumes (FoundationDB and Prometheus) when
	// spec.source.local.foundationDB.storageClassName names none: the class of
	// the block-storage CSI driver the platform provides (a gp3 class on Amazon
	// EKS), and simplyblock-controlplane-storage where it provides none. It is
	// chosen once, before the database is first applied, and never changed
	// afterward, because the volumes cannot move to another class.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// LocalStorage is what the operator observes of the volumes the control
	// plane's own storage driver serves. Unset while the control plane uses
	// another class.
	// +optional
	LocalStorage *ControlPlaneLocalStorageStatus `json:"localStorage,omitempty"`

	// LastChecked is when the readiness probe last ran.
	// +optional
	LastChecked *metav1.Time `json:"lastChecked,omitempty"`

	// Components is the per-component readiness the phase is derived from, one
	// entry per workload the managed install applies. It is empty for a remote
	// control plane, which has no components the operator owns. Without it a
	// Degraded phase says that something is wrong and not what.
	// +optional
	// +listType=map
	// +listMapKey=name
	Components []ControlPlaneComponentStatus `json:"components,omitempty"`

	// PeerAPI is where another site reaches the management API. Set only while
	// spec.source.local.peerAPI publishes it.
	// +optional
	PeerAPI *ControlPlanePeerAPIStatus `json:"peerAPI,omitempty"`

	// ActiveOpsRef names the ControlPlaneOps currently allowed to act on this
	// control plane. Empty when none is running.
	// +optional
	ActiveOpsRef string `json:"activeOpsRef,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the control plane moves, and never a log. On a failed probe it is the
	// control plane's own error rather than a paraphrase of it.
	// +optional
	Message string `json:"message,omitempty"`

	// Conditions carry what the phase cannot: FoundationDBScaled is whether the
	// database runs the coordinator count and redundancy mode the spec asks
	// for, False with the reason while the FoundationDB operator carries a
	// change out or while the operator holds one it cannot hand over safely.
	// FaultTolerant is whether the control plane survives the loss of one
	// worker, False with what it cannot survive when it runs one coordinator
	// or one management API replica. They are empty for a remote control
	// plane, which the operator sizes nothing of.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// v1alpha2 is the storage version in the manifests this repository ships, which
// are the ones a fresh install applies. A cluster installed today stores this
// shape from the first write and never converts anything, so the conversion
// webhook is inert there and is not deployed.
//
// An upgrade of an existing cluster is the other path, and it does not take this
// value. The upgrade tool applies these same CRDs with storage held at v1alpha1,
// because a server-side apply overwrites the live storage version and moving it
// before the conversion webhook is serving breaks every write. It flips to
// v1alpha2 with the storage rewrite once the migration has run
// (design-api-upgrade.md §24, design-property-renames.md §3.8).
// +kubebuilder:storageversion
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=cp
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=".status.endpoint"
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=".status.version"
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// ControlPlane is the simplyblock control plane for one Kubernetes cluster:
// FoundationDB together with the management API, either installed by the
// operator or already existing. A Kubernetes cluster holds one, under any
// name, and it is the root of the ownership spine: nothing else in this API
// group reconciles meaningfully before it reports Available.
type ControlPlane struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Spec ControlPlaneSpec `json:"spec,omitempty"`

	// +optional
	Status ControlPlaneStatus `json:"status,omitempty"`
}

// Hub marks this version as the conversion hub for ControlPlane. It carries no
// behavior: its presence is what tells controller-runtime which version every
// other one converts through.
func (*ControlPlane) Hub() {}

// +kubebuilder:object:root=true

// ControlPlaneList contains a list of ControlPlane resources.
type ControlPlaneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ControlPlane `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ControlPlane{}, &ControlPlaneList{})
}
