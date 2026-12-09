package twonode

// The events a StorageFenceRemediation records, each once, when the change it
// reports is written to the remediation's status. The worker is the related
// object of every one.
const (
	// EventOutOfServiceTainted: the remediation put the out-of-service taint on
	// a fenced worker, so its pods are force-deleted and volumes force-detached.
	EventOutOfServiceTainted = "OutOfServiceTainted"
	// EventOutOfServiceTaintAdopted: the worker already carried an
	// out-of-service taint someone else set; it is left to them.
	EventOutOfServiceTaintAdopted = "OutOfServiceTaintAdopted"
	// EventOutOfServiceTaintRemoved: the remediation took its taint off as it
	// was deleted.
	EventOutOfServiceTaintRemoved = "OutOfServiceTaintRemoved"
	// EventRemediationBlocked: volumes of another CSI driver are attached, which
	// the taint would force-detach unfenced; a person has to decide.
	EventRemediationBlocked = "RemediationBlocked"
	// EventRemediationPending: the fence is not confirmed yet, or the node is
	// not there; the message says which.
	EventRemediationPending = "RemediationPending"
)

// The operations those events report.
const (
	actionTaint        = "Taint"
	actionUntaint      = "Untaint"
	actionConfirmFence = "ConfirmFence"
)

// The events the arbitration reconciler records on the StorageCluster, each
// once, when the change is written to its status.
const (
	EventNodeFenced                  = "NodeFenced"
	EventNodeUnfenced                = "NodeUnfenced"
	EventArbitrationRecordUnreadable = "ArbitrationRecordUnreadable"
	EventArbitrationRecordReadable   = "ArbitrationRecordReadable"
	EventArbitrationNeedsTwoNodes    = "ArbitrationNeedsTwoNodes"
)
