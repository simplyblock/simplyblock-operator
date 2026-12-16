// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What each step of a Restore actually does.
//
// Every perform here is idempotent and reports whether its step is finished, so
// a reconcile that arrives twice on one step converges rather than doubling its
// work. Where a step has a side effect that cannot be repeated, the guard is a
// status field written before it: status.restoredLvolID guards the restore
// request, and status.claimName guards the claim.
//
// The step that matters most is Validating, and the check that matters most in
// it is that the claim does not already exist. Restoring over a claim a workload
// is using would replace its data with the backup's, which is the single most
// destructive thing this band can do. The admission webhook refuses the ordinary
// mistake at creation and this refuses the interleaving, and both are needed:
// a claim can be created between the two.

package backup

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/controlplane"
	atlaskube "github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/pool"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// ProvisionedByAnnotation is the annotation the external provisioner selects
// on: it deletes a Released PersistentVolume with reclaim policy Delete only
// when this names its own driver, and leaves every other PV alone. A restored
// volume's PV is created by the operator, not provisioned by the driver, so
// without the annotation a deleted restored claim left its PV Released and
// its backend volume alive -- three restored members kept their consistency
// group occupied after the claims were gone, and the next restore into that
// name was refused (live 2026-10-20, regression_test/24). With it, deleting
// the claim deletes the volume, which is what reclaim policy Delete promises.
const ProvisionedByAnnotation = "pv.kubernetes.io/provisioned-by"

// The control plane's volume statuses a restore cares about, in its own
// spelling. restore_failed is what the tasks runner sets after exhausting every
// retry of the S3 transfer, and it is the only one of the two that is a verdict.
const (
	cpVolumeOnline        = utils.NodeStatusOnline
	cpVolumeRestoreFailed = "restore_failed"
)

// perform advances the current step, and reports whether it finished.
func (r *StorageBackupOpsReconciler) perform(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps, current step,
) (bool, error) {
	group := ops.IsGroupRestore()
	switch current {
	case stepValidating:
		return r.validate(ctx, ops)
	case stepRestoring:
		if group {
			return r.startGroupRestore(ctx, ops)
		}
		return r.startRestore(ctx, ops)
	case stepAwaitingVolume:
		return r.awaitVolume(ctx, ops)
	case stepAwaitingVolumes:
		return r.awaitGroupVolumes(ctx, ops)
	case stepBinding:
		if group {
			return r.bindGroup(ctx, ops)
		}
		return r.bind(ctx, ops)
	default:
		return false, fatalf("step %s belongs to no action this controller drives", current)
	}
}

// validate resolves every name the operation depends on and refuses the two
// conditions that make the rest of it impossible: a copy that does not exist,
// and a claim name that is already taken.
func (r *StorageBackupOpsReconciler) validate(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps,
) (bool, error) {
	restore := ops.Spec.Restore
	if restore == nil {
		return false, fatalf("action %s needs a spec.restore block and has none", ops.Spec.Action)
	}

	// A group restore names no single backup. It resolves the group backup, the
	// cluster, and the target pool here; the per-member copies are read by the
	// control plane rather than one at a time by this operation. It is placed
	// in the cluster it names, and a supercluster, which names none, refuses it.
	if ops.IsGroupRestore() {
		clusterID, err := r.clusterIDFor(ctx, ops)
		if err != nil {
			return false, fmt.Errorf("resolve cluster %s: %w", ops.Spec.ClusterRef.Name, err)
		}
		return r.validateGroup(ctx, ops, clusterID, restore)
	}

	var backup simplyblockv1alpha2.StorageBackup
	if err := r.Get(ctx,
		backupKey(ops), &backup); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fatalf("StorageBackup %s does not exist", ops.Spec.BackupRef.Name)
		}
		return false, err
	}
	switch backup.Status.Phase {
	case simplyblockv1alpha2.StorageBackupPhaseFailed:
		// A failed backup has no copy behind it, and it does not recover: it is
		// replaced by another backup rather than repaired.
		return false, fatalf("StorageBackup %s failed and has no copy to restore", backup.Name)
	case simplyblockv1alpha2.StorageBackupPhaseAvailable:
	default:
		// Still being written. Waiting is right rather than failing: the copy is
		// on its way to being restorable.
		return false, nil
	}

	clusterID, poolUUID, err := r.restoreTarget(ctx, ops, &backup)
	if err != nil {
		return false, err
	}

	if err := r.refuseExistingClaim(ctx, ops, restore.ClaimName); err != nil {
		return false, err
	}

	return true, r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageBackupOpsStatus) {
		status.ClusterID = clusterID
		status.BackupID = backup.BackupID()
		status.PoolUUID = poolUUID
		status.Message = fmt.Sprintf("Restoring backup %s into pool %s", backup.BackupID(), restore.TargetPool)
	})
}

// restoreTarget is the backend cluster and pool the restore lands in. A
// restore into a supercluster is placed among its members like a new volume
// (design-superclusters.md §9.5), and lands in the chosen member's backend
// pool of the target pool's name. The choice is recorded with the rest of
// Validating's results before the control plane is asked for anything, so a
// restart restores into the member chosen first.
func (r *StorageBackupOpsReconciler) restoreTarget(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps, backup *simplyblockv1alpha2.StorageBackup,
) (string, string, error) {
	restore := ops.Spec.Restore
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, clusterKey(ops), &cluster); err == nil && cluster.Spec.Supercluster != nil {
		return r.superclusterTarget(ctx, ops, &cluster, backup)
	}

	clusterID, err := r.clusterIDFor(ctx, ops)
	if err != nil {
		return "", "", fmt.Errorf("resolve cluster %s: %w", ops.Spec.ClusterRef.Name, err)
	}
	poolUUID, err := utils.ResolvePoolUUID(ctx, r.Client, clusterKey(ops).Namespace, ops.Spec.ClusterRef.Name, restore.TargetPool)
	if err != nil {
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, ReasonPoolNotFound, ReasonPoolNotFound,
			"The target pool %s could not be resolved: %v", restore.TargetPool, err)
		return "", "", fatalf("the target pool %s is not a pool of cluster %s: %v",
			restore.TargetPool, ops.Spec.ClusterRef.Name, err)
	}
	return clusterID, poolUUID, nil
}

// superclusterTarget chooses the member a restore into a supercluster lands
// in, or reads the one already chosen, and the member's backend pool.
func (r *StorageBackupOpsReconciler) superclusterTarget(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageBackupOps,
	supercluster *simplyblockv1alpha2.StorageCluster,
	backup *simplyblockv1alpha2.StorageBackup,
) (string, string, error) {
	restore := ops.Spec.Restore
	var target simplyblockv1alpha2.StoragePool
	key := client.ObjectKey{Namespace: supercluster.Namespace, Name: restore.TargetPool}
	if err := r.Get(ctx, key, &target); err != nil || target.Spec.ClusterRef != supercluster.Name {
		r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, ReasonPoolNotFound, ReasonPoolNotFound,
			"The target pool %s is not a pool of supercluster %s", restore.TargetPool, supercluster.Name)
		return "", "", fatalf("the target pool %s is not a pool of supercluster %s", restore.TargetPool, supercluster.Name)
	}

	memberUUID := ops.Status.ClusterID
	if memberUUID == "" {
		if r.Placement == nil {
			return "", "", fmt.Errorf("no placement service to choose a member of supercluster %s", supercluster.Name)
		}
		var size int64
		if copied := backup.Copy(); copied.Size != nil {
			size = *copied.Size
		}
		chosen, err := r.Placement.Choose(ctx, supercluster, restore.TargetPool, restore.ClaimName, size)
		if err != nil {
			return "", "", fmt.Errorf("choose a member of supercluster %s: %w", supercluster.Name, err)
		}
		memberUUID = chosen
	}

	members, err := utils.SuperclusterMembers(ctx, r.Client, supercluster)
	if err != nil {
		return "", "", err
	}
	for i := range members {
		if members[i].Status.UUID != memberUUID {
			continue
		}
		for _, row := range target.Status.Members {
			if row.Cluster == members[i].Name && row.UUID != "" {
				return memberUUID, row.UUID, nil
			}
		}
		return "", "", fmt.Errorf("pool %s is not in member %s yet", restore.TargetPool, members[i].Name)
	}
	return "", "", fmt.Errorf("cluster %s is no member of supercluster %s", memberUUID, supercluster.Name)
}

// refuseExistingClaim fails the operation when the claim it would produce is
// already there and is not this operation's own.
//
// A claim this operation already created is not a collision: a restart between
// creating the claim and recording the bind lands here a second time, and the
// label is what separates that from somebody else's claim of the same name.
func (r *StorageBackupOpsReconciler) refuseExistingClaim(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps, claimName string,
) error {
	var claim corev1.PersistentVolumeClaim
	err := r.Get(ctx, client.ObjectKey{Name: claimName, Namespace: ops.Namespace}, &claim)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if claim.Labels[RestoredByLabel] == ops.Name {
		return nil
	}

	r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, ReasonClaimExists, ReasonClaimExists,
		"Claim %s already exists and was not created by this operation, so the restore was refused",
		claimName)
	return fatalf("claim %s already exists; a restore never adopts a claim, because doing so would "+
		"replace a running workload's data with the backup's", claimName)
}

// startRestore asks the control plane for the copy back.
//
// Making this idempotent is the whole difficulty of the step, and a recorded
// identifier is not enough on its own: the request is made before the
// identifier can be written down, so a process that dies in between leaves a
// volume filling with nothing naming it, and a naive retry asks for a second
// one. The control plane's restore endpoint creates a volume every time it is
// called and has no way to be asked twice for the same one.
//
// What closes that window is the name. The volume is named after the operation's
// UID rather than after anything a user chose, so a pass that cannot find the
// identifier in status can still find the volume in the pool, and adopt it
// instead of asking again.
func (r *StorageBackupOpsReconciler) startRestore(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps,
) (bool, error) {
	if ops.Status.RestoredLvolID != "" {
		return true, nil
	}

	// A previous pass may have been answered and then died. Looking first costs
	// one listing per restore and is what keeps a retry from doubling the
	// storage the operation occupies.
	adopted, err := r.restoredVolumeByName(ctx, ops)
	if err != nil {
		return false, err
	}
	if adopted != "" {
		return true, r.recordRestoredVolume(ctx, ops, adopted,
			"A volume this operation had already asked for was adopted rather than restored again")
	}

	// The lookup above finds a volume only once the control plane lists it,
	// which is some time after it accepted the restore. The claim is what stops
	// a pass that read the operation before the previous one recorded its
	// volume from asking for a second one in that window.
	var lvolID string
	claimed, err := r.once(ctx, ops, func() error {
		var err error
		lvolID, err = r.API.RestoreBackup(ctx, ops.Status.ClusterID, controlplane.RestoreBackupParams{
			BackupID: ops.Status.BackupID,
			LvolName: restoredVolumeName(ops),
			Pool:     ops.Spec.Restore.TargetPool,
		})
		if err != nil {
			return fmt.Errorf("ask the control plane to restore backup %s: %w", ops.Status.BackupID, err)
		}
		return nil
	})
	if err != nil || !claimed {
		return false, err
	}

	return true, r.recordRestoredVolume(ctx, ops, lvolID,
		"The control plane accepted the restore and is filling the volume")
}

// recordRestoredVolume writes down which volume this operation is waiting on.
func (r *StorageBackupOpsReconciler) recordRestoredVolume(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps, volumeID, message string,
) error {
	return r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageBackupOpsStatus) {
		status.RestoredLvolID = volumeID
		status.Message = message
	})
}

// awaitVolume waits for the restored volume to become readable.
//
// The predicate is that the volume reports online, and it holds for every state
// beyond that too, which is what a coalescing stream requires: a volume observed
// past the transition still satisfies a step waiting for it. The one status that
// ends the operation is the verdict the tasks runner writes after giving up on
// the transfer.
func (r *StorageBackupOpsReconciler) awaitVolume(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps,
) (bool, error) {
	volume, err := r.API.Volume(ctx, r.restoredHandle(ops))
	if err != nil {
		return false, fmt.Errorf("read the restored volume %s: %w", ops.Status.RestoredLvolID, err)
	}

	switch volume.Status {
	case cpVolumeRestoreFailed:
		return false, fatalf("the control plane gave up transferring backup %s into volume %s",
			ops.Status.BackupID, ops.Status.RestoredLvolID)
	case cpVolumeOnline:
		return true, nil
	default:
		return false, nil
	}
}

// bind produces the claim the restore exists for.
//
// It is the last step on purpose. Restoring posts the request, AwaitingVolume
// waits for the data to be there, and only then is a claim written, so a restore
// that fails or is aborted earlier leaves no claim to leak and a claim that does
// exist has a restored volume behind it.
func (r *StorageBackupOpsReconciler) bind(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps,
) (bool, error) {
	restore := ops.Spec.Restore

	// Write-ahead. The claim carries no owner reference back to this operation,
	// so a crash between creating it and recording it would otherwise restart
	// into a claim of the right name the step cannot tell from somebody else's,
	// and the refusal above would then block the operation from finishing its
	// own work.
	if ops.Status.ClaimName == "" {
		if err := r.writeStatus(ctx, ops, func(status *simplyblockv1alpha2.StorageBackupOpsStatus) {
			status.ClaimName = restore.ClaimName
			status.PersistentVolumeName = restoredVolumeName(ops)
			status.Message = fmt.Sprintf("Binding the restored volume to claim %s", restore.ClaimName)
		}); err != nil {
			return false, err
		}
	}

	backup, err := r.backupOf(ctx, ops)
	if err != nil {
		return false, err
	}
	if err := r.ensurePersistentVolume(ctx, ops, backup); err != nil {
		return false, err
	}
	if err := r.ensureClaim(ctx, ops, backup); err != nil {
		return false, err
	}

	var claim corev1.PersistentVolumeClaim
	if err := r.Get(ctx,
		client.ObjectKey{Name: restore.ClaimName, Namespace: ops.Namespace}, &claim); err != nil {
		return false, err
	}
	return claim.Status.Phase == corev1.ClaimBound, nil
}

// ensurePersistentVolume writes the volume the claim binds to, pre-bound to that
// claim so that no other claim can take it.
//
// An existing volume of the same name that names a different claim or a
// different logical volume is not this operation's, and adopting it would hand a
// workload storage it did not ask for.
func (r *StorageBackupOpsReconciler) ensurePersistentVolume(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageBackupOps,
	backup *simplyblockv1alpha2.StorageBackup,
) error {
	name := restoredVolumeName(ops)
	handle := r.restoredHandle(ops)

	var existing corev1.PersistentVolume
	err := r.Get(ctx, client.ObjectKey{Name: name}, &existing)
	if err == nil {
		// Every one of these has to hold for the volume to be this operation's
		// own. The name carries the operation's UID, so a mismatch here is
		// close to impossible in practice, and checking anyway is what keeps the
		// step from binding a claim to storage somebody else is using.
		switch {
		case existing.Spec.CSI == nil || existing.Spec.CSI.VolumeHandle != string(handle):
			return fatalf("PersistentVolume %s already exists and names another volume", name)
		case existing.Labels[RestoredByLabel] != ops.Name:
			return fatalf("PersistentVolume %s already exists and was not created by this operation", name)
		case !claimRefMatches(existing.Spec.ClaimRef, ops):
			return fatalf("PersistentVolume %s already exists and is bound to another claim", name)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	connection, err := r.API.Connection(ctx, handle)
	if err != nil {
		return fmt.Errorf("read how to reach the restored volume %s: %w", ops.Status.RestoredLvolID, err)
	}
	attributes, err := atlaskube.CSIVolumeAttributes(handle, connection)
	if err != nil {
		return fmt.Errorf("build the volume attributes for %s: %w", ops.Status.RestoredLvolID, err)
	}

	storageClass, err := r.restoreStorageClassName(ctx, ops)
	if err != nil {
		return err
	}
	mountOptions, err := r.classMountOptions(ctx, storageClass)
	if err != nil {
		return err
	}

	size := restoredSize(backup)
	volume := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      map[string]string{RestoredByLabel: ops.Name},
			Annotations: map[string]string{ProvisionedByAnnotation: utils.CSIProvisioner},
		},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: storageClass,
			MountOptions:     mountOptions,
			Capacity:         corev1.ResourceList{corev1.ResourceStorage: size},
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeMode:       restoredVolumeMode(ops, backup),
			// Delete, matching what the driver provisions: a restored volume is
			// an ordinary volume from the moment it exists, and a claim deleted
			// later should not leave storage behind that nothing references.
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			ClaimRef: &corev1.ObjectReference{
				APIVersion: "v1",
				Kind:       "PersistentVolumeClaim",
				Name:       ops.Spec.Restore.ClaimName,
				Namespace:  ops.Namespace,
			},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:           utils.CSIProvisioner,
					VolumeHandle:     string(handle),
					VolumeAttributes: attributes,
					// The filesystem the source volume carried, so the restored
					// one mounts the way it was backed up instead of taking the
					// driver's default. Empty for a backup whose source volume
					// is gone, and the driver falls back in that case.
					FSType: backup.Source().FSType,
				},
			},
		},
	}
	if err := r.Create(ctx, volume); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// ensureClaim writes the claim the restore produces.
//
// It carries no owner reference to the operation, deliberately: a restore's
// product is data somebody asked to have back, and tying the two would mean
// deleting the audit record deleted the recovered volume. The label is what
// records where it came from, and it is also what the refusal above reads.
func (r *StorageBackupOpsReconciler) ensureClaim(
	ctx context.Context,
	ops *simplyblockv1alpha2.StorageBackupOps,
	backup *simplyblockv1alpha2.StorageBackup,
) error {
	restore := ops.Spec.Restore

	if adopted, err := r.claimIsOurs(ctx, ops, restore.ClaimName); err != nil || adopted {
		return err
	}

	// The request's labels first, so that the ownership marker cannot be
	// overridden by one of them. A claim carrying somebody else's value under
	// this key would fail the check above on the next pass and strand the
	// operation, and the key is the operator's rather than the request's.
	labels := map[string]string{}
	for key, value := range restore.ClaimLabels {
		labels[key] = value
	}
	labels[RestoredByLabel] = ops.Name

	storageClass, err := r.restoreStorageClassName(ctx, ops)
	if err != nil {
		return err
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        restore.ClaimName,
			Namespace:   ops.Namespace,
			Labels:      labels,
			Annotations: restore.ClaimAnnotations,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: ptr.To(storageClass),
			VolumeName:       restoredVolumeName(ops),
			VolumeMode:       restoredVolumeMode(ops, backup),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: restoredSize(backup)},
			},
		},
	}
	if err := r.Create(ctx, claim); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		// Somebody created a claim of this name between the check above and this
		// create. Treating that as success would bind a restore to a claim it
		// never made, which is the adoption the whole step exists to refuse, so
		// the object is read back and has to prove it is ours.
		adopted, err := r.claimIsOurs(ctx, ops, restore.ClaimName)
		if err != nil {
			return err
		}
		if !adopted {
			r.Recorder.Eventf(ops, nil, corev1.EventTypeWarning, ReasonClaimExists, ReasonClaimExists,
				"Claim %s was created by something else while the restore was binding, so the restore was refused",
				restore.ClaimName)
			return fatalf("claim %s was created by something else while this operation was binding it",
				restore.ClaimName)
		}
	}
	return nil
}

// restoreStorageClassName is the class the restored volume and its claim name.
//
// It is resolved through the pool's own assignment rather than derived from the
// pool's name, because a class is authored and a pool may have any number of
// them (design-storagepool.md §5). The restore has to name one, so it takes the
// pool's default class if it has one and otherwise the first assigned class in
// name order. A pool with no class at all fails the restore, which is better
// than writing a volume that names a class nothing will ever create.
func (r *StorageBackupOpsReconciler) restoreStorageClassName(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps,
) (string, error) {
	name, err := pool.ConsumingClassName(ctx, r.Client,
		clusterKey(ops).Namespace, ops.Spec.ClusterRef.Name, ops.Spec.Restore.TargetPool)
	if err != nil {
		return "", fatalf("the target pool %s has no StorageClass to restore into: %v",
			ops.Spec.Restore.TargetPool, err)
	}
	return name, nil
}

// classMountOptions returns the mount options of the named class, which the
// external provisioner would have copied onto a provisioned PV. A class that is
// gone yields none, as it would for any statically bound volume.
func (r *StorageBackupOpsReconciler) classMountOptions(ctx context.Context, name string) ([]string, error) {
	var class storagev1.StorageClass
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &class); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the storage class %s: %w", name, err)
	}
	return class.MountOptions, nil
}

// claimIsOurs reports whether a claim of this name exists and was created by
// this operation. It is the one question both the create path and the recovery
// path ask, and the label is what answers it: the claim carries no owner
// reference back to the operation, deliberately, so the marker is the only thing
// that separates this operation's work from somebody else's claim of the same
// name.
func (r *StorageBackupOpsReconciler) claimIsOurs(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps, claimName string,
) (bool, error) {
	var existing corev1.PersistentVolumeClaim
	err := r.Get(ctx, client.ObjectKey{Name: claimName, Namespace: ops.Namespace}, &existing)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if existing.Labels[RestoredByLabel] != ops.Name {
		return false, fatalf("claim %s exists and was not created by this operation", claimName)
	}
	return true, nil
}

// claimRefMatches reports whether a volume is pre-bound to the claim this
// operation produces.
func claimRefMatches(ref *corev1.ObjectReference, ops *simplyblockv1alpha2.StorageBackupOps) bool {
	return ref != nil &&
		ref.Name == ops.Spec.Restore.ClaimName &&
		ref.Namespace == ops.Namespace
}

// clusterKey is where the operation's cluster, and so its pool, is read from.
func clusterKey(ops *simplyblockv1alpha2.StorageBackupOps) types.NamespacedName {
	return ops.Spec.ClusterRef.In(ops.Namespace)
}

// backupKey is the StorageBackup the operation acts on.
func backupKey(ops *simplyblockv1alpha2.StorageBackupOps) types.NamespacedName {
	return ops.Spec.BackupRef.In(ops.Namespace)
}

// lockHolder is the name an operation holds its backup's lock under. It is the
// operation's name, qualified by its namespace when the backup is in another,
// because operations of one name in different namespaces can name one backup.
func lockHolder(ops *simplyblockv1alpha2.StorageBackupOps) string {
	if backupKey(ops).Namespace == ops.Namespace {
		return ops.Name
	}
	return ops.Namespace + "/" + ops.Name
}

// backupOf reads the operation's target, which the Binding step needs for the
// size and the filesystem the copy was taken with.
func (r *StorageBackupOpsReconciler) backupOf(
	ctx context.Context, ops *simplyblockv1alpha2.StorageBackupOps,
) (*simplyblockv1alpha2.StorageBackup, error) {
	var backup simplyblockv1alpha2.StorageBackup
	if err := r.Get(ctx,
		backupKey(ops), &backup); err != nil {
		return nil, err
	}
	return &backup, nil
}

// restoredSize is how big the restored claim is asked for, which is how big the
// copy is.
//
// The operation states no size, and that is the design rather than an omission:
// a restored volume is the size of the backup, and asking for a different one is
// either a truncation or a lie. A copy whose size the control plane never
// reported falls back to a gigabyte so that the claim is writable at all, and
// the volume behind it is whatever the control plane actually restored.
func restoredSize(backup *simplyblockv1alpha2.StorageBackup) resource.Quantity {
	if size := backup.Copy().Size; size != nil && *size > 0 {
		return *resource.NewQuantity(*size, resource.BinarySI)
	}
	return *resource.NewQuantity(1<<30, resource.BinarySI)
}

// restoredVolumeMode is the mode of the restored volume and its claim: the one
// the request names, else the one recorded from the source volume. Nil when
// neither says, which leaves the Kubernetes default of Filesystem.
func restoredVolumeMode(
	ops *simplyblockv1alpha2.StorageBackupOps, backup *simplyblockv1alpha2.StorageBackup,
) *corev1.PersistentVolumeMode {
	if mode := ops.Spec.Restore.VolumeMode; mode != "" {
		return &mode
	}
	if mode := backup.Source().VolumeMode; mode != "" {
		return &mode
	}
	return nil
}

// restoredVolumeName and the restored logical volume's name are both built from
// the operation's UID, so that two restores never collide and a name in the pool
// says which operation produced it.
func restoredVolumeName(ops *simplyblockv1alpha2.StorageBackupOps) string {
	return "restore-" + string(ops.UID)
}

// restoredHandle addresses the volume the control plane created for this
// operation.
func (r *StorageBackupOpsReconciler) restoredHandle(
	ops *simplyblockv1alpha2.StorageBackupOps,
) lvol.VolumeHandle {
	return lvol.NewVolumeHandle(ops.Status.ClusterID, ops.Status.PoolUUID, ops.Status.RestoredLvolID)
}
