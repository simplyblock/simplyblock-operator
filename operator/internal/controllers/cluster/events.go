// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The reasons this package emits events under.
//
// They are collected here rather than declared beside the code that raises them
// because a reason is a contract with whoever is reading `kubectl describe`: it
// is what an administrator greps for and what an alert matches on, so it
// outlives the function that happens to raise it today.
//
// Events need a target object and both kinds are their own. An event about the
// cluster's own reconcile goes on the StorageCluster, which is what an
// administrator has open. An event about an operation goes on the
// StorageClusterOps, which outlives the operation as its record.
//
// design-storagecluster.md §10.1 is the specification.

package cluster

const (
	// FDBNotReady says the control plane is not ready to accept a creation.
	FDBNotReady = "FDBNotReady"
	// BackupCredentialsError says the Secret spec.backup names cannot be
	// resolved: missing, unreadable, or lacking the two keys.
	BackupCredentialsError = "BackupCredentialsError"
	// InvalidConfig says a user-supplied field failed validation, which today
	// means a URL that does not resolve to an external address.
	InvalidConfig = "InvalidConfig"
	// ClusterCreationFailed carries the control plane's own refusal, status and
	// body, so the cause is visible in `kubectl describe` without reading the
	// operator's log.
	ClusterCreationFailed = "ClusterCreationFailed"
	// ClusterAdopted says an existing backend cluster was taken over rather
	// than created, which is the difference between a migration and a mistake.
	ClusterAdopted = "ClusterAdopted"

	// PeerClusterMissing says a follower site is waiting for its leader: the
	// backend cluster does not exist yet, or the credentials to adopt it have not
	// been delivered. A follower never creates the cluster itself.
	PeerClusterMissing = "PeerClusterMissing"
	// SyncReplicationMismatch says a follower was pointed at a backend cluster
	// that is not a sync-replication cluster, which no stretched cluster can be;
	// the adoption is refused rather than joining it.
	SyncReplicationMismatch = "SyncReplicationMismatch"
	// FlexGeometryMismatch says the backend cluster to be adopted was created
	// with a flex geometry the spec does not state. Both are fixed at create, so
	// the adoption is refused rather than leaving an object that misstates the
	// cluster's layout and cannot be corrected.
	FlexGeometryMismatch = "FlexGeometryMismatch"
	// ForeignNodeOnSite says a follower's site already has a node in the backend
	// cluster that none of this site's StorageNodes is, so another installation
	// holds the site; the adoption is held rather than putting two operators on
	// one site's nodes.
	ForeignNodeOnSite = "ForeignNodeOnSite"
	// SiteRecordChanged says the control plane's record of a lost site changed:
	// a site was recorded out, its drain or fence moved on, or it returned.
	SiteRecordChanged = "SiteRecordChanged"
	// SiteLinkChanged says whether the site link reaches the other site's
	// operator changed: Normal when it does, Warning when it stops.
	SiteLinkChanged = "SiteLinkChanged"
	// RoleChanged says this site's stretched role changed, which moves the
	// cluster-wide operations to or from this site's operator.
	RoleChanged = "RoleChanged"

	// RoleConflict holds a follower handed a cluster whose record names the
	// follower's own site as leader.
	RoleConflict = "RoleConflict"

	// LeaderSiteRecorded says the leader wrote its site to the cluster record.
	LeaderSiteRecorded = "LeaderSiteRecorded"

	// BackupConfigured says spec.backup was sent to the control plane and
	// accepted: the cluster had no backup configuration, and now does. It
	// fires once for a given cluster; a later edit of spec.backup moves the
	// store and is BackupStoreChangeStarted.
	BackupConfigured = "BackupConfigured"

	// BackupStoreChangeStarted says an edited spec.backup was sent to the
	// control plane and it started moving the cluster's store there: it copies
	// the objects of the old bucket into the new one, then repoints the backups
	// and the storage nodes. The move shows in status.tasks until it ends, and
	// backups, restores, and deletes wait for it. The old bucket is left as it is.
	BackupStoreChangeStarted = "BackupStoreChangeStarted"

	// BackupConfigRefused says spec.backup was sent to the control plane and
	// refused as invalid (the credentials or the location itself, or a store
	// the objects already in the bucket cannot be read from), quoting its
	// message. Not fired for a conflict -- a move already in progress, or a
	// control plane that predates moves and already holds a store -- which
	// carries nothing to report.
	BackupConfigRefused = "BackupConfigRefused"

	// WorkerUnreachable holds a follower one of whose workers the control plane
	// cannot reach.
	WorkerUnreachable = "WorkerUnreachable"

	// TaskCompleted and TaskCanceled are what remains of a control-plane task
	// once it leaves status.tasks. The list is a window on the present and
	// these are the record that something happened in it.
	TaskCompleted = "TaskCompleted"
	TaskCanceled  = "TaskCanceled"

	// DevicesGrown, DevicesNotGrown, and DeviceShrunk report a GrowDevices: the
	// factor every data device grew by and the capacity left unused, why
	// nothing grew, and a warning per device whose block device shrank.
	DevicesGrown    = "DevicesGrown"
	DevicesNotGrown = "DevicesNotGrown"
	DeviceShrunk    = "DeviceShrunk"

	// TaskGaveUp is a task that left the window having been restarted, which is
	// the control plane reporting a failure rather than a finish. Its own status
	// says done either way, so the retry count is what separates them, and the
	// schema says as much: it is the one number that separates a task that is
	// slow from one that is failing.
	TaskGaveUp = "TaskGaveUp"

	// The operation reasons, raised on the StorageClusterOps rather than the
	// cluster.
	//
	// OperationSucceeded is one reason for all seven actions rather than one
	// each: the action is already in spec.action and on a print column, so
	// encoding it in the reason name tells a reader nothing and gives anyone
	// alerting on completion seven reasons to match instead of one.
	OperationQueued    = "OperationQueued"
	OperationStarted   = "OperationStarted"
	OperationSucceeded = "OperationSucceeded"
	OperationFailed    = "OperationFailed"
	OperationAborted   = "OperationAborted"

	// AbortRefused says spec.abort arrived at a step that cannot be stopped.
	AbortRefused = "AbortRefused"
	// RoleLost is a cluster-wide operation ended because a role swap made its
	// cluster a stretched cluster's follower site, whose leader now runs the
	// cluster's cluster-wide operations. Raised only where the operation can
	// still be stopped; one the control plane is part-way through runs on.
	RoleLost = "RoleLost"

	// StepDeadlineExceeded distinguishes an operation still working from one
	// that stopped, which is the distinction status.message cannot express.
	StepDeadlineExceeded = "StepDeadlineExceeded"

	// PeerNodeNotOnline is the load-bearing one. Holding a rolling restart for
	// a peer is correct behavior, and without an event it is indistinguishable
	// from a stalled controller.
	PeerNodeNotOnline = "PeerNodeNotOnline"

	// NodeRestarted says the walk advanced to the next node.
	NodeRestarted = "NodeRestarted"

	// NodeSkipped says the walk passed over a node without restarting it,
	// because the control plane stopped listing it or its removal started
	// after the walk was planned.
	NodeSkipped = "NodeSkipped"

	// BatchShortened says the control plane refused to shut down a later node
	// of a failure domain the walk was taking down together, so the nodes
	// already down are restarted without it and it is walked afterward.
	BatchShortened = "BatchShortened"

	// NodeCurrent says an OutOfDate walk passed over a node because it already
	// ran its desired images when the walk reached it.
	NodeCurrent = "NodeCurrent"

	// ImageMismatch says a node came back from the walk's restart on images
	// other than its desired ones, so the walk stopped.
	ImageMismatch = "ImageMismatch"

	// FailureDomainNotReady says an activation is waiting because the cluster's
	// failure domains do not yet hold an equal number of hosts.
	FailureDomainNotReady = "FailureDomainNotReady"

	// StripeNodesNotReady says an activation is waiting because the cluster has
	// fewer storage nodes than its erasure-coding scheme needs. Nothing below the
	// operator reports it: the control plane's own activation gate counts devices
	// rather than nodes.
	StripeNodesNotReady = "StripeNodesNotReady"

	// ActivationRetried says the control plane gave up on an activation it had
	// accepted and the operator asked again. The control plane reports that
	// failure nowhere but in the cluster's status falling back, so this event is
	// the only record that an attempt was made and lost.
	ActivationRetried = "ActivationRetried"

	// ArrayRegistered says the control plane connected to a multi-attach
	// cluster's storage array with the current spec and login and saved it.
	ArrayRegistered = "ArrayRegistered"
	// ArrayRegistrationRefused says the array was not registered: its login
	// could not be read, or the control plane could not connect with it.
	// Storage nodes are not added until it is.
	ArrayRegistrationRefused = "ArrayRegistrationRefused"
	// ArrayLUNsGrown says every LUN of the cluster was grown to the size of
	// spec.multiAttach.array.lunSize, and the cluster's devices with them.
	ArrayLUNsGrown = "ArrayLUNsGrown"
	// ArrayLUNGrowthFailed says the LUNs could not all be grown to lunSize;
	// the growth is repeated, and a LUN that already has the size is left
	// alone.
	ArrayLUNGrowthFailed = "ArrayLUNGrowthFailed"

	// ServiceClassesApplied says spec.serviceClasses differed from what the
	// control plane held and was sent to it.
	ServiceClassesApplied = "ServiceClassesApplied"

	// ServiceClassesRefused carries the control plane's refusal of
	// spec.serviceClasses, typically a class that is still used by a volume.
	// The change is retried on every sync until the spec or the volumes move.
	ServiceClassesRefused = "ServiceClassesRefused"

	// ServiceClassesUnsupported says the control plane is too old to configure
	// service classes, so spec.serviceClasses is not applied.
	ServiceClassesUnsupported = "ServiceClassesUnsupported"

	// WorkloadNamesNotRecorded says the control plane created the cluster
	// without the workload names it was sent, so its nodes would be reached by
	// names the cluster's Services do not carry.
	WorkloadNamesNotRecorded = "WorkloadNamesNotRecorded"

	// The supercluster's events, emitted on the supercluster, which is the
	// object an administrator reads and the one that outlives any member.

	// MemberAdded says a member cluster joined the supercluster.
	MemberAdded = "MemberAdded"

	// MemberPlacementChanged says a member left placement or returned to it.
	MemberPlacementChanged = "MemberPlacementChanged"

	// AggregateCapacityThreshold says the members' combined capacity crossed
	// the supercluster's warning or critical threshold.
	AggregateCapacityThreshold = "AggregateCapacityThreshold"
)

// Control-plane status reasons, raised on the StorageCluster once, when the
// control plane's own word for the cluster changes, under the SyncStatus
// action. The Warnings are a cluster serving less than before.
const (
	// actionSyncStatus is the operation these report: reading the cluster's
	// state from the control plane.
	actionSyncStatus = "SyncStatus"
	// clusterStatusReadOnly is the control plane's word for a cluster that
	// takes no writes, which the phase reads as Degraded.
	clusterStatusReadOnly = "read_only"

	ClusterDegraded    = "ClusterDegraded"
	ClusterReadOnly    = "ClusterReadOnly"
	ClusterSuspended   = "ClusterSuspended"
	ClusterUnavailable = "ClusterUnavailable"
	ClusterRecovered   = "ClusterRecovered"
)
