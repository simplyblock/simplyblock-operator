// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// S3BucketReconciler drives one S3 bucket's backing volume from creation to
// Ready and back: the PersistentVolumeClaim, the NFSExport bound to it, and
// the per-node mount deliveries that make its gateway's pods see it
// (design-bucket-provisioning.md). Bucket delivery itself (listing the
// ObjectStore's gateway pods, diffing the node set, and calling
// DeliverBucket/WithdrawBucket) lives in s3bucket_delivery.go's own file,
// since it runs independently of the phase machine below: a gateway pod
// rescheduled mid-Ready still needs delivering to, and Ready has no
// outgoing edge for that to ride on.
package objectstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/bucketdelivery/bucketdeliveryrpc"
	"github.com/simplyblock/atlas/link"
	"github.com/simplyblock/atlas/statemachine"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// phase is an alias so the graph below reads as a table.
type phase = simplyblockv1alpha2.S3BucketPhase

const (
	phasePending      = simplyblockv1alpha2.S3BucketPhasePending
	phaseProvisioning = simplyblockv1alpha2.S3BucketPhaseProvisioning
	phaseReady        = simplyblockv1alpha2.S3BucketPhaseReady
	phaseDegraded     = simplyblockv1alpha2.S3BucketPhaseDegraded
	phaseDeleting     = simplyblockv1alpha2.S3BucketPhaseDeleting
)

// Condition types this reconciler sets. VolumeBound, ExportReady, and
// MountDelivered are design Appendix A's own names. ObjectStoreReady is the
// one gap in that list (the design named MountDelivered but not what covers
// spec.objectStoreRef resolving at all), added here rather than overloading
// ExportReady for an unrelated kind of not-found.
const (
	conditionVolumeBound    = "VolumeBound"
	conditionObjectStoreOK  = "ObjectStoreReady"
	conditionExportReady    = "ExportReady"
	conditionMountDelivered = "MountDelivered"
)

// Why a bucket went Degraded. Each one is both the condition's reason and the
// event's, and toDegraded maps them to the condition they belong on.
const (
	reasonObjectStoreNotFound = "ObjectStoreNotFound"
	reasonNoMatchingExport    = "NoMatchingExport"
	reasonExportDegraded      = "ExportDegraded"
	reasonMountDeliveryFailed = "MountDeliveryFailed"
)

// The controller's cadence, in one place so it can be read and tuned.
const (
	// No PersistentVolumeClaim is Bound yet. A StorageClass that never binds
	// one (design §9) is expected to retry forever rather than degrade, so
	// this is the only pace that case has.
	s3BucketPendingRequeue = 10 * time.Second
	// How long Provisioning may wait on an NFSExport appearing, becoming
	// Ready, and every node confirming mount delivery, before the bucket
	// degrades.
	s3BucketProvisioningDeadline = 5 * time.Minute
	// Come back with a re-read object after a write that bumped
	// resourceVersion, so status is not written over a copy already stale.
	s3BucketFreshCopyRequeue = time.Second
	// How often a Ready bucket's mount delivery is reasserted to every node
	// its gateway currently runs on, even with no triggering event. This is
	// what bounds design-bucket-provisioning.md Open Question 6: a node's
	// mount dying under a bucket (most commonly, the node rebooting) leaves
	// no trace this reconciler's own bookkeeping would otherwise notice,
	// since the gateway pod and its node placement stay exactly as
	// recorded. See reconcileMountDelivery's own doc comment
	// (s3bucket_delivery.go) for why the redundant calls this causes are
	// cheap, and why this is a stopgap rather than the fix.
	s3BucketMountResyncInterval = 5 * time.Minute
)

// S3BucketReconciler reconciles S3Bucket objects.
type S3BucketReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// Registry resolves a node name to its csi-link session, for bucket
	// delivery (s3bucket_delivery.go). Nil skips mount delivery for this
	// pass rather than erroring, so the kind works (PVC and NFSExport
	// phases only) before the csi-link hub is wired in.
	Registry PeerRegistry
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=s3buckets,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=s3buckets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=s3buckets/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=objectstores,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=nfsexports,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *S3BucketReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("s3bucket", req.NamespacedName)

	var bucket simplyblockv1alpha2.S3Bucket
	if err := r.Get(ctx, req.NamespacedName, &bucket); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !bucket.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.reconcileDelete(ctx, &bucket)
	}

	// Degraded is terminal on purpose, the same reason NFSExport's is: it is
	// reached by refusing to act, and retrying the refusal on a timer would
	// bury the event that explains it.
	if bucket.Status.Phase == phaseDegraded {
		return ctrl.Result{}, nil
	}

	if added, err := r.ensureFinalizer(ctx, &bucket); err != nil {
		return ctrl.Result{}, err
	} else if added {
		return ctrl.Result{RequeueAfter: s3BucketFreshCopyRequeue}, nil
	}

	sm, err := r.restore(ctx, &bucket)
	if err != nil {
		r.event(&bucket, corev1.EventTypeWarning, "PhaseUnrecognized",
			fmt.Sprintf("cannot restore phase %q", bucket.Status.Phase))
		return ctrl.Result{}, err
	}
	defer sm.Close()

	if sm.IsTerminal() {
		// Ready has no outgoing edge, but a gateway pod can still move to a
		// new node while this bucket sits there, so delivery reconciliation
		// runs regardless (I-07). Degraded is left alone: reached by
		// declining to act, and NFSExport's own Degraded carries the same
		// rule.
		if sm.CurrentState() == phaseReady {
			if err := r.reconcileCapacity(ctx, &bucket); err != nil {
				return ctrl.Result{}, err
			}
			export, err := r.matchingNFSExport(ctx, &bucket)
			if err != nil {
				return ctrl.Result{}, err
			}
			if _, err := r.reconcileMountDelivery(ctx, &bucket, export); err != nil {
				return ctrl.Result{}, err
			}
			// Requeue on a fixed cadence rather than ctrl.Result{}: this is
			// what makes reconcileMountDelivery's resync (its own doc
			// comment) actually periodic instead of only re-running when
			// some other event happens to touch this bucket.
			return ctrl.Result{RequeueAfter: s3BucketMountResyncInterval}, nil
		}
		return ctrl.Result{}, nil
	}

	if sm.TimeoutReached() {
		reason, message := r.provisioningFailure(ctx, &bucket)
		return ctrl.Result{}, r.toDegraded(ctx, &bucket, sm, reason, message)
	}

	switch sm.CurrentState() {
	case phasePending:
		return r.reconcilePending(ctx, &bucket, sm, logger)
	case phaseProvisioning:
		return r.reconcileProvisioning(ctx, &bucket, sm, logger)
	default:
		// restore refuses to build a machine for an unknown phase, so this is
		// a known phase with nothing to do in it.
		return ctrl.Result{}, nil
	}
}

// reconcilePending ensures the backing PVC exists and waits for it to bind.
// The PVC create is the side effect. Nothing here needs an OnEnter hook
// because Pending is the graph's own starting point.
func (r *S3BucketReconciler) reconcilePending(
	ctx context.Context,
	bucket *simplyblockv1alpha2.S3Bucket,
	sm *statemachine.Machine[phase],
	logger logr,
) (ctrl.Result, error) {
	pvc, err := r.ensurePVC(ctx, bucket)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring the backing PersistentVolumeClaim: %w", err)
	}

	if pvc.Status.Phase != corev1.ClaimBound {
		r.event(bucket, corev1.EventTypeWarning, "PersistentVolumeClaimNotBound",
			fmt.Sprintf("waiting for PersistentVolumeClaim %s to bind", pvc.Name))
		if err := r.writeStatus(ctx, bucket, func(s *simplyblockv1alpha2.S3BucketStatus) {
			s.Phase = phasePending
			s.PersistentVolumeClaimName = pvc.Name
			meta.SetStatusCondition(&s.Conditions, metav1.Condition{
				Type: conditionVolumeBound, Status: metav1.ConditionFalse,
				Reason: "PersistentVolumeClaimNotBound", Message: "waiting for the backing claim to bind",
			})
		}); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: s3BucketPendingRequeue}, nil
	}

	logger.Info("backing claim bound, entering Provisioning", "pvc", pvc.Name)
	if err := sm.TransitionTo(ctx, phaseProvisioning); err != nil {
		return ctrl.Result{}, fmt.Errorf("transition to Provisioning: %w", err)
	}
	if err := r.writeStatus(ctx, bucket, func(s *simplyblockv1alpha2.S3BucketStatus) {
		s.Phase = phaseProvisioning
		s.PersistentVolumeClaimName = pvc.Name
		s.Message = "waiting for the NFSExport and mount delivery"
		setDeadline(s, sm)
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: conditionVolumeBound, Status: metav1.ConditionTrue, Reason: "PersistentVolumeClaimBound",
		})
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: s3BucketFreshCopyRequeue}, nil
}

// reconcileProvisioning waits on the ObjectStore existing, the NFSExport
// appearing and becoming Ready, and every node confirming delivery. Not
// every pass is a transition: most of them find nothing new and only
// re-poll.
func (r *S3BucketReconciler) reconcileProvisioning(
	ctx context.Context,
	bucket *simplyblockv1alpha2.S3Bucket,
	sm *statemachine.Machine[phase],
	logger logr,
) (ctrl.Result, error) {
	exists, err := r.objectStoreExists(ctx, bucket)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !exists {
		r.event(bucket, corev1.EventTypeWarning, reasonObjectStoreNotFound,
			fmt.Sprintf("ObjectStore %q does not exist", bucket.Spec.ObjectStoreRef))
		return ctrl.Result{}, r.toDegraded(ctx, bucket, sm, reasonObjectStoreNotFound,
			fmt.Sprintf("spec.objectStoreRef %q does not resolve to an ObjectStore", bucket.Spec.ObjectStoreRef))
	}

	export, err := r.matchingNFSExport(ctx, bucket)
	if err != nil {
		return ctrl.Result{}, err
	}
	if export == nil {
		// Bounded by the phase deadline, checked once per pass in Reconcile
		// before this is ever called.
		return ctrl.Result{RequeueAfter: s3BucketFreshCopyRequeue}, nil
	}

	if export.Status.Phase == simplyblockv1alpha2.NFSExportPhaseDegraded {
		return ctrl.Result{}, r.toDegraded(ctx, bucket, sm, reasonExportDegraded,
			fmt.Sprintf("NFSExport %s is Degraded: %s", export.Name, export.Status.Message))
	}
	if export.Status.Phase != simplyblockv1alpha2.NFSExportPhaseReady {
		if err := r.writeStatus(ctx, bucket, func(s *simplyblockv1alpha2.S3BucketStatus) {
			s.NFSExportName = export.Name
		}); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: s3BucketFreshCopyRequeue}, nil
	}

	complete, err := r.reconcileMountDelivery(ctx, bucket, export)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !complete {
		return ctrl.Result{RequeueAfter: s3BucketFreshCopyRequeue}, nil
	}

	logger.Info("provisioning satisfied, entering Ready", "export", export.Name)
	if err := sm.TransitionTo(ctx, phaseReady); err != nil {
		return ctrl.Result{}, fmt.Errorf("transition to Ready: %w", err)
	}
	if err := r.writeStatus(ctx, bucket, func(s *simplyblockv1alpha2.S3BucketStatus) {
		s.Phase = phaseReady
		s.NFSExportName = export.Name
		s.Message = ""
		s.PhaseDeadline = nil
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: conditionObjectStoreOK, Status: metav1.ConditionTrue, Reason: "ObjectStoreFound",
		})
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: conditionExportReady, Status: metav1.ConditionTrue, Reason: "NFSExportReady",
		})
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: conditionMountDelivered, Status: metav1.ConditionTrue, Reason: "AllNodesPublished",
		})
	}); err != nil {
		return ctrl.Result{}, err
	}
	r.event(bucket, corev1.EventTypeNormal, "BucketReady", fmt.Sprintf("bucket %s is ready", bucket.Spec.BucketName))
	// Observed exactly once per bucket: Ready has no outgoing edge, so this
	// transition runs exactly once in a bucket's lifetime, and only once the
	// status write above has already succeeded (a failed write returns
	// before reaching here, and the next pass re-enters Provisioning rather
	// than this code, since nothing was persisted).
	bucketProvisioningSeconds.WithLabelValues(bucket.Spec.ObjectStoreRef).
		Observe(time.Since(bucket.CreationTimestamp.Time).Seconds())
	return ctrl.Result{}, nil
}

// provisioningFailure names why Provisioning timed out, inspecting the same
// state advanceProvisioning reads. Called once, from Reconcile, when
// sm.TimeoutReached() is true.
func (r *S3BucketReconciler) provisioningFailure(
	ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket,
) (reason, message string) {
	if exists, err := r.objectStoreExists(ctx, bucket); err == nil && !exists {
		return reasonObjectStoreNotFound, fmt.Sprintf("spec.objectStoreRef %q does not resolve to an ObjectStore", bucket.Spec.ObjectStoreRef)
	}
	if export, err := r.matchingNFSExport(ctx, bucket); err == nil {
		if export == nil {
			return reasonNoMatchingExport, "no NFSExport appeared referencing the bound volume within the deadline"
		}
		if export.Status.Phase != simplyblockv1alpha2.NFSExportPhaseReady {
			return reasonNoMatchingExport, fmt.Sprintf("NFSExport %s did not reach Ready within the deadline", export.Name)
		}
	}
	// NFSExport is Ready, so the only thing left Provisioning could still be
	// waiting on is mount delivery.
	return reasonMountDeliveryFailed, "mount delivery was not confirmed on every node within the deadline"
}

// toDegraded parks the bucket and says why, in a condition and an event.
func (r *S3BucketReconciler) toDegraded(
	ctx context.Context,
	bucket *simplyblockv1alpha2.S3Bucket,
	sm *statemachine.Machine[phase],
	reason, message string,
) error {
	if err := sm.TransitionTo(ctx, phaseDegraded); err != nil {
		return fmt.Errorf("transition to Degraded: %w", err)
	}
	r.event(bucket, corev1.EventTypeWarning, reason, message)
	conditionType := conditionExportReady
	switch reason {
	case reasonObjectStoreNotFound:
		conditionType = conditionObjectStoreOK
	case reasonMountDeliveryFailed:
		conditionType = conditionMountDelivered
	}
	return r.writeStatus(ctx, bucket, func(s *simplyblockv1alpha2.S3BucketStatus) {
		s.Phase = phaseDegraded
		s.Message = message
		s.PhaseDeadline = nil
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: conditionType, Status: metav1.ConditionFalse, Reason: reason, Message: message,
		})
	})
}

// reconcileCapacity raises the backing PVC's requested storage to
// spec.capacityBytes when the spec asks for more. It never lowers it: the CRD
// rejects a decrease at admission, and a PVC cannot shrink in any case. The
// expansion itself is the CSI resizer's work, so the bucket stays Ready while
// it runs.
func (r *S3BucketReconciler) reconcileCapacity(ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket) error {
	var pvc corev1.PersistentVolumeClaim
	key := client.ObjectKey{Namespace: bucket.Namespace, Name: pvcNameFor(bucket.Spec.BucketName)}
	if err := r.Get(ctx, key, &pvc); err != nil {
		// A missing PVC has nothing to expand. Mount delivery, which runs
		// next, is what reports a Ready bucket whose volume is gone.
		return client.IgnoreNotFound(err)
	}
	current := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if bucket.Spec.CapacityBytes <= current.Value() {
		return nil
	}
	patch := client.MergeFrom(pvc.DeepCopy())
	if pvc.Spec.Resources.Requests == nil {
		pvc.Spec.Resources.Requests = corev1.ResourceList{}
	}
	pvc.Spec.Resources.Requests[corev1.ResourceStorage] = *resource.NewQuantity(bucket.Spec.CapacityBytes, resource.BinarySI)
	if err := r.Patch(ctx, &pvc, patch); err != nil {
		if apierrors.IsForbidden(err) {
			// The StorageClass does not allow expansion. Retrying cannot
			// change that, so the refusal is reported instead of returned.
			r.event(bucket, corev1.EventTypeWarning, "CapacityExpansionRefused",
				fmt.Sprintf("PVC %s cannot be expanded to %d bytes: %v", key.Name, bucket.Spec.CapacityBytes, err))
			return nil
		}
		return fmt.Errorf("expanding PVC %s to %d bytes: %w", key.Name, bucket.Spec.CapacityBytes, err)
	}
	r.event(bucket, corev1.EventTypeNormal, "CapacityExpanding",
		fmt.Sprintf("PVC %s requested storage raised from %s to %d bytes", key.Name, current.String(), bucket.Spec.CapacityBytes))
	return nil
}

// ensurePVC creates the backing PersistentVolumeClaim if it does not already
// exist, and returns the current copy either way. Idempotent: a reconcile
// that died between the create and the status write finds the claim already
// there on its next pass.
func (r *S3BucketReconciler) ensurePVC(
	ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket,
) (*corev1.PersistentVolumeClaim, error) {
	name := pvcNameFor(bucket.Spec.BucketName)
	var pvc corev1.PersistentVolumeClaim
	err := r.Get(ctx, client.ObjectKey{Namespace: bucket.Namespace, Name: name}, &pvc)
	switch {
	case err == nil:
		return &pvc, nil
	case !apierrors.IsNotFound(err):
		return nil, err
	}

	pvc = corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bucket.Namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			StorageClassName: &bucket.Spec.StorageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: *resource.NewQuantity(bucket.Spec.CapacityBytes, resource.BinarySI),
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(bucket, &pvc, r.Scheme); err != nil {
		return nil, fmt.Errorf("setting owner reference on PVC %s: %w", name, err)
	}
	if err := r.Create(ctx, &pvc); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: bucket.Namespace, Name: name}, &pvc); err != nil {
		return nil, err
	}
	return &pvc, nil
}

// matchingNFSExport finds the NFSExport bound to bucket's PVC, by reading the
// bound PersistentVolume's CSI volume handle and matching it against every
// NFSExport's spec.volumeRef. nil, nil when the PVC is not yet bound or no
// export matches it yet, both of which are waits rather than errors.
func (r *S3BucketReconciler) matchingNFSExport(
	ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket,
) (*simplyblockv1alpha2.NFSExport, error) {
	handle, err := r.boundVolumeHandle(ctx, bucket)
	if err != nil || handle == "" {
		return nil, err
	}

	var exports simplyblockv1alpha2.NFSExportList
	if err := r.List(ctx, &exports); err != nil {
		return nil, err
	}
	for i := range exports.Items {
		if exports.Items[i].Spec.VolumeRef == handle {
			return &exports.Items[i], nil
		}
	}
	return nil, nil
}

// boundVolumeHandle reads the CSI volume handle of bucket's backing PVC's
// bound PersistentVolume, empty when the PVC is not yet bound. Shared by
// matchingNFSExport and the delete path's withdrawal, which both need the
// same identity the NFSExport's own spec.volumeRef is matched against.
func (r *S3BucketReconciler) boundVolumeHandle(
	ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket,
) (string, error) {
	var pvc corev1.PersistentVolumeClaim
	if err := r.Get(ctx, client.ObjectKey{
		Namespace: bucket.Namespace, Name: pvcNameFor(bucket.Spec.BucketName),
	}, &pvc); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if pvc.Spec.VolumeName == "" {
		return "", nil
	}
	var pv corev1.PersistentVolume
	if err := r.Get(ctx, client.ObjectKey{Name: pvc.Spec.VolumeName}, &pv); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if pv.Spec.CSI == nil {
		return "", nil
	}
	return pv.Spec.CSI.VolumeHandle, nil
}

// objectStoreExists reports whether spec.objectStoreRef names an ObjectStore
// in the bucket's own namespace that is not being deleted.
func (r *S3BucketReconciler) objectStoreExists(
	ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket,
) (bool, error) {
	var store simplyblockv1alpha2.ObjectStore
	err := r.Get(ctx, client.ObjectKey{Namespace: bucket.Namespace, Name: bucket.Spec.ObjectStoreRef}, &store)
	switch {
	case err == nil:
		// An ObjectStore being deleted counts as missing: a new bucket must
		// not hold its delete open indefinitely (design §9).
		return store.DeletionTimestamp.IsZero(), nil
	case apierrors.IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}

// reconcileDelete releases the PVC and drops the finalizer, on every path
// including the one where nothing was ever provisioned, withdrawing the
// mount from every node status.mountDeliveredNodes still names first.
func (r *S3BucketReconciler) reconcileDelete(ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket) error {
	if !controllerutil.ContainsFinalizer(bucket, simplyblockv1alpha2.S3BucketFinalizer) {
		return nil
	}

	if bucket.Status.Phase != phaseDeleting {
		// Best-effort and not retried on its own: the finalizer release below
		// is what must complete, and a failed status write here only costs an
		// observer the Deleting phase label, not correctness.
		_ = r.writeStatus(ctx, bucket, func(s *simplyblockv1alpha2.S3BucketStatus) { s.Phase = phaseDeleting })
	}

	// Withdraw every delivered node before the PVC goes, per design §6: a
	// node told to unpublish after its volume is already gone has nothing
	// left to unpublish from.
	for _, node := range bucket.Status.MountDeliveredNodes {
		if r.Registry == nil {
			break
		}
		if err := r.withdrawFromNode(ctx, bucket, node); err != nil {
			return fmt.Errorf("withdrawing bucket from node %s: %w", node, err)
		}
	}

	if bucket.Status.PersistentVolumeClaimName != "" {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: bucket.Status.PersistentVolumeClaimName, Namespace: bucket.Namespace,
		}}
		if err := r.Delete(ctx, pvc); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting PersistentVolumeClaim %s: %w", pvc.Name, err)
		}
	}

	return r.releaseFinalizer(ctx, bucket)
}

// withdrawFromNode asks one node's CSI plugin to withdraw this bucket's
// mount. link.ErrNoSession is not an error here: a node that is not linked
// right now has nothing live to withdraw from either way, and the finalizer
// must still be able to complete while a node plugin is mid-rollout.
func (r *S3BucketReconciler) withdrawFromNode(
	ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket, node string,
) error {
	conn, err := r.Registry.Conn(link.NodePeer(node))
	if errors.Is(err, link.ErrNoSession) {
		return nil
	}
	if err != nil {
		return err
	}
	handle, err := r.boundVolumeHandle(ctx, bucket)
	if err != nil {
		return err
	}
	return bucketdeliveryrpc.Remote(conn).Withdraw(ctx, bucketdeliveryrpc.Bucket{
		Name:         bucket.Spec.BucketName,
		VolumeHandle: handle,
		MountPrefix:  gatewayMountPrefix(bucket.Namespace, bucket.Spec.ObjectStoreRef),
	})
}

// releaseFinalizer drops the bucket's finalizer against a fresh copy.
func (r *S3BucketReconciler) releaseFinalizer(ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh simplyblockv1alpha2.S3Bucket
		if err := r.Get(ctx, client.ObjectKeyFromObject(bucket), &fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		controllerutil.RemoveFinalizer(&fresh, simplyblockv1alpha2.S3BucketFinalizer)
		return r.Update(ctx, &fresh)
	})
}

// ensureFinalizer adds the finalizer if it is absent, reporting whether it wrote.
func (r *S3BucketReconciler) ensureFinalizer(
	ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket,
) (bool, error) {
	if controllerutil.ContainsFinalizer(bucket, simplyblockv1alpha2.S3BucketFinalizer) {
		return false, nil
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh simplyblockv1alpha2.S3Bucket
		if err := r.Get(ctx, client.ObjectKeyFromObject(bucket), &fresh); err != nil {
			return err
		}
		if controllerutil.ContainsFinalizer(&fresh, simplyblockv1alpha2.S3BucketFinalizer) {
			return nil
		}
		controllerutil.AddFinalizer(&fresh, simplyblockv1alpha2.S3BucketFinalizer)
		return r.Update(ctx, &fresh)
	})
	return err == nil, err
}

// restore rebuilds the phase machine from status. No entry hooks run: the
// transition into the phase already happened.
func (r *S3BucketReconciler) restore(
	ctx context.Context, bucket *simplyblockv1alpha2.S3Bucket,
) (*statemachine.Machine[phase], error) {
	snap := statemachine.Snapshot[phase]{State: bucket.Status.Phase}
	if bucket.Status.PhaseDeadline != nil {
		snap.Deadline = bucket.Status.PhaseDeadline.Time
	}
	return statemachine.NewFromSnapshot(ctx, s3BucketPhases(), snap)
}

// s3BucketPhases is the declared graph. An edge not written here is an error
// at the transition rather than a silent status write. Degraded has no
// exits, reached by refusing to act and left only by deleting the bucket,
// the same shape NFSExport's own Degraded already has in this manager.
func s3BucketPhases() statemachine.Config[phase] {
	return statemachine.Config[phase]{
		Initial: phasePending,
		States: map[phase]statemachine.StateDef[phase]{
			phasePending: {To: []phase{phaseProvisioning}},
			phaseProvisioning: {
				To: []phase{phaseReady, phaseDegraded},
				OnEnter: func(context.Context, phase, phase) (time.Duration, error) {
					return s3BucketProvisioningDeadline, nil
				},
			},
			phaseReady:    {To: []phase{}},
			phaseDegraded: {},
		},
	}
}

// writeStatus applies mutate to a freshly read copy, retrying on conflict.
// Re-reading is the point: a blind overwrite reverts a concurrent writer.
func (r *S3BucketReconciler) writeStatus(
	ctx context.Context,
	bucket *simplyblockv1alpha2.S3Bucket,
	mutate func(*simplyblockv1alpha2.S3BucketStatus),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh simplyblockv1alpha2.S3Bucket
		if err := r.Get(ctx, client.ObjectKeyFromObject(bucket), &fresh); err != nil {
			return err
		}
		mutate(&fresh.Status)
		fresh.Status.ObservedGeneration = fresh.Generation
		if err := r.Status().Update(ctx, &fresh); err != nil {
			return err
		}
		fresh.Status.DeepCopyInto(&bucket.Status)
		return nil
	})
}

// setDeadline copies the machine's bound into status, to outlive the process.
func setDeadline(s *simplyblockv1alpha2.S3BucketStatus, sm *statemachine.Machine[phase]) {
	snap := sm.Snapshot()
	if snap.Deadline.IsZero() {
		s.PhaseDeadline = nil
		return
	}
	s.PhaseDeadline = &metav1.Time{Time: snap.Deadline}
}

func (r *S3BucketReconciler) event(bucket *simplyblockv1alpha2.S3Bucket, kind, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(bucket, nil, kind, reason, reason, "%s", message)
	}
}

// logr is the sliver of logr.Logger this package's reconcile helpers use,
// named locally so they do not have to import logr just to accept it.
type logr interface {
	Info(msg string, keysAndValues ...any)
}

// s3BucketConcurrency is how many buckets reconcile at once. Each one is
// independent (design §7.3), so this is a throughput knob, not a correctness
// one.
const s3BucketConcurrency = 8

func s3BucketControllerOptions() controller.Options {
	return controller.Options{MaxConcurrentReconciles: s3BucketConcurrency}
}

// SetupWithManager wires the controller. Owns the PersistentVolumeClaim it
// creates, so a manual delete of it is noticed and repaired on the bucket's
// own reconcile. Watches the gateway Deployment's pods (read-only, design
// §7.2): a pod rescheduled to a new node is what every bucket naming that
// ObjectStore needs to react to within one reconcile (I-07), and nothing
// else would wake them for a change to an object this controller never
// owns.
func (r *S3BucketReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.S3Bucket{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, obj client.Object) []ctrlreconcile.Request {
				pod, ok := obj.(*corev1.Pod)
				if !ok {
					return nil
				}
				return r.bucketsForGatewayPod(ctx, pod)
			}),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				_, ok := obj.GetLabels()[gatewayInstanceLabel]
				return ok
			}))).
		WithOptions(s3BucketControllerOptions()).
		Complete(r)
}
