// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// StorageCluster in the shape design-storagecluster.md Appendix A specifies:
// one simplyblock backend cluster, with its layout split from its policy and
// both split from what the control plane reports back.
//
// What moves against the registered v1alpha1 type is §12 of that document, and
// the conversion in api/v1alpha1/storagecluster_conversion.go is the whole of
// the translation. The headline changes are spec.maxHugePagesSize becoming
// spec.minHugePagesSize, spec.hashicorpVaultSettings regrouping under spec.kms,
// spec.backup gaining a bucket and losing the four fields that described how a
// copy is taken, the three bare `enabled` toggles becoming two spec-level
// `enable` fields and one removal, and status gaining a typed phase, a creation
// step, the control plane's task window, and observedGeneration.
//
// spec.storageNodes is the Kubernetes workload the cluster's nodes run as. Its
// type is design-storagenode.md Appendix C and it arrived with that kind's move
// to v1alpha2, which is what retired StorageNodeSet and left the DaemonSet, the
// Services, the certificates, and the per-node ConfigMap without an owner.

package v1alpha2

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/atlas/crdtypes"
	"github.com/simplyblock/atlas/statemachine"
)

// StorageClusterPhase is where the operator has got to with this cluster. The
// first two values are the operator's own creation path; the rest are its
// reading of the lifecycle status.status carries in the control plane's own
// spelling.
// +kubebuilder:validation:Enum=Pending;Creating;Provisioning;Activating;Online;Shrinking;Rebalancing;Degraded;Unavailable;Suspended
type StorageClusterPhase string

const (
	// StorageClusterPhasePending: the object exists and nothing has been
	// claimed for it yet.
	StorageClusterPhasePending StorageClusterPhase = "Pending"

	// StorageClusterPhaseCreating: the creation machine is running.
	StorageClusterPhaseCreating StorageClusterPhase = "Creating"

	// StorageClusterPhaseProvisioning: the cluster exists in the control plane
	// and is being built up — its first nodes are joining, or an expansion is
	// adding more. It is not serving and there is nothing wrong with it, which
	// is the distinction Unavailable cannot carry.
	StorageClusterPhaseProvisioning StorageClusterPhase = "Provisioning"

	// StorageClusterPhaseActivating: the control plane is activating the
	// cluster.
	//
	// It is a phase of its own rather than part of Provisioning because it is
	// not only the last step of a deployment: an expansion ends in one, and so
	// does recovering from a suspension, long after anything was being built.
	StorageClusterPhaseActivating StorageClusterPhase = "Activating"

	// StorageClusterPhaseOnline: the control plane reports the cluster active
	// and serving.
	StorageClusterPhaseOnline StorageClusterPhase = "Online"

	// StorageClusterPhaseShrinking: serving, and removing at least one of its
	// nodes. It replaces Rebalancing, Online, and Degraded for as long as the
	// control plane reports a removal in progress, because a removal moves the
	// departing node's data onto its peers and degrades the cluster while it
	// does, and the removal is the cause of both. It never replaces a phase
	// that is not serving.
	StorageClusterPhaseShrinking StorageClusterPhase = "Shrinking"

	// StorageClusterPhaseRebalancing: serving, and moving data between its
	// nodes or devices. It replaces Online and Degraded for as long as the
	// control plane reports a rebalance running, because a rebalance is what
	// makes most operations on the cluster unavailable and the phase is the one
	// column a watch shows. It never replaces a phase that is not serving.
	// status.status keeps the control plane's own word beside it, which is how
	// a rebalance on a degraded cluster is told from one on an active cluster.
	StorageClusterPhaseRebalancing StorageClusterPhase = "Rebalancing"

	// StorageClusterPhaseDegraded: serving, with less than the redundancy it
	// was built for.
	StorageClusterPhaseDegraded StorageClusterPhase = "Degraded"

	// StorageClusterPhaseUnavailable: not serving, and not because anybody
	// asked.
	//
	// It is what is left once the statuses that mean something has been asked
	// for are read as themselves, which is what keeps it worth reporting: a
	// cluster in this phase is one whose status this operator has no reading
	// for, rather than every cluster that is not currently serving.
	StorageClusterPhaseUnavailable StorageClusterPhase = "Unavailable"

	// StorageClusterPhaseSuspended: shut down deliberately, which is where a
	// Shutdown operation leaves it.
	StorageClusterPhaseSuspended StorageClusterPhase = "Suspended"
)

// StorageClusterStep is one step of the creation path. There is one graph
// rather than a MultiConfig, because an entity has no spec.action to key one
// on.
// +kubebuilder:validation:Enum=Claiming;CheckingControlPlane;ResolvingConfig;Creating;Adopting;Persisting
type StorageClusterStep string

const (
	StorageClusterStepClaiming             StorageClusterStep = "Claiming"
	StorageClusterStepCheckingControlPlane StorageClusterStep = "CheckingControlPlane"
	StorageClusterStepResolvingConfig      StorageClusterStep = "ResolvingConfig"
	StorageClusterStepCreating             StorageClusterStep = "Creating"
	StorageClusterStepAdopting             StorageClusterStep = "Adopting"
	StorageClusterStepPersisting           StorageClusterStep = "Persisting"
)

// StripeSpec is the erasure-coding layout: how many data chunks a stripe
// carries and how many parity chunks protect them.
//
// The pair is one of the seven schemes simplyblock supports, and the rule below
// is the same set the control plane holds in SUPPORTED_ERASURE_CODING_SCHEMES.
// It is stated here as well because the control plane's refusal arrives at the
// cluster create, which is several steps and — for a cluster a deployment config
// produced — one irreversible approval after the apply that stated the scheme.
//
// Each scheme also has a storage-node count below which it must not be used,
// which is ndcs+npcs nodes to place a stripe across plus one spare per tolerated
// failure to rebuild onto: 1 for 1+0, 3 for 1+1, 4 for 2+1, 6 for 4+1, 5 for
// 1+2, 6 for 2+2, and 8 for 4+2. That is not expressible here, because the nodes
// are objects of their own and a cluster is created before any of them exists.
// It is answered by the deployment config's validation, by its approval webhook,
// and by the cluster's activation gate.
// +kubebuilder:validation:XValidation:rule="[has(self.dataChunks) ? self.dataChunks : 1, has(self.parityChunks) ? self.parityChunks : 1] in [[1, 0], [1, 1], [2, 1], [4, 1], [1, 2], [2, 2], [4, 2]]",message="the erasure-coding scheme must be one of 1+0, 1+1, 2+1, 4+1, 1+2, 2+2, or 4+2, written as dataChunks+parityChunks, and an unstated half is 1"
type StripeSpec struct {
	// DataChunks is the number of data chunks per stripe (ndcs).
	// +kubebuilder:validation:Minimum=1
	// +optional
	DataChunks *int32 `json:"dataChunks,omitempty"`

	// ParityChunks is the number of parity chunks per stripe (npcs), and
	// therefore how many chunk losses a stripe survives.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ParityChunks *int32 `json:"parityChunks,omitempty"`
}

// CapacityThresholdSpec is one capacity alarm level, as a figure for used
// capacity and one for provisioned capacity.
type CapacityThresholdSpec struct {
	// Capacity is the used-capacity threshold.
	// +optional
	Capacity *int64 `json:"capacity,omitempty"`

	// ProvisionedCapacity is the provisioned-capacity threshold.
	// +optional
	ProvisionedCapacity *int64 `json:"provisionedCapacity,omitempty"`
}

// VaultKMS configures the HashiCorp Vault key store.
type VaultKMS struct {
	// Endpoint is the Vault endpoint, for example, https://vault.example.com:8200.
	// It must use HTTPS, because the control plane talks to Vault over TLS only
	// and refuses any other scheme. Rejected unless it resolves to an external
	// address.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z][a-zA-Z0-9+.-]*://[a-zA-Z0-9.-]+(:[0-9]{1,5})?(/.*)?$`
	// +kubebuilder:validation:XValidation:rule="self.startsWith('https://')",message="the Vault endpoint must use https://, for example https://vault.example.com:8200, because the control plane refuses any other scheme"
	// +kubebuilder:validation:Required
	Endpoint string `json:"endpoint"`
}

// KMIPKMS configures a KMIP-speaking key management appliance.
type KMIPKMS struct {
	// Endpoint is the KMIP server address, host:port, for example,
	// kmip.example.com:5696. Rejected unless it resolves to an external
	// address. No URL scheme: KMIP is a binary TTLV protocol over TLS, not
	// an HTTP API, so it has no scheme convention to validate against.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9.-]+:[0-9]{1,5}$`
	// +kubebuilder:validation:Required
	Endpoint string `json:"endpoint"`
}

// KMSSpec selects where the cluster stores volume encryption keys. It is a
// block with one member per provider so that the providers are siblings, which
// is what makes choosing between them expressible.
type KMSSpec struct {
	// Vault stores keys in HashiCorp Vault.
	// +optional
	Vault *VaultKMS `json:"vault,omitempty"`

	// KMIP stores keys in a KMIP-speaking appliance.
	// +optional
	KMIP *KMIPKMS `json:"kmip,omitempty"`
}

// BackupCredentialsSource selects how a backup store's credentials are
// obtained: a Secret holding a static access key and secret key, or the AWS
// SDK's default credential provider chain, which on Amazon EKS resolves
// through a service account's IAM role.
// +kubebuilder:validation:Enum=Secret;ProviderChain
type BackupCredentialsSource string

const (
	// BackupCredentialsSourceSecret reads a static access key and secret key
	// from the Secret SecretRef names.
	BackupCredentialsSourceSecret BackupCredentialsSource = "Secret"

	// BackupCredentialsSourceProviderChain names no Secret at all and
	// authenticates through the AWS SDK's default credential provider chain
	// instead: an EC2 instance profile, environment variables, or a
	// Kubernetes service account's IAM role (IRSA on Amazon EKS, OIDC
	// federation elsewhere).
	BackupCredentialsSourceProviderChain BackupCredentialsSource = "ProviderChain"
)

// BackupCredentials is how a backup store's endpoint is authenticated to.
// Source selects the method, and SecretRef is required for Secret and
// rejected for ProviderChain.
// +kubebuilder:validation:XValidation:rule="self.source != 'Secret' || has(self.secretRef)",message="source: Secret requires secretRef"
// +kubebuilder:validation:XValidation:rule="self.source != 'ProviderChain' || !has(self.secretRef)",message="source: ProviderChain forbids secretRef"
type BackupCredentials struct {
	// Source selects how credentials are obtained. Secret, the default, reads
	// a static access key and secret key from SecretRef. ProviderChain names
	// no Secret and authenticates through the AWS SDK's default credential
	// provider chain instead, which is how a cluster reaches its bucket with
	// no access key stored anywhere in Kubernetes.
	// +kubebuilder:validation:Required
	// +kubebuilder:default=Secret
	Source BackupCredentialsSource `json:"source"`

	// SecretRef names the Secret holding access_key_id and secret_access_key.
	// Required when source is Secret, and rejected when source is
	// ProviderChain.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`
}

// EffectiveCredentials resolves how a BackupStoreSpec's backups authenticate,
// accepting the deprecated CredentialsSecretRef beside the Credentials block
// it is replaced by. The second return is false only for a spec that set
// neither, which the XValidation rules on BackupStoreSpec refuse at admission:
// a cached or hand-built object carries no such guarantee.
func (b *BackupStoreSpec) EffectiveCredentials() (BackupCredentials, bool) {
	if b == nil {
		return BackupCredentials{}, false
	}
	if b.Credentials != nil {
		return *b.Credentials, true
	}
	if b.CredentialsSecretRef != nil && b.CredentialsSecretRef.Name != "" {
		return BackupCredentials{
			Source:    BackupCredentialsSourceSecret,
			SecretRef: b.CredentialsSecretRef,
		}, true
	}
	return BackupCredentials{}, false
}

// BackupStoreSpec is the S3 location a cluster's backups live in, and the
// credentials to reach it. It is a location and nothing else: how backups are
// taken and what they contain are the control plane's, and this block only says
// where they go. It is both the target copies are written to and the inventory
// the operator walks to produce StorageBackup objects.
//
// A cluster can be created without a store and given one later (the field's
// own +k8s:immutable marker enforces exactly that transition, once), and what
// changes when it is first set is which backups have objects, since the
// object set is derived from the location rather than accumulated.
//
// A ClusterDeploymentConfig's template embeds this type, and a draft takes any
// edit until it is approved, so the update rules are the
// StorageClusterSpec's rather than this type's.
// +kubebuilder:validation:XValidation:rule="has(self.credentialsSecretRef) || has(self.credentials)",message="one of credentials and the deprecated credentialsSecretRef must be set"
// +kubebuilder:validation:XValidation:rule="!(has(self.credentialsSecretRef) && has(self.credentials))",message="credentials and the deprecated credentialsSecretRef are exclusive"
type BackupStoreSpec struct {
	// Endpoint is the S3 endpoint, for example, https://s3.example.com.
	// +kubebuilder:validation:Pattern=`^https?://[a-zA-Z0-9.-]+(:[0-9]{1,5})?(/.*)?$`
	// +kubebuilder:validation:Required
	Endpoint string `json:"endpoint"`

	// Bucket is the bucket backups are written to and read from.
	// +kubebuilder:validation:Required
	Bucket string `json:"bucket"`

	// Region is the bucket's region, for endpoints that do not imply one.
	// +optional
	Region string `json:"region,omitempty"`

	// CredentialsSecretRef names the Secret holding the access key and the
	// secret key.
	//
	// Deprecated: set Credentials instead, with source: Secret and this same
	// name under secretRef. This field cannot express ProviderChain, so a
	// store that authenticates without a static key has to use Credentials.
	// Set exactly one of the two.
	// +optional
	CredentialsSecretRef *corev1.LocalObjectReference `json:"credentialsSecretRef,omitempty"`

	// Credentials is how this store's endpoint is authenticated to. Replaces
	// CredentialsSecretRef, which could only ever name a Secret. Set exactly
	// one of the two.
	// +optional
	Credentials *BackupCredentials `json:"credentials,omitempty"`
}

// StorageClusterDeviceClass is the class of backend storage a cluster is built
// out of. The values are the two classes simplyblock accepts, spelled as the
// standards that name them are.
// +kubebuilder:validation:Enum=NVMe;LogicalBlock
type StorageClusterDeviceClass string

const (
	// StorageClusterDeviceClassNVMe is a cluster whose nodes hand over NVMe
	// devices, named by PCI address.
	StorageClusterDeviceClassNVMe StorageClusterDeviceClass = "NVMe"

	// StorageClusterDeviceClassLogicalBlock is a cluster whose nodes hand over
	// logical block devices, named by path. The backend accepts them from 26.4.
	StorageClusterDeviceClassLogicalBlock StorageClusterDeviceClass = "LogicalBlock"
)

// BaselineStrategy selects how the per-node latency baseline, the denominator
// of the rebalancing deviation signal, is derived.
// +kubebuilder:validation:Enum=Benchmark;RollingWindow
type BaselineStrategy string

const (
	// BaselineStrategyBenchmark uses the one-shot fio measurement taken on a
	// fresh cluster and frozen on the node's status. It is simple and tends to
	// read too low, because an idle cluster is far faster than a loaded one and
	// every loaded node then shows a large deviation.
	BaselineStrategyBenchmark BaselineStrategy = "Benchmark"

	// BaselineStrategyRollingWindow derives the baseline from a rolling window
	// of the probe sidecar's latency series, using an outlier-rejecting
	// estimator. It reflects each node's recent operating latency rather than
	// an idle measurement, and is the default.
	BaselineStrategyRollingWindow BaselineStrategy = "RollingWindow"
)

// BaselineColdStartPolicy selects what happens to a node with fewer than
// BaselineMinSamples samples in the window: a freshly onboarded node, or one
// whose probe sidecar has just started.
// +kubebuilder:validation:Enum=Defer;PartialWindow
type BaselineColdStartPolicy string

const (
	// BaselineColdStartDefer omits an under-sampled node from the cycle: it is
	// neither a migration source nor a target until it has accumulated enough
	// samples, which avoids acting on a noisy baseline.
	BaselineColdStartDefer BaselineColdStartPolicy = "Defer"

	// BaselineColdStartPartialWindow computes the baseline from whatever
	// samples exist, accepting a noisier baseline early on so that rebalancing
	// engages sooner. It is the default.
	BaselineColdStartPartialWindow BaselineColdStartPolicy = "PartialWindow"
)

// DataRealignmentSettings tunes the post-migration control-plane data
// realignment, which re-aligns the control plane's internal structures to where
// volumes now are and restores the fault-tolerance and node-affinity guarantees
// a move invalidated.
//
// Whether it runs at all is StorageClusterSpec.DisableDataRealignment, a field
// of the spec rather than of this block: a toggle named for its subject repeats
// itself when the subject is also its parent.
type DataRealignmentSettings struct {
	// Interval is a floor on the spacing between realignment requests, and not
	// a ceiling on how long one takes: a realignment blocks every volume
	// migration for as long as the control plane needs, measured at tens of
	// minutes on a loaded cluster. The trigger annotation bypasses it. Defaults
	// to 10m.
	// +kubebuilder:default="10m"
	// +optional
	// +simplyblock:advanced
	Interval *metav1.Duration `json:"interval,omitempty"`

	// MinMoves is how many volume moves accumulate before a realignment is
	// requested. It defaults to 1, which makes migration and realignment
	// alternate, and is the field to raise in order to batch: a higher value
	// trades how promptly the structures are realigned for migration
	// throughput. The trigger annotation bypasses it.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	// +simplyblock:advanced
	MinMoves *int32 `json:"minMoves,omitempty"`
}

// VolumeMigrationSettings controls how volume migration and the post-migration
// realignment behave, not whether they happen. It is separate from
// VolumeAutoPlacementSettings because realignment applies to every volume move,
// whether it came from the auto-rebalancer, a manual migration, or a drain, so
// it cannot sit under the rebalancing policy that is only one of its three
// sources.
//
// There is no switch here. Migration cannot be turned off: a drain, a
// rebalance, and a device replacement are all performed by moving volumes.
type VolumeMigrationSettings struct {
	// RebalancerImage is the container image the migration path-validation Job
	// and the rebalancer's latency and baseline Jobs run. It must carry
	// nvme-cli, and for rebalancing also fio and jq.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	RebalancerImage *string `json:"rebalancerImage,omitempty"`

	// DataRealignment tunes the post-migration realignment.
	// +optional
	DataRealignment *DataRealignmentSettings `json:"dataRealignment,omitempty"`
}

// VolumeAutoPlacementSettings configures automatic, latency-driven volume
// rebalancing. Whether it runs at all is
// StorageClusterSpec.EnableVolumeAutoPlacement.
type VolumeAutoPlacementSettings struct {
	// DisableMigration stops the rebalancer creating PersistentVolume
	// migrations while leaving every other part of a cycle running: load is
	// evaluated, deviations are computed, candidates are selected, and metrics
	// are emitted, and the migrations are discarded rather than created. It is
	// the dry run, and it is spelled as a disable because the behavior it
	// governs is on by default.
	// +optional
	// +simplyblock:advanced
	DisableMigration *bool `json:"disableMigration,omitempty"`

	// EvaluationInterval is how often the rebalancer evaluates load. Defaults
	// to 60s.
	// +optional
	// +simplyblock:advanced
	EvaluationInterval *metav1.Duration `json:"evaluationInterval,omitempty"`

	// ImbalanceThreshold is the latency deviation from baseline, in percent, a
	// node must exceed before it is considered a rebalancing source. Defaults
	// to 80.
	// +optional
	// +simplyblock:advanced
	ImbalanceThreshold *int32 `json:"imbalanceThreshold,omitempty"`

	// MinHotColdDifferencePct is how far below the hot source, in percentage
	// points of deviation, a candidate target must be before a volume is moved.
	// It is what stops a migration between two near-equally loaded nodes.
	// Defaults to 20.
	// +optional
	// +simplyblock:advanced
	MinHotColdDifferencePct *int32 `json:"minHotColdDifferencePct,omitempty"`

	// DefaultCoolDownSeconds is how long a volume is left alone after it has
	// been migrated. Defaults to 600.
	// +optional
	// +simplyblock:advanced
	DefaultCoolDownSeconds *int32 `json:"defaultCoolDownSeconds,omitempty"`

	// MaxVolumeMigrationsPerCycle caps how many volumes one cycle moves.
	// Defaults to 10.
	// +optional
	// +simplyblock:advanced
	MaxVolumeMigrationsPerCycle *int32 `json:"maxVolumeMigrationsPerCycle,omitempty"`

	// StorageNodeCandidateCount is how many of the most loaded nodes are
	// evaluated each cycle to find the best source. Defaults to 3.
	// +optional
	// +simplyblock:advanced
	StorageNodeCandidateCount *int32 `json:"storageNodeCandidateCount,omitempty"`

	// PrometheusURL is required when MetricsBackend is Prometheus.
	// +optional
	// +simplyblock:advanced
	PrometheusURL *string `json:"prometheusURL,omitempty"`

	// EnableLatencyBenchmark turns on fio-based NVMe-oF latency measurement
	// through Kubernetes Jobs. It is off unless set to true. The Jobs run the
	// rebalancer image that volume migration runs: rebalancerImage under
	// volumeMigrationSettings, or the operator's own release.
	// +optional
	// +simplyblock:advanced
	EnableLatencyBenchmark *bool `json:"enableLatencyBenchmark,omitempty"`

	// LatencyBenchmarkInterval is how often those Jobs run against each storage
	// node. It also sets the step of the rolling-window baseline query, which
	// is the cadence at which the probe sidecar publishes samples. Defaults to
	// 5m.
	// +optional
	// +simplyblock:advanced
	LatencyBenchmarkInterval *metav1.Duration `json:"latencyBenchmarkInterval,omitempty"`

	// BaselineStrategy selects how the per-node baseline is derived. Defaults
	// to RollingWindow.
	// +optional
	// +simplyblock:advanced
	BaselineStrategy *BaselineStrategy `json:"baselineStrategy,omitempty"`

	// BaselineWindow is the look-back the RollingWindow strategy reduces.
	// Defaults to 6h.
	// +optional
	// +simplyblock:advanced
	BaselineWindow *metav1.Duration `json:"baselineWindow,omitempty"`

	// BaselineColdStart selects what happens to an under-sampled node. Defaults
	// to PartialWindow.
	// +optional
	// +simplyblock:advanced
	BaselineColdStart *BaselineColdStartPolicy `json:"baselineColdStart,omitempty"`

	// BaselineMinSamples is the sample count below which a node counts as
	// under-sampled. Defaults to 6.
	// +optional
	// +simplyblock:advanced
	BaselineMinSamples *int32 `json:"baselineMinSamples,omitempty"`

	// BaselineOutlierK is the Hampel-identifier threshold: a sample is rejected
	// when it lies more than k·1.4826·MAD from the window median, so a lower
	// value rejects more. Defaults to 3.0.
	// +optional
	// +simplyblock:advanced
	BaselineOutlierK *float64 `json:"baselineOutlierK,omitempty"`

	// IOPSWeight weights per-volume IOPS in the volume I/O score. Defaults to
	// 1.0.
	// +optional
	// +simplyblock:advanced
	IOPSWeight *float64 `json:"iopsWeight,omitempty"`

	// ThroughputWeight weights per-volume throughput, in MB/s, in the volume
	// I/O score. Defaults to 0.1.
	// +optional
	// +simplyblock:advanced
	ThroughputWeight *float64 `json:"throughputWeight,omitempty"`
}

// NodeLoadMetrics is one storage node's latency deviation, as the last
// evaluation cycle measured it.
type NodeLoadMetrics struct {
	NodeUUID            string      `json:"nodeUUID"`
	LatencyDeviationPct float64     `json:"latencyDeviationPct"`
	VolumeCount         int         `json:"volumeCount"`
	LastUpdated         metav1.Time `json:"lastUpdated"`
}

// RebalancingMetrics is written by the auto-rebalancer each evaluation cycle.
type RebalancingMetrics struct {
	// AvgDeviationPct is the mean latency deviation across the cluster's nodes.
	AvgDeviationPct float64 `json:"avgDeviationPct"`

	// MaxDeviationPct is the highest per-node latency deviation, which is what
	// ImbalancePercent reports.
	MaxDeviationPct  float64           `json:"maxDeviationPct"`
	HottestNodeUUID  string            `json:"hottestNodeUUID"`
	CoolestNodeUUID  string            `json:"coolestNodeUUID"`
	ImbalancePercent float64           `json:"imbalancePercent"`
	LastEvaluatedAt  *metav1.Time      `json:"lastEvaluatedAt,omitempty"`
	LastMigrationAt  *metav1.Time      `json:"lastMigrationAt,omitempty"`
	NodeMetrics      []NodeLoadMetrics `json:"nodeMetrics,omitempty"`
}

// ClusterTask is one asynchronous job the control plane is running, as of the
// last frame of the task stream. It is a window rather than a record: a task
// that reaches a terminal outcome leaves status.tasks, and what remains of it
// is an event.
//
// It carries no progress figure and no creation date, because the control plane
// reports neither, which is why the list is in the control plane's order rather
// than newest first.
type ClusterTask struct {
	// ID is the control plane's identifier, and it is how a CancelTask
	// operation names the task. A position in the list is not an identity,
	// because the next frame may order it differently.
	// +kubebuilder:validation:Required
	ID string `json:"id"`

	// Type is what kind of job it is, in the control plane's own spelling: the
	// value is the backend's rather than this API's.
	// +optional
	Type string `json:"type,omitempty"`

	// Status is the control plane's own status string, and it is why this entry
	// carries no phase: the operator adds nothing to what the backend reports.
	// Its values are new, running, suspended, and done, of which only the
	// first three appear here.
	// +optional
	Status string `json:"status,omitempty"`

	// Retry is how many times the control plane has restarted this task. It is
	// the one number that separates a task that is slow from one that is
	// failing, and it is the closest thing the schema has to progress.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Retry int32 `json:"retry,omitempty"`
}

// OpenShiftSpec is what a deployment onto OpenShift states beyond what every
// distribution states.
//
// Its presence is the statement. A cluster carrying the block runs on OpenShift
// and one without it does not, which is why there is no boolean beside it: a
// block naming a machine-config pool on a cluster that also said it was not
// OpenShift was expressible before and meant nothing.
//
// A ClusterDeploymentConfig's template embeds this type, and a draft takes any
// edit until it is approved, so the update rules are the
// StorageNodesSpec's rather than this type's.
type OpenShiftSpec struct {
	// MachineConfigPool names a machine-config role the storage nodes' own pool
	// inherits from, beyond the worker role it always inherits.
	//
	// It is not the pool the nodes end up in, which the description it carried
	// before said and which cost a reader the reboot they were trying to avoid.
	// Adding a node creates a pool of its own, storage-<cluster>, and moves the
	// node into it; a node belongs to exactly one custom pool, so whatever
	// machine configuration its previous pool carried is lost unless that
	// pool's role is named here for the new one to select as well. The default
	// is the role every pool already selects, which is what makes it a no-op
	// for a fleet whose workers are ordinary workers.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:default=worker
	// +optional
	// +simplyblock:advanced
	MachineConfigPool string `json:"machineConfigPool,omitempty"`
}

// StorageNodesSpec is the Kubernetes workload every storage node in the cluster
// runs as: a DaemonSet, a headless Service and its EndpointSlices, a serving
// certificate, a ServiceAccount, and the ConfigMap the init container reads its
// per-node configuration out of.
//
// Every field here is cluster-uniform by construction, because a DaemonSet is one
// object for every node it schedules and its pod template cannot differ per node.
// What can differ is in StorageNode.spec.config: the two images, the SPDK system
// memory, and the sizing block, which are per node precisely so that an image
// rollout and a hardware re-size can walk the fleet one machine at a time.
//
// +kubebuilder:validation:XValidation:rule="!has(self.dataInterfaces) || !has(self.network) || (has(self.network.spdkOnHostNetwork) && self.network.spdkOnHostNetwork)",message="dataInterfaces are allowed only with network.spdkOnHostNetwork"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.openshift) || !has(self.openshift) || !has(oldSelf.openshift.machineConfigPool) || (has(self.openshift.machineConfigPool) && self.openshift.machineConfigPool == oldSelf.openshift.machineConfigPool)",message="spec.storageNodes.openshift.machineConfigPool is immutable once set"
type StorageNodesSpec struct {
	// Image is the storage-node container image. Defaults to the ControlPlane
	// singleton's spec.image when unset, so a deployment states the version once.
	// A pin takes precedence over the ControlPlane's image, so it stays
	// editable: changing it moves the nodes to another release, and clearing
	// it hands the version back to the ControlPlane.
	// +optional
	// +simplyblock:advanced
	Image crdtypes.ImageReference `json:"image,omitempty"`

	// ImagePullPolicy controls when that image is pulled. It defaults to Always
	// for the reason SimplyblockDriver's does: the images this product ships are
	// moving tags, so a node brought up after a release that kept IfNotPresent
	// would run whatever its kubelet already held. The workload builder has
	// always meant this and falls back to Always for an unset policy, a fallback
	// the schema default means it never reaches.
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	// +kubebuilder:default=Always
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// SpdkImage is the SPDK image every storage node of this cluster runs,
	// unless the node's own spec.config.spdkImage overrides it. Unset follows
	// the control plane's default SPDK image (status.defaultSpdkImage), so a
	// cluster that states no image moves with its control plane. A change takes
	// effect at each node's next restart, and nothing restarts a node because
	// it changed.
	// +optional
	SpdkImage crdtypes.ImageReference `json:"spdkImage,omitempty"`

	// SpdkProxyImage is the SPDK proxy image every storage node of this cluster
	// runs, unless the node's own spec.config.spdkProxyImage overrides it. It
	// resolves like SpdkImage, against status.defaultSpdkProxyImage.
	// +optional
	SpdkProxyImage crdtypes.ImageReference `json:"spdkProxyImage,omitempty"`

	// MgmtInterface is the management network interface storage nodes bind.
	// +optional
	// +k8s:immutable
	MgmtInterface string `json:"mgmtInterface,omitempty"`

	// DataInterfaces are the data-plane network interfaces.
	// +optional
	// +k8s:immutable
	DataInterfaces []string `json:"dataInterfaces,omitempty"`

	// Network states the networks the storage nodes' SPDK pods attach to, as
	// references to networks rather than interface names. It replaces
	// dataInterfaces, which are allowed only with network.spdkOnHostNetwork. The
	// management interface is still mgmtInterface. It is set when the cluster is created and never added,
	// changed, or removed afterward: the control plane resolves a node's networks
	// when it adds the node and does not revisit them, and a cluster created
	// without it keeps its pods on the host network.
	// +optional
	// +k8s:immutable
	Network *StorageNetworkSpec `json:"network,omitempty"`

	// SocketsToUse restricts deployment to selected NUMA sockets. Empty means
	// socket 0 alone.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	SocketsToUse []string `json:"socketsToUse,omitempty"`

	// NodesPerSocket is how many storage nodes run per NUMA socket.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	NodesPerSocket *int32 `json:"nodesPerSocket,omitempty"`

	// NodeProvisioningBudget limits how many workers may be in the node-add
	// process at once, counted by distinct worker rather than by object so that a
	// two-socket host consumes one slot. Workers hosting a FoundationDB pod are
	// always sequential regardless of this value, because a node add reboots the
	// host and two simultaneous FoundationDB reboots reduce the control plane's
	// own fault tolerance.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	NodeProvisioningBudget *int32 `json:"nodeProvisioningBudget,omitempty"`

	// EnableJournalDevice dedicates the smallest NVMe device on each node to the
	// journal manager, instead of carving a journal partition out of every
	// device. For logical block devices it dedicates the smallest device of
	// each node instead of carving one journal partition out of it (the
	// default journal split).
	// +optional
	// +k8s:immutable
	// +simplyblock:invisible
	EnableJournalDevice *bool `json:"enableJournalDevice,omitempty"`

	// EnableFormat4K formats NVMe devices to a 4K block size where the device
	// supports it.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	EnableFormat4K *bool `json:"enableFormat4K,omitempty"`

	// EnableBlockFormat wipes the partition tables and filesystem signatures
	// from this cluster's logical block devices, so that a disk carrying
	// something already becomes one a storage node can take.
	//
	// It is the block class's half of the document's enableDriveFormat, and a
	// separate field because it is a separate operation on a separate channel:
	// EnableFormat4K is a reformat the control plane performs at node-add, and
	// this is a wipefs node_configure.py performs on the worker before the node
	// is added at all. A block device's block size is fixed by the drive, so
	// there is no reformat to ask for, and an NVMe controller is handed to SPDK
	// whole, so there are no signatures to wipe. Neither operation is available
	// in the other's class.
	//
	// Destructive, and immutable for the reason the other is: it describes what
	// was done to the disks a fleet was built on.
	// +optional
	// +k8s:immutable
	EnableBlockFormat *bool `json:"enableBlockFormat,omitempty"`

	// EnableCpuTopology turns on topology-aware CPU assignment.
	// +optional
	// +simplyblock:invisible
	EnableCpuTopology *bool `json:"enableCpuTopology,omitempty"`

	// ReservedSystemCPU is the CPU set held back from SPDK for system workloads.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	ReservedSystemCPU string `json:"reservedSystemCPU,omitempty"`

	// EnableKubeletConfiguration lets the storage node apply the kubelet
	// configuration changes it needs. Off by default, which is the behavior the
	// retired skipKubeletConfiguration expressed by being set.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	EnableKubeletConfiguration *bool `json:"enableKubeletConfiguration,omitempty"`

	// UbuntuHost states that the worker's host OS is Ubuntu, which changes how
	// the node configures huge pages and the kernel modules it loads.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	UbuntuHost *bool `json:"ubuntuHost,omitempty"`

	// Talos states that the workers run Talos Linux: an immutable host with no
	// shell, which the node therefore never touches directly. It reserves the
	// huge pages a worker needs through the Talos API instead, and skips the
	// host-configuration Jobs that would nsenter into the host. The expansion
	// sets it from spec.environment, as it sets OpenShift; the node agent reads
	// it as TALOS_CLUSTER.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	Talos *bool `json:"talos,omitempty"`

	// TalosctlImage is the talosctl image the node runs as a Job on a Talos
	// worker to reach its Talos API. Empty keeps the node agent's own default;
	// a deployment pins it to the cluster's Talos minor, or to a mirror on an
	// air-gapped site. It is spec.images.talosctl on the deployment config.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	TalosctlImage string `json:"talosctlImage,omitempty"`

	// TalosMachineConfig is who writes a Talos worker's machine config: the
	// huge-page pool (machine.sysfs) and the kubelet's CPU topology
	// (machine.kubelet.extraConfig). Preprovisioned, the default, is the
	// cluster's operator, before the node is added: the node verifies both,
	// applies nothing, and fails the add with the patch to apply, so no Talos
	// API credentials exist in the namespace. Managed is the node itself,
	// through the Talos API as talosctl Jobs, which needs the os:admin Secret
	// the Talos API access feature issues. Read only when Talos is stated; the
	// node agent reads it as TALOS_MACHINE_CONFIG.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	TalosMachineConfig TalosMachineConfigMode `json:"talosMachineConfig,omitempty"`

	// OpenShift is what this deployment states because it runs on OpenShift,
	// and its presence is that statement. See OpenShiftSpec.
	// +optional
	OpenShift *OpenShiftSpec `json:"openshift,omitempty"`

	// Tolerations are applied to the storage-node pods.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// ContainerResources sets requests and limits for the storage-node container.
	// Unset enforces no limits.
	// +optional
	ContainerResources corev1.ResourceRequirements `json:"containerResources,omitempty"`

	// InitContainerResources does the same for the init container.
	// +optional
	InitContainerResources corev1.ResourceRequirements `json:"initContainerResources,omitempty"`
}

// ClusterMode is how many storage nodes a cluster is built for.
// +kubebuilder:validation:Enum=Single;Dual;Standard
type ClusterMode string

const (
	// ClusterModeSingle is a cluster of one storage node.
	ClusterModeSingle ClusterMode = "Single"
	// ClusterModeDual is a cluster of exactly two storage nodes.
	ClusterModeDual ClusterMode = "Dual"
	// ClusterModeStandard is a cluster of three or more storage nodes.
	ClusterModeStandard ClusterMode = "Standard"
)

// StretchedSpec is one site's part of a stretched cluster: the backend site its
// nodes join, the other site's name, and the role it plays.
//
// A ClusterDeploymentConfig's template embeds this type, and a draft takes any
// edit until it is approved, so the update rules are the StorageClusterSpec's
// rather than this type's.
// +kubebuilder:validation:XValidation:rule="self.site != self.peerSite",message="site and peerSite must differ"
type StretchedSpec struct {
	// Site is the backend site every node this StorageCluster adds belongs to.
	// Immutable on a StorageCluster: a site is a property of the installation.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`
	Site string `json:"site"`

	// PeerSite is the other site's backend name. Nodes the control plane reports
	// on it are listed here as remote StorageNodes. Immutable on a
	// StorageCluster.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`
	PeerSite string `json:"peerSite"`

	// PeerCluster is the other site's managed cluster: the name the hub knows
	// it by, and the one the site link reaches that site's operator by. Empty
	// means the same as peerSite.
	//
	// The operator writes it on a StorageCluster, and the hub's work agent on a
	// site's ClusterDeploymentConfig, which embeds this type.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	// +simplyblock:operatorManaged:writers=hub
	PeerCluster string `json:"peerCluster,omitempty"`

	// Role is Leader or Follower. A leader creates and activates the backend
	// cluster and runs every cluster-wide operation; a follower adopts the
	// cluster and manages only its own site's nodes. A change is a role swap,
	// delivered from the hub: the hub's work agent re-delivers a site's
	// ClusterDeploymentConfig with the new role, and the operator carries it onto
	// the StorageCluster.
	// +kubebuilder:validation:Required
	// +simplyblock:operatorManaged:writers=hub
	Role StretchedRole `json:"role"`
}

// StretchedStatus is this site's view of its stretched cluster, read from the
// control plane.
type StretchedStatus struct {
	// Role is the role this site's operator last acted on. It differs from
	// spec.stretched.role only while a role swap is being taken up.
	// +optional
	Role StretchedRole `json:"role,omitempty"`

	// LostSite is the site the control plane records as out of service, empty
	// while both sites serve.
	// +optional
	LostSite string `json:"lostSite,omitempty"`

	// SiteRecord is how far the control plane's handling of lostSite got, in the
	// control plane's own words: draining, down, fencing, or done. Empty while
	// both sites serve.
	// +optional
	SiteRecord string `json:"siteRecord,omitempty"`

	// PeerNodes is the number of the other site's storage nodes the control
	// plane lists.
	// +optional
	PeerNodes int32 `json:"peerNodes,omitempty"`

	// PeerNodesOnline is how many of them are online.
	// +optional
	PeerNodesOnline int32 `json:"peerNodesOnline,omitempty"`

	// SiteLink is whether this site's operator reaches the other site's over
	// the site link. Empty when the operator runs no site link.
	// +optional
	SiteLink StretchedSiteLink `json:"siteLink,omitempty"`
}

// StretchedSiteLink is the state of the site link to the other site's operator.
// +kubebuilder:validation:Enum=Connected;Unreachable
type StretchedSiteLink string

const (
	// StretchedSiteLinkConnected: the other site's operator answered over the
	// site link on the last check.
	StretchedSiteLinkConnected StretchedSiteLink = "Connected"
	// StretchedSiteLinkUnreachable: it did not. The operator's log and the
	// SiteLinkUnreachable event carry why.
	StretchedSiteLinkUnreachable StretchedSiteLink = "Unreachable"
)

// StorageClusterSpec is the desired state of one simplyblock backend cluster.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.kms) || self.kms == oldSelf.kms",message="kms is immutable once set"
// +kubebuilder:validation:XValidation:rule="(has(self.clusterMode) && self.clusterMode == 'Dual') || (!has(self.arbitration) && !(has(self.enableArbitration) && self.enableArbitration))",message="enableArbitration and arbitration are only valid when clusterMode is Dual"
// +kubebuilder:validation:XValidation:rule="(has(self.clusterMode) && self.clusterMode == 'Single') == (has(oldSelf.clusterMode) && oldSelf.clusterMode == 'Single')",message="clusterMode cannot be changed to or from Single: the control plane fixes it when the cluster is created"
// +kubebuilder:validation:XValidation:rule="(has(self.singleNodeSeed) && self.singleNodeSeed) == (has(oldSelf.singleNodeSeed) && oldSelf.singleNodeSeed)",message="singleNodeSeed is fixed when the cluster is created"
// +kubebuilder:validation:XValidation:rule="!(has(self.singleNodeSeed) && self.singleNodeSeed) || ((!has(self.clusterMode) || self.clusterMode == 'Standard') && !(has(self.enableSyncReplication) && self.enableSyncReplication) && !(has(self.enableFailureDomains) && self.enableFailureDomains) && !has(self.multiAttach) && !has(self.stretched))",message="singleNodeSeed requires clusterMode Standard and cannot be combined with enableSyncReplication, enableFailureDomains, multiAttach, or stretched"
// +kubebuilder:validation:XValidation:rule="!(has(self.enableAtomicity4K) && self.enableAtomicity4K) || (has(self.enableChecksumValidation) && self.enableChecksumValidation)",message="enableAtomicity4K requires enableChecksumValidation to be true"
// +kubebuilder:validation:XValidation:rule="!has(self.stretched) || (has(self.enableSyncReplication) && self.enableSyncReplication)",message="stretched requires enableSyncReplication to be true"
// +kubebuilder:validation:XValidation:rule="has(self.stretched) == has(oldSelf.stretched)",message="stretched cannot be added to or removed from an existing cluster"
// +kubebuilder:validation:XValidation:rule="has(self.supercluster) || (has(self.maxSubsystemCount) && has(self.vcpuCount))",message="maxSubsystemCount and vcpuCount are required unless the cluster is a supercluster"
// +kubebuilder:validation:XValidation:rule="(has(self.storageNodes) && has(self.storageNodes.network)) == (has(oldSelf.storageNodes) && has(oldSelf.storageNodes.network))",message="spec.storageNodes.network is set when the cluster is created and cannot be added or removed afterward"
// +kubebuilder:validation:XValidation:rule="has(self.supercluster) == has(oldSelf.supercluster)",message="a cluster cannot become a supercluster, or stop being one, after creation"
// +kubebuilder:validation:XValidation:rule="has(self.multiAttach) == has(oldSelf.multiAttach) && (!has(self.multiAttach) || self.multiAttach.faultTolerance == oldSelf.multiAttach.faultTolerance)",message="multiAttach and its faultTolerance are fixed when the cluster is created"
// +kubebuilder:validation:XValidation:rule="!has(self.multiAttach) || (has(self.raidDevices) && self.raidDevices && has(self.deviceClass) && self.deviceClass == 'LogicalBlock' && !(has(self.clusterMode) && self.clusterMode == 'Single'))",message="multiAttach requires raidDevices, deviceClass LogicalBlock, and a cluster mode other than Single"
// +kubebuilder:validation:XValidation:rule="has(self.superclusterRef) == has(oldSelf.superclusterRef) && (!has(self.superclusterRef) || self.superclusterRef == oldSelf.superclusterRef)",message="superclusterRef is set at creation and never changed"
// +kubebuilder:validation:XValidation:rule="!(has(self.supercluster) && has(self.superclusterRef))",message="a supercluster cannot be a member of another"
// +kubebuilder:validation:XValidation:rule="has(self.superclusterRef) || !has(self.disablePlacement)",message="disablePlacement is valid only on a member"
// +kubebuilder:validation:XValidation:rule="!has(self.storageNodes) || !has(self.storageNodes.network) || !has(self.storageNodes.network.data) || self.storageNodes.network.data.size() == 0 || !has(self.fabricType) || self.fabricType == 'tcp'",message="a data network attached through a NetworkAttachmentDefinition serves NVMe/TCP only"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.backup) || has(self.backup)",message="spec.backup cannot be cleared once set"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.stretched) || !has(self.stretched) || self.stretched.site == oldSelf.stretched.site",message="spec.stretched.site is immutable: a site is a property of the installation"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.stretched) || !has(self.stretched) || self.stretched.peerSite == oldSelf.stretched.peerSite",message="spec.stretched.peerSite is immutable"
type StorageClusterSpec struct {
	// MaxSubsystemCount is the maximum number of NVMe-oF subsystems per storage
	// node. It is the cluster's and no node carries a copy: every node's
	// configuration is generated from this field. It is fixed at creation,
	// because the operator sends it to the control plane only in the request
	// that creates the cluster. A later value would reach each node's
	// configuration as the node restarts while the control plane kept the
	// original, so nodes and the cluster record would disagree.
	// Required on every cluster except a supercluster: it sizes huge pages, and
	// a node that receives no value fails config generation outright rather
	// than falling back to a default.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=500
	// +optional
	// +k8s:immutable
	MaxSubsystemCount *int32 `json:"maxSubsystemCount,omitempty"`

	// VCPUCount is the number of vCPUs allocated to SPDK on each worker, as an
	// explicit core count rather than a percentage. Unlike MaxSubsystemCount it
	// is stamped onto a node when the node is created, because it describes the
	// host that node runs on. Required: the core layout it produces must match
	// across the cluster in steady state, so it is stated rather than left to a
	// per-node heuristic.
	//
	// The budget is per worker, not per storage node. The control plane
	// divides it evenly across the CPU sockets the worker's storage nodes use,
	// the remainder going to the lower-numbered sockets, and then between the
	// storage nodes on each socket. A worker running two storage nodes on one
	// socket with a vcpuCount of 8 gives each of them 4.
	//
	// The floor is 4 rather than a hardware limit: a worker must carry one core
	// beyond this budget for the system, and the control plane's core layout
	// assigns no NVMe-oF poller core at all for a 2-vCPU budget. Required on
	// every cluster except a supercluster.
	// +kubebuilder:validation:Minimum=4
	// +optional
	// +k8s:immutable
	VCPUCount *int32 `json:"vcpuCount,omitempty"`

	// MinHugePagesSize is the smallest huge-page allocation each storage node
	// makes, as a size string such as 100G or 1T, where a bare number is
	// gigabytes. It is a floor and not a limit: the effective allocation is the
	// larger of this value and the minimum the node's device and subsystem
	// count requires, so simplyblock takes more when it needs more. Omitted,
	// the computed minimum is used.
	// +optional
	// +k8s:immutable
	MinHugePagesSize string `json:"minHugePagesSize,omitempty"`

	// Stripe is the erasure-coding layout every volume in the cluster is
	// written with. It describes on-disk layout, so it cannot change under a
	// live cluster.
	// +optional
	// +k8s:immutable
	Stripe *StripeSpec `json:"stripe,omitempty"`

	// RaidDevices declares that every data device of the cluster is protected
	// below simplyblock: a hardware RAID LUN, or an md or dm RAID array, so
	// that a disk failure is absorbed under the device and never costs a
	// stripe a chunk. The cluster then needs dataChunks+parityChunks data
	// devices rather than dataChunks+2*parityChunks, since the spare devices a
	// rebuild would land on are not needed. It is sent to the control plane as
	// raid_devices when the cluster is created and cannot change afterward.
	// +kubebuilder:default=false
	// +optional
	// +k8s:immutable
	RaidDevices *bool `json:"raidDevices,omitempty"`

	// MultiAttach runs the cluster on LUNs of an external storage array, each
	// presented to several storage nodes so a failed node's LUN is taken over
	// by another. It requires raidDevices, deviceClass LogicalBlock, and a
	// cluster mode other than Single, and is fixed when the cluster is
	// created; the array block within it may change (endpoint, options, a
	// rotated login).
	// +optional
	MultiAttach *MultiAttachSpec `json:"multiAttach,omitempty"`

	// FabricType is the storage fabric the cluster serves volumes over. It
	// describes on-wire layout, so it cannot change under a live cluster.
	// +optional
	// +k8s:immutable
	FabricType string `json:"fabricType,omitempty"`

	// ClientDataIfname is the network interface clients reach the data plane
	// on. It is fixed at creation: the operator sends it to the control plane
	// only in the request that creates the cluster, so an edit here would
	// change nothing the clients connect over.
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	ClientDataIfname string `json:"clientDataIfname,omitempty"`

	// NvmfBasePort is the base of the port range every node binds: its NVMe-oF
	// listeners and its SPDK JSON-RPC port are all allocated from it.
	//
	// The default is the control plane's own, which is what it applies to a
	// cluster that sends none, so the field states the number the cluster
	// actually runs with rather than leaving a reader to know the backend.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=4420
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	NvmfBasePort *int32 `json:"nvmfBasePort,omitempty"`

	// EnableFailureDomains opts the cluster into failure-domain mode, where
	// every node must label the fault group it belongs to so the control plane
	// can spread erasure-coding chunks across independent ones.
	// +optional
	// +k8s:immutable
	EnableFailureDomains *bool `json:"enableFailureDomains,omitempty"`

	// EnableSyncReplication opts the cluster into synchronous two-site
	// replication, where the cluster spans exactly two sites, every node
	// declares a site, and each logical volume store is replicated to the other
	// site. Immutable: the backend accepts it only at cluster-create, so a
	// cluster created without it cannot be converted.
	// +optional
	// +k8s:immutable
	EnableSyncReplication *bool `json:"enableSyncReplication,omitempty"`

	// Stretched marks this StorageCluster as one site of a synchronously
	// replicated cluster whose two sites are two Kubernetes clusters. Every node
	// this StorageCluster adds joins stretched.site. A leader creates the backend
	// cluster; a follower adopts the one its leader created and never creates or
	// deletes it. Delivered by the hub with the site's deployment; a standalone
	// cluster leaves it unset. Requires enableSyncReplication, and cannot be added
	// to or removed from an existing cluster.
	// +optional
	// +simplyblock:invisible
	Stretched *StretchedSpec `json:"stretched,omitempty"`

	// EnableNodeAffinity has the data plane serve an erasure-coded volume's I/O
	// from the local node's own devices where it can, before crossing the
	// network.
	//
	// It is not Kubernetes affinity, and the name is the one place this API
	// invites that reading: nothing about it schedules a pod, labels a worker,
	// or places a volume's primary node. The control plane carries it into the
	// cluster map it pushes to each node, where it sets the local node's index,
	// and what changes is which copy of a chunk is read.
	// Co-locating a workload with the primary node of its volume is a separate
	// mechanism and is not configured here.
	// +optional
	// +k8s:immutable
	EnableNodeAffinity *bool `json:"enableNodeAffinity,omitempty"`

	// FlexGeometry gives every lvstore of the cluster an 8 MiB cluster size,
	// whatever the erasure-coding scheme of its volumes. Off (the default), the
	// lvstore cluster is one 2 MiB page per data chunk of stripe: 2 MiB for 1+x,
	// 4 MiB for 2+x, 8 MiB for 4+x. Either way the raid0 strip under an lvstore
	// is its cluster size. The backend accepts it at cluster-create only, so a
	// cluster created without it cannot be converted.
	// +kubebuilder:default=false
	// +optional
	// +k8s:immutable
	FlexGeometry *bool `json:"flexGeometry,omitempty"`

	// EnableChecksumValidation turns on inline CRC validation of every I/O, for
	// silent-data-error protection. The backend bakes the checksum method into
	// each device at cluster-create time and never re-applies it, so it cannot
	// change under a live cluster.
	// +kubebuilder:default=false
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	EnableChecksumValidation *bool `json:"enableChecksumValidation,omitempty"`

	// EnableAtomicity4K enforces 4K write atomicity on devices that report a
	// smaller logical block size, which lets checksum fallback mode run on them
	// despite the data plane's usual 4K minimum.
	//
	// It is an enforcement rather than a reading, and that is what it is for.
	// A device may complete a 4K write whole across a power failure and have no
	// way to say so: a SATA drive presenting 512-byte logical blocks over a 4K
	// physical sector reports 512 and nothing else, and a kernel older than 6.11
	// publishes no atomic write attributes at all, so the fleet it runs on
	// cannot be asked. Where the hardware can answer, the storage node's report
	// carries what it said; where it cannot, this is how an administrator states
	// what they know and the cluster proceeds on it.
	//
	// Which is why it is the setting that loses data when it is wrong. An
	// enforced guarantee the hardware does not keep is a torn write under a
	// checksum that disagrees with it, so it is approved against the devices'
	// own report where one exists.
	//
	// It means nothing unless EnableChecksumValidation is set, and it cannot
	// change under a live cluster.
	// +kubebuilder:default=false
	// +optional
	// +k8s:immutable
	// +simplyblock:invisible
	EnableAtomicity4K *bool `json:"enableAtomicity4K,omitempty"`

	// EnableMetadataJournal journals the lvstore's metadata pages, so a write
	// torn by a power loss cannot leave a half-written page behind. A device
	// needs it when it does not complete a 4K write whole: its block size is
	// under 4K, and the atomic write unit it reports does not cover 4K.
	//
	// It is on unless stated off. Turning it off is safe only when every device
	// is known to complete a 4K write whole, which a discovery run checks
	// before it writes false.
	//
	// The data plane records the choice in the lvstore's super block when the
	// cluster's lvstores are created, so it cannot change under a live cluster.
	// +kubebuilder:default=true
	// +optional
	// +k8s:immutable
	// +simplyblock:invisible
	EnableMetadataJournal *bool `json:"enableMetadataJournal,omitempty"`

	// DeviceClass is the class of backend storage every node in this cluster
	// hands over: NVMe devices named by PCI address, or logical block devices
	// named by path. A cluster is built out of one of them, because an
	// erasure-coding stripe placed across both is written and rebuilt at the
	// slower class's rate. It describes on-disk layout, so it cannot change
	// under a live cluster, and it defaults to NVMe because that is the only
	// class the backend accepted before 26.4.
	// +kubebuilder:validation:Enum=NVMe;LogicalBlock
	// +kubebuilder:default=NVMe
	// +k8s:immutable
	DeviceClass StorageClusterDeviceClass `json:"deviceClass,omitempty"`

	// KMS selects where the cluster stores volume encryption keys. Switching
	// providers on a live cluster is at least as unsupportable as changing one
	// provider's endpoint, which is why the whole block is immutable rather
	// than its members.
	// +optional
	KMS *KMSSpec `json:"kms,omitempty"`

	// WarningThreshold is the capacity level at which the cluster warns.
	// +optional
	WarningThreshold *CapacityThresholdSpec `json:"warningThreshold,omitempty"`

	// CriticalThreshold is the capacity level at which the cluster alarms.
	// +optional
	CriticalThreshold *CapacityThresholdSpec `json:"criticalThreshold,omitempty"`

	// MaxConcurrentWorkerRestarts caps how many Kubernetes workers may be in
	// maintenance at once, for the sake of whatever else runs on them. It is
	// counted in workers on every cluster, and a cluster that states none has no
	// cap of this kind.
	//
	// It is applied on top of what the storage can afford and cannot widen it.
	// That limit is status.maxFaultTolerance, counted in failure domains on a
	// cluster with enableFailureDomains set whose failure domains, less that
	// tolerance, are at least as many as a stripe has chunks, and in workers
	// everywhere else.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxConcurrentWorkerRestarts *int32 `json:"maxConcurrentWorkerRestarts,omitempty"`

	// StorageNodes is the Kubernetes workload the cluster's storage nodes run
	// as, and the cluster owns every object in it by controller reference: a
	// cluster deleted takes its DaemonSet, Services, certificate, and per-node
	// ConfigMap with it. One workload serves the whole cluster, because growth is
	// nodes rather than sets and what differs between hardware generations is per
	// node already.
	// +optional
	StorageNodes *StorageNodesSpec `json:"storageNodes,omitempty"`

	// Backup is the S3 location this cluster's backups live in, and it is both
	// the target copies are written to and the inventory the operator walks to
	// produce StorageBackup objects. Settable once: a cluster that has never
	// had a store gains one by acquiring the field, and every backup already in
	// that bucket becomes visible. It cannot be cleared once set (CRD-enforced,
	// below). Changing its content once the control plane has accepted it is
	// refused at admission by the StorageCluster validating webhook, which asks
	// the control plane whether this cluster already has one -- not by a CEL
	// rule, since that fact lives outside this object and CEL cannot reach it.
	// +optional
	Backup *BackupStoreSpec `json:"backup,omitempty"`

	// DisableDataRealignment turns off the post-migration data realignment,
	// which runs by default. It is spelled as a disable because the behavior it
	// governs is on: realignment restores the fault-tolerance and node-affinity
	// guarantees every volume move invalidates, so a cluster that says nothing
	// gets them back rather than silently accumulating unaligned structures.
	// Turning it off is for a cluster migrating continuously, where a run that
	// blocks migrations for tens of minutes costs more than the delay in
	// realigning; volumeMigrationSettings.dataRealignment.minMoves is the
	// gentler answer to the same problem.
	//
	// It is a field of the spec rather than of the block it governs, because
	// volumeMigrationSettings.dataRealignment.disableDataRealignment says the
	// same word twice. There is no DisableVolumeMigration beside it: migration
	// cannot be turned off, since a drain, a rebalance, and a device
	// replacement are all performed by moving volumes.
	// +optional
	// +simplyblock:advanced
	DisableDataRealignment *bool `json:"disableDataRealignment,omitempty"`

	// EnableVolumeAutoPlacement turns on automatic, latency-driven rebalancing.
	// +optional
	// +simplyblock:advanced
	EnableVolumeAutoPlacement *bool `json:"enableVolumeAutoPlacement,omitempty"`

	// VolumeMigrationSettings controls how volume migration and the
	// post-migration realignment behave, not whether they happen. It is
	// separate from volumeAutoPlacement because realignment applies to every
	// volume move, whatever asked for it.
	// +optional
	VolumeMigrationSettings *VolumeMigrationSettings `json:"volumeMigrationSettings,omitempty"`

	// VolumeAutoPlacement configures automatic, latency-driven rebalancing.
	// +optional
	VolumeAutoPlacement *VolumeAutoPlacementSettings `json:"volumeAutoPlacement,omitempty"`

	// ClusterMode is how many storage nodes the cluster is built for. Single is
	// one storage node, created on the control plane non-HA with a single
	// journal, with every erasure-coding scheme placed across that node's
	// devices (one chunk of a stripe per device): the node needs
	// dataChunks+parityChunks devices, and the parity protects against device
	// failures rather than the loss of the node. Dual is exactly two storage
	// nodes running 1+1, one copy on each, optionally under the control plane's
	// two-node arbitration. Standard, the default, is three or more storage
	// nodes. A cluster cannot be changed to or from Single after it is created.
	// +optional
	// +kubebuilder:default=Standard
	ClusterMode ClusterMode `json:"clusterMode,omitempty"`

	// SingleNodeSeed creates the cluster as a single-node seed: a Standard
	// cluster in the HA shape that is activated with exactly one storage node,
	// for a rolling migration or upgrade whose other hosts are still running the
	// old system, and grown to full fault tolerance by ordinary expansions, one
	// StorageNode with spec.config.expand at a time. The control plane reports
	// the cluster degraded, with the reason, until the third node has joined:
	// before that no volume has a secondary and every journal runs on its one
	// local copy, so a node loss takes its volumes offline until it returns. The
	// third node brings every journal copy and every secondary. Data fault
	// tolerance then follows the node count against the stripe, as on any
	// cluster; below dataChunks+2*parityChunks data devices a device loss stops
	// new writes until it is replaced or the cluster grows. The seed node needs
	// dataChunks+parityChunks data devices after its journal is carved. A seed
	// cannot be removed below two nodes; shrinking back to two is the ordinary
	// node removal. Only on clusterMode Standard with any stripe, and not with
	// enableSyncReplication, enableFailureDomains, multiAttach, or stretched,
	// which the control plane refuses. Unlike clusterMode Single, which is
	// terminal, a seed is a cluster that grows. Fixed when the cluster is
	// created.
	// +optional
	SingleNodeSeed *bool `json:"singleNodeSeed,omitempty"`

	// EnableArbitration turns on the control plane's two-node arbitration:
	// nodes hold writes when they lose their peer, and only a node the arbiter
	// grants may continue alone. Without it a Dual cluster tolerates the loss
	// of either node without arbitration. Only valid when clusterMode is Dual.
	// +optional
	// +simplyblock:invisible
	EnableArbitration *bool `json:"enableArbitration,omitempty"`

	// Arbitration tunes the two-node arbitration that enableArbitration turns
	// on. Omitted values take the arbiter's defaults. Only valid when
	// clusterMode is Dual.
	// +optional
	Arbitration *ArbitrationSpec `json:"arbitration,omitempty"`

	// Supercluster makes this cluster a supercluster: one cluster to
	// Kubernetes, made of the StorageClusters in this namespace whose
	// superclusterRef names it, each with its own nodes and data. A new volume
	// is placed in one member and stays there unless it is moved. A supercluster
	// carries no nodes and no sizing, and may carry only this field and the
	// capacity thresholds. Set at creation and never added or removed.
	// +optional
	Supercluster *SuperclusterSpec `json:"supercluster,omitempty"`

	// SuperclusterRef makes this cluster a member of the named supercluster in
	// this namespace. The supercluster has to exist when the member is
	// created. Set at creation and never changed.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	SuperclusterRef string `json:"superclusterRef,omitempty"`

	// DisablePlacement stops new volumes being placed in this member. Volumes
	// already in it stay where they are and keep working. Valid only on a
	// member.
	// +optional
	// +simplyblock:advanced
	DisablePlacement *bool `json:"disablePlacement,omitempty"`

	// ServiceClasses are the I/O service classes volumes are placed in, and the
	// share of I/O scheduling snapshot replication gets. A volume selects a
	// class by name through its StoragePool's volumeDefaults.priorityClass.
	// Omitted, the cluster's classes are left as they are. Mutable: classes can
	// be added, reweighted, and removed on a live cluster, except that a class a
	// volume still uses cannot be removed.
	// +optional
	ServiceClasses *ServiceClassesSpec `json:"serviceClasses,omitempty"`
}

// ServiceClassesSpec configures the cluster's I/O service classes.
//
// Every volume runs in one class. Default is always there, and up to five more
// can be defined. The weights of Default and the defined classes are relative
// to each other and divide what remains after the share reserved for internal
// metadata I/O and the replicationShare.
type ServiceClassesSpec struct {
	// DefaultWeight is the relative weight of the Default class, which every
	// volume without a class runs in.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=100
	// +optional
	// +simplyblock:advanced
	DefaultWeight *int32 `json:"defaultWeight,omitempty"`

	// Classes are the service classes besides Default. A class keeps the
	// number the control plane gave it for as long as it exists, and a class a
	// volume still uses cannot be removed.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=5
	// +optional
	// +simplyblock:advanced
	Classes []ServiceClass `json:"classes,omitempty"`

	// ReplicationShare is the percentage of I/O scheduling given to snapshot
	// replication traffic, which runs in a class of its own: the source
	// snapshot while it is read, and the receiving copy while it is written. A
	// share is a weight rather than a cap: replication uses more when nothing
	// else competes. Zero leaves it only the scheduler's minimum.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=74
	// +kubebuilder:default=10
	// +optional
	// +simplyblock:advanced
	ReplicationShare *int32 `json:"replicationShare,omitempty"`
}

// ServiceClass is one user-defined I/O service class.
type ServiceClass struct {
	// Name is how a StoragePool's volumeDefaults.priorityClass selects the
	// class. Default is reserved.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_.-]*$`
	// +kubebuilder:validation:XValidation:rule="self != 'Default'",message="Default is the built-in class, whose weight is set with defaultWeight"
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Weight is the class's weight relative to Default and the other classes.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:validation:Required
	Weight int32 `json:"weight"`
}

// ServiceClassStatus is one service class as the control plane holds it.
type ServiceClassStatus struct {
	// Name is the class's name.
	Name string `json:"name"`

	// ID is the control plane's number for the class, which is what its
	// command-line tools show and accept.
	ID int32 `json:"id"`

	// Weight is the class's relative weight.
	Weight int32 `json:"weight"`
}

// StorageClusterStatus is the observed state of one backend cluster.
// ProvisioningSlot is one worker's hold on the cluster's node-add concurrency,
// held from the moment its add is posted until the node has a backend UUID or
// has given up.
type ProvisioningSlot struct {
	// Worker is the Kubernetes node the add was posted for, and it is what the
	// cap counts.
	Worker string `json:"worker"`

	// Node is the StorageNode object that took the slot. A release removes only
	// the entry naming its own object, which is what keeps a node from freeing
	// somebody else's slot, and a slot whose object is gone is reaped.
	Node string `json:"node"`

	// TakenAt is when the slot was taken, so a hold that outlives its node's
	// deadlines is visible in the object rather than only in the events.
	// +optional
	TakenAt metav1.Time `json:"takenAt,omitempty"`
}

// WriteProtectionVersion is the distrib write-protection scheme a cluster runs.
// +kubebuilder:validation:Enum=V1;V2
type WriteProtectionVersion string

const (
	// WriteProtectionV1 is the scheme of clusters created before v2 existed.
	WriteProtectionV1 WriteProtectionVersion = "V1"
	// WriteProtectionV2 is the scheme every current cluster is created with.
	WriteProtectionV2 WriteProtectionVersion = "V2"
)

type StorageClusterStatus struct {
	// Phase is the operator's own view of this cluster.
	// +optional
	Phase StorageClusterPhase `json:"phase,omitempty"`

	// Step is the position of the creation machine. The value is one of the
	// steps that machine declares.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state in ['Claiming','CheckingControlPlane','ResolvingConfig','Creating','Adopting','Persisting']",message="unknown step"
	// +optional
	Step statemachine.KubeSnapshot `json:"step,omitempty"`

	// UUID is the backend cluster UUID. Empty means the cluster has not been
	// created or adopted, and non-empty means steady state. On a supercluster
	// it is the aggregate's identifier, the object's metadata.uid, which a
	// StorageClass names in cluster_id and the control plane does not know.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// ClusterName is the resolved backend name.
	// +optional
	ClusterName string `json:"clusterName,omitempty"`

	// NQN is the cluster subsystem qualified name.
	// +optional
	NQN string `json:"nqn,omitempty"`

	// ErasureCodingScheme is the active layout, rendered as ndcs, an x, and
	// npcs: a two-plus-one cluster reads 2x1.
	// +optional
	ErasureCodingScheme string `json:"erasureCodingScheme,omitempty"`

	// Status is the lifecycle the control plane reports, and its values are the
	// control plane's, which is why they are neither PascalCase nor constrained
	// by an Enum here.
	// +optional
	Status string `json:"status,omitempty"`

	// Configured records that initial setup completed.
	// +optional
	Configured bool `json:"configured,omitempty"`

	// Rebalancing is the control plane's report that a rebalance is in
	// progress, which is one of the two conditions that hold a node operation.
	// +optional
	Rebalancing *bool `json:"rebalancing,omitempty"`

	// MaxFaultTolerance is how many nodes may be simultaneously offline without
	// violating redundancy, as the control plane reports it.
	// +optional
	MaxFaultTolerance *int32 `json:"maxFaultTolerance,omitempty"`

	// MaxConcurrentWorkerRestarts is the worker cap in force: the one
	// spec.maxConcurrentWorkerRestarts states, and absent when it states none.
	// What the storage can afford is maxFaultTolerance, and the maintenance
	// gate applies the two apart.
	// +optional
	MaxConcurrentWorkerRestarts *int32 `json:"maxConcurrentWorkerRestarts,omitempty"`

	// VolumeMoveGeneration is incremented by every migration reaching its
	// successful terminal phase and by nothing else, so it only grows.
	// +optional
	VolumeMoveGeneration *int64 `json:"volumeMoveGeneration,omitempty"`

	// RealignedGeneration is the generation the last successfully requested
	// realignment covers. A realignment is outstanding while
	// volumeMoveGeneration exceeds it. The value recorded is the one read
	// before the request was sent, which is what that realignment can actually
	// account for: a migration completing while the request is in flight raises
	// volumeMoveGeneration past it and correctly leaves another realignment
	// outstanding.
	// +optional
	RealignedGeneration *int64 `json:"realignedGeneration,omitempty"`

	// LastDataRealignmentAt is when a realignment was last requested, and it is
	// what the configured interval spaces requests against.
	// +optional
	LastDataRealignmentAt *metav1.Time `json:"lastDataRealignmentAt,omitempty"`

	// Tasks are the control plane's running and pending jobs, capped at twenty
	// and in the order the control plane reports them, which is not newest
	// first. Completed and canceled tasks are not here: they leave the list and
	// become events, so the length tracks concurrency rather than history.
	// +kubebuilder:validation:MaxItems=20
	// +optional
	Tasks []ClusterTask `json:"tasks,omitempty"`

	// Conditions are the cluster's problems that last, one per type: True
	// while the problem is open, with the time it opened, and False with
	// reason Resolved once it is over. BelowFloor is a cluster whose online
	// resources are below an erasure-coding resource floor. They are read from
	// the control plane's state, and an event is recorded each time one opens
	// or is resolved.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// OpenProblems lists every problem open now on the cluster and its
	// StorageNodes, so whether anything is wrong is one read: the conditions
	// above, and those of the nodes, that are True.
	// +optional
	OpenProblems *OpenProblems `json:"openProblems,omitempty"`

	// ProvisioningSlots are the workers whose node add is outstanding. The list
	// is the metadata of the Provisioning phase, and it is also the mutex that
	// caps concurrent adds at spec.storageNodes.nodeProvisioningBudget.
	//
	// It is one list on one object because that is what makes taking a slot
	// atomic. A node takes one with an optimistic-locked patch of this field, so
	// exactly one node wins a given resourceVersion and every other is told to
	// count again. A slot recorded per node could not do that: six objects carry
	// six resourceVersions, and two nodes reading a cold cache would both see the
	// same one free and both take it.
	//
	// A worker rather than an object is what holds a slot, because one POST adds
	// every socket of a worker and a two-socket host must consume one slot.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	ProvisioningSlots []ProvisioningSlot `json:"provisioningSlots,omitempty"`

	// FailureDomains maps each failure-domain label the cluster's nodes declare
	// (StorageNode.spec.config.failureDomain) to the integer the control plane
	// identifies that domain by. A deployment adds an entry for every label it
	// introduces, both when it creates the cluster and when it grows one, and
	// never changes or removes an entry: the control plane has already placed
	// data by that index. A label that is a number keeps that number as its
	// index when the number is free. A cluster holds at most 256 failure
	// domains, and a deployment that would exceed that is refused before it is
	// approved.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=256
	// +optional
	FailureDomains []FailureDomainIndex `json:"failureDomains,omitempty"`

	// ActiveOpsRef names the StorageClusterOps currently allowed to operate on
	// this cluster. Empty when none is running.
	// +optional
	ActiveOpsRef string `json:"activeOpsRef,omitempty"`

	// RebalancingMetrics is written by the auto-rebalancer each evaluation
	// cycle.
	// +optional
	RebalancingMetrics *RebalancingMetrics `json:"rebalancingMetrics,omitempty"`

	// ServiceClasses are the cluster's service classes besides Default as the
	// control plane last reported them. Written only while spec.serviceClasses
	// is set.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	// +optional
	ServiceClasses []ServiceClassStatus `json:"serviceClasses,omitempty"`

	// Message is the reason the phase is what it is: one sentence, replaced as
	// the cluster moves, and never a log.
	// +optional
	Message string `json:"message,omitempty"`

	// Arbitration is the two-node arbiter's record as the operator last read
	// it; set only when spec.enableArbitration is on.
	// +optional
	Arbitration *ArbitrationStatus `json:"arbitration,omitempty"`

	// Stretched is this site's view of its stretched cluster, read from the
	// control plane; set only when spec.stretched is.
	// +optional
	// +simplyblock:invisible
	Stretched *StretchedStatus `json:"stretched,omitempty"`

	// Array is the registration of a multi-attach cluster's storage array.
	// +optional
	Array *StorageArrayStatus `json:"array,omitempty"`

	// Role is what this cluster is within a supercluster: Standalone,
	// Supercluster, or PlacementGroup for a member.
	// +optional
	Role StorageClusterRole `json:"role,omitempty"`

	// WorkloadNames are the names this cluster's workload is reached by,
	// recorded before the workload exists and never changed afterward,
	// because every storage node's hostname is built from them. A cluster
	// created before they were recorded is given the constant names.
	// +optional
	WorkloadNames *WorkloadNames `json:"workloadNames,omitempty"`

	// Members is each member as last read, on a supercluster only.
	// +optional
	// +listType=map
	// +listMapKey=name
	Members []SuperclusterMemberStatus `json:"members,omitempty"`

	// MemberCount is the number of members, on a supercluster only.
	// +optional
	MemberCount *int32 `json:"memberCount,omitempty"`

	// Capacity is the members' capacity summed, on a supercluster only.
	// +optional
	Capacity *AggregateCapacity `json:"capacity,omitempty"`

	// ControlPlaneEvents is how far the control plane's event log has been
	// recorded as Kubernetes events, so a restart neither records an entry
	// twice nor skips one unnoticed (design-control-plane-event-bridge.md §9).
	// +optional
	ControlPlaneEvents *ControlPlaneEventsStatus `json:"controlPlaneEvents,omitempty"`

	// ObservedGeneration is the generation the rest of this status was computed
	// from, so a stale status can be told from a current one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// WriteProtection is the distrib write-protection scheme the control plane
	// reports for the cluster. A StorageClusterOps SwitchWriteProtection moves
	// it from V1 to V2. Empty until the control plane has reported it.
	// +optional
	WriteProtection WriteProtectionVersion `json:"writeProtection,omitempty"`

	// DefaultSpdkImage is the SPDK image the control plane starts a node with
	// when nothing names one, which a node's desired image falls back to.
	// +optional
	DefaultSpdkImage string `json:"defaultSpdkImage,omitempty"`

	// DefaultSpdkProxyImage is the SPDK proxy image the control plane starts a
	// node with when nothing names one.
	// +optional
	DefaultSpdkProxyImage string `json:"defaultSpdkProxyImage,omitempty"`
}

// OpenProblems are the problems open now on a cluster and its objects.
type OpenProblems struct {
	// Count is how many problems are open.
	Count int32 `json:"count"`
	// Critical is how many of them are critical: I/O is or may be failing.
	Critical int32 `json:"critical"`
	// Items are the open problems, the most severe and then the oldest first,
	// capped at twenty; Count is not capped.
	// +kubebuilder:validation:MaxItems=20
	// +optional
	Items []OpenProblem `json:"items,omitempty"`
}

// OpenProblem is one open problem: an object's condition that is True.
type OpenProblem struct {
	// Kind and Name are the object the problem is on, in this namespace.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Type is the condition type, e.g. BelowFloor or PortFenceLoop.
	Type string `json:"type"`
	// Severity is Critical or Warning.
	Severity string `json:"severity"`
	// Since is when the problem opened.
	Since metav1.Time `json:"since"`
	// Message is the condition's message.
	// +optional
	Message string `json:"message,omitempty"`
}

// PlacementStrategy is how the operator ranks the members of a supercluster
// when it places a new volume.
// +kubebuilder:validation:Enum=MostAvailableCapacity;LeastProvisioned;LeastVolumes
type PlacementStrategy string

const (
	// PlacementMostAvailableCapacity places a volume in the member with the most
	// free physical capacity.
	PlacementMostAvailableCapacity PlacementStrategy = "MostAvailableCapacity"

	// PlacementLeastProvisioned places a volume in the member with the lowest
	// ratio of provisioned to physical capacity.
	PlacementLeastProvisioned PlacementStrategy = "LeastProvisioned"

	// PlacementLeastVolumes places a volume in the member holding the fewest
	// volumes.
	PlacementLeastVolumes PlacementStrategy = "LeastVolumes"
)

// StorageClusterRole is what a StorageCluster is within a supercluster.
// +kubebuilder:validation:Enum=Standalone;Supercluster;PlacementGroup
type StorageClusterRole string

const (
	// StorageClusterRoleStandalone is an ordinary cluster that belongs to no
	// supercluster.
	StorageClusterRoleStandalone StorageClusterRole = "Standalone"

	// StorageClusterRoleSupercluster is a cluster made of member clusters, with
	// no nodes of its own.
	StorageClusterRoleSupercluster StorageClusterRole = "Supercluster"

	// StorageClusterRolePlacementGroup is an ordinary cluster that belongs to
	// a supercluster, one of the groups its volumes are placed in.
	StorageClusterRolePlacementGroup StorageClusterRole = "PlacementGroup"
)

// SuperclusterPlacement is how a supercluster places new volumes.
type SuperclusterPlacement struct {
	// Strategy ranks the members that can take a new volume. Defaults to
	// MostAvailableCapacity.
	// +kubebuilder:default=MostAvailableCapacity
	// +optional
	// +k8s:immutable
	// +simplyblock:advanced
	Strategy PlacementStrategy `json:"strategy,omitempty"`
}

// SuperclusterSpec makes a StorageCluster a supercluster: one cluster to
// Kubernetes, made of the member clusters whose superclusterRef names it.
type SuperclusterSpec struct {
	// Placement is how new volumes are placed among the members.
	// +optional
	Placement *SuperclusterPlacement `json:"placement,omitempty"`
}

// AggregateCapacity is capacity summed over a supercluster's members, in bytes.
type AggregateCapacity struct {
	// TotalBytes is the physical capacity.
	// +optional
	TotalBytes *int64 `json:"totalBytes,omitempty"`

	// UsedBytes is the physical capacity in use.
	// +optional
	UsedBytes *int64 `json:"usedBytes,omitempty"`

	// ProvisionedBytes is the capacity promised to volumes.
	// +optional
	ProvisionedBytes *int64 `json:"provisionedBytes,omitempty"`
}

// WorkloadNames are the Services a cluster's storage nodes are reached through,
// their serving-certificate Secrets, and the suffix a node's hostname carries in
// both Services. A node's hostname is <worker><suffix>.<service>.<namespace>.svc.
type WorkloadNames struct {
	// NodeAPIService is the headless Service of the storage-node API.
	// +kubebuilder:validation:MaxLength=63
	NodeAPIService string `json:"nodeAPIService"`

	// NodeAPITLSSecret is the storage-node API's serving-certificate Secret.
	// +kubebuilder:validation:MaxLength=253
	NodeAPITLSSecret string `json:"nodeAPITLSSecret"`

	// SpdkProxyService is the headless Service of the SPDK proxy.
	// +kubebuilder:validation:MaxLength=63
	SpdkProxyService string `json:"spdkProxyService"`

	// SpdkProxyTLSSecret is the SPDK proxy's serving-certificate Secret.
	// +kubebuilder:validation:MaxLength=253
	SpdkProxyTLSSecret string `json:"spdkProxyTLSSecret"`

	// NodeLabelSuffix is appended to a node's hostname in both Services, so
	// that members of one supercluster on one worker have distinct hostnames.
	// Empty for every other cluster.
	// +kubebuilder:validation:MaxLength=4
	// +optional
	NodeLabelSuffix string `json:"nodeLabelSuffix,omitempty"`
}

// SuperclusterMemberStatus is one member as the supercluster last read it.
type SuperclusterMemberStatus struct {
	// Name is the member StorageCluster.
	Name string `json:"name"`

	// UUID is the member's backend cluster UUID, empty until it is created.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// Phase is the member's own phase.
	// +optional
	Phase StorageClusterPhase `json:"phase,omitempty"`

	// PlacementEligible says whether new volumes may be placed in this member:
	// placement not disabled, not being removed, serving, and holding every pool
	// of the supercluster.
	// +optional
	PlacementEligible bool `json:"placementEligible,omitempty"`

	// Capacity is the member's own capacity reading.
	// +optional
	Capacity *AggregateCapacity `json:"capacity,omitempty"`
}

// FailureDomainIndex is one failure-domain label and the control plane's index
// for it.
type FailureDomainIndex struct {
	// Name is the failure-domain label, as StorageNode.spec.config.failureDomain
	// spells it ("rack-b").
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Index is the integer sent to the control plane for every node in the
	// domain.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Required
	Index int32 `json:"index"`
}

// v1alpha2 is the storage version in the manifests this repository ships. A
// fresh install stores this shape from the first write and converts nothing; an
// upgrade of an existing cluster applies the same CRD with storage held at
// v1alpha1 and flips it with the storage rewrite once the conversion webhook is
// serving.
//
// The short name is stc because sc is StorageClass's. Two kinds may declare the
// same short name and the RESTMapper resolves it by discovery order, so
// `kubectl get sc` reaches storageclasses.storage.k8s.io and never this kind,
// and the operator writes a StorageClass per pool, which puts both kinds in
// every cluster this runs in.
// The name is bounded at 63 rather than at the 253 an object name may be,
// because it travels into label values this operator writes and cannot shorten:
// storage.simplyblock.io/cluster on every generated StorageClass and every
// mirrored StorageDevice, and io.simplyblock.storagenodeset on every worker the
// cluster claims. Where a name is copied into a label, the label's limit binds
// and not the object's (design-api-upgrade.md §19.1).
//
// It is a rule rather than a MaxLength marker because metadata.name is not this
// schema's field. It is one of the two metadata fields a validation rule can
// see, which is what makes the bound expressible at all (§19.4, §19.7), and the
// alternative is an overflow that surfaces as a reconcile retrying forever on a
// label write while the cluster says nothing about the name that caused it.
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="a StorageCluster name is at most 63 characters, because it is written into label values on StorageClasses, StorageDevices, and worker Nodes"
// +kubebuilder:storageversion
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=stc
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=".status.role"
// +kubebuilder:printcolumn:name="Members",type=integer,JSONPath=".status.memberCount",priority=1
// +kubebuilder:printcolumn:name="Step",type=string,JSONPath=".status.step.state"
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=".status.status"
// +kubebuilder:printcolumn:name="Problems",type=integer,JSONPath=".status.openProblems.count"
// +kubebuilder:printcolumn:name="Critical",type=integer,JSONPath=".status.openProblems.critical",priority=1
// +kubebuilder:printcolumn:name="EC",type=string,JSONPath=".status.erasureCodingScheme"
// +kubebuilder:printcolumn:name="FTT",type=integer,JSONPath=".status.maxFaultTolerance",priority=1
// +kubebuilder:printcolumn:name="UUID",type=string,JSONPath=".status.uuid"
// +kubebuilder:printcolumn:name="Site",type=string,JSONPath=".spec.stretched.site",priority=1
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=".spec.stretched.role",priority=1
// +kubebuilder:printcolumn:name="Peer-Online",type=integer,JSONPath=".status.stretched.peerNodesOnline",priority=1
// +kubebuilder:printcolumn:name="Site-Record",type=string,JSONPath=".status.stretched.siteRecord",priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// StorageCluster is one simplyblock backend cluster, or a supercluster that
// aggregates several of them. A backend cluster owns the storage nodes beneath
// it, the pools carved out of it, and the Kubernetes workload its nodes run as.
// A supercluster has no nodes: its members do.
type StorageCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageClusterSpec   `json:"spec,omitempty"`
	Status StorageClusterStatus `json:"status,omitempty"`
}

// Hub marks this version as the conversion hub for StorageCluster.
func (*StorageCluster) Hub() {}

// +kubebuilder:object:root=true

// StorageClusterList contains a list of StorageCluster.
type StorageClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StorageCluster{}, &StorageClusterList{})
}

// StorageNetworkSpec is how a storage cluster's SPDK pods reach their networks.
// The pods are on the host network (spdkOnHostNetwork), or on the pod network
// (podNetwork), which Multus data networks may add dedicated interfaces to. The
// host network excludes the rest.
//
// A ClusterDeploymentConfig's template embeds this type, and a draft takes any
// edit until it is approved, so the update rules are the
// StorageNodesSpec's rather than this type's.
// +kubebuilder:validation:XValidation:rule="(has(self.podNetwork) && self.podNetwork) || (has(self.spdkOnHostNetwork) && self.spdkOnHostNetwork)",message="one of podNetwork and spdkOnHostNetwork must be set"
// +kubebuilder:validation:XValidation:rule="!(has(self.podNetwork) && self.podNetwork && has(self.spdkOnHostNetwork) && self.spdkOnHostNetwork)",message="podNetwork and spdkOnHostNetwork are exclusive"
// +kubebuilder:validation:XValidation:rule="!has(self.data) || self.data.size() == 0 || (has(self.podNetwork) && self.podNetwork)",message="data networks require podNetwork: true"
// +kubebuilder:validation:XValidation:rule="!has(self.data) || self.data.all(a, self.data.exists_one(b, b.networkAttachmentRef.name == a.networkAttachmentRef.name))",message="data networks must name distinct NetworkAttachmentDefinitions"
type StorageNetworkSpec struct {
	// PodNetwork puts the SPDK pods on the cluster CNI's network. Alone, the pod's
	// one interface carries the RPC and the data, and a Service in front of the pod
	// is the address peers and clients hold, since the pod's own address changes on
	// every restart. The control plane keeps the Service and the ports it carries.
	// With data networks, the RPC stays on that interface and the data moves to the
	// networks' interfaces, whose addresses are stable, so no Service is kept.
	// +optional
	// +simplyblock:advanced
	PodNetwork bool `json:"podNetwork,omitempty"`

	// SpdkOnHostNetwork runs the SPDK pods on the host network, where they bind
	// host NICs. The NICs' names are not stated here, because a fleet's workers
	// do not agree on what their NICs are called: each node names its own in
	// its spec.config.dataInterfaces, which is allowed only in this mode.
	// +optional
	// +simplyblock:advanced
	SpdkOnHostNetwork bool `json:"spdkOnHostNetwork,omitempty"`

	// Data are the Multus networks the storage nodes serve volumes on, each a
	// NetworkAttachmentDefinition the pod attaches to besides the pod network, which
	// podNetwork must therefore state.
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +optional
	Data []StorageNetwork `json:"data,omitempty"`
}

// StorageNetwork is one data network a storage node's SPDK pod attaches to
// through a NetworkAttachmentDefinition.
type StorageNetwork struct {
	// NetworkAttachmentRef is the Multus NetworkAttachmentDefinition in the
	// namespace of the storage cluster, and the key the nodes' addresses and
	// status use. The pod attaches to it and takes the interface the definition's
	// plugin creates.
	// +kubebuilder:validation:Required
	NetworkAttachmentRef NetworkDefinitionReference `json:"networkAttachmentRef"`
}

// NetworkAddressPool is the subnet a network's node addresses are taken from.
// The operator gives each node of the namespace the first address of the range
// that no other node holds, and keeps it for the life of the node.
//
// +kubebuilder:validation:XValidation:rule="has(self.first) == has(self.last)",message="first and last are set together"
// +kubebuilder:validation:XValidation:rule="!has(self.first) || (cidr(self.subnet).containsIP(ip(self.first)) && cidr(self.subnet).containsIP(ip(self.last)))",message="first and last must lie inside subnet"
type NetworkAddressPool struct {
	// Subnet is the network's IPv4 subnet, such as 10.10.10.0/24. Its prefix
	// length is the one each node's address carries.
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:Pattern=`^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])/(3[0-2]|[12]?[0-9])$`
	// +kubebuilder:validation:Required
	Subnet string `json:"subnet"`

	// First is the lowest address the operator may hand out. Unset, the range
	// starts at the subnet's first host address. It is set together with Last.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])$`
	// +optional
	First string `json:"first,omitempty"`

	// Last is the highest address the operator may hand out. Unset, the range
	// ends at the subnet's last host address. It is set together with First.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])$`
	// +optional
	Last string `json:"last,omitempty"`
}

// NetworkDefinitionReference names a NetworkAttachmentDefinition in the
// namespace of the object that holds the reference.
type NetworkDefinitionReference struct {
	// Name is the definition's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// AddressPool is the range the operator takes each node's address on this
	// network from. Unset, the network takes the address the NIC the definition
	// moves holds on the worker.
	// +optional
	AddressPool *NetworkAddressPool `json:"addressPool,omitempty"`
}

// TalosMachineConfigMode is who writes a Talos worker's machine config, the
// huge-page pool and the kubelet's CPU topology.
// +kubebuilder:validation:Enum=Preprovisioned;Managed
type TalosMachineConfigMode string

const (
	// TalosMachineConfigPreprovisioned: the cluster's operator puts the pool
	// and the kubelet settings in the machine config before the node is
	// added; the node verifies them and applies nothing. The default.
	TalosMachineConfigPreprovisioned TalosMachineConfigMode = "Preprovisioned"
	// TalosMachineConfigManaged: the node patches the machine config through
	// the Talos API, with the os:admin credentials Secret in the namespace.
	TalosMachineConfigManaged TalosMachineConfigMode = "Managed"
)

// ControlPlaneEventsStatus is the position of the control-plane event bridge
// in this cluster's event log.
type ControlPlaneEventsStatus struct {
	// LastForwarded is the newest log entry recorded as an event.
	// +optional
	LastForwarded *ControlPlaneLogPosition `json:"lastForwarded,omitempty"`

	// LastGap is the most recent stretch of the log that may not have been
	// recorded, because more entries were written than the stream keeps while
	// the bridge was away.
	// +optional
	LastGap *ControlPlaneLogGap `json:"lastGap,omitempty"`
}

// ControlPlaneLogPosition is one entry of the control plane's event log.
type ControlPlaneLogPosition struct {
	// Date is when the control plane wrote the entry, to the microsecond:
	// entries are milliseconds apart, and a mark rounded to the second would
	// misplace every entry written later in that second.
	Date metav1.MicroTime `json:"date"`

	// ID is the entry's id, which orders entries written in the same
	// millisecond.
	ID string `json:"id"`
}

// ControlPlaneLogGap is a stretch of the log that may not have been recorded.
type ControlPlaneLogGap struct {
	// From is the last entry recorded before the gap.
	// +optional
	From *metav1.MicroTime `json:"from,omitempty"`

	// To is the first entry recorded after it.
	To metav1.MicroTime `json:"to"`
}
