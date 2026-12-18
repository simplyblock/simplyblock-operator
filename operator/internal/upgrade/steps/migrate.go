// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// §16's application-level migration: the changes no CRD conversion can carry.
//
// Every step here describes object by object, so the plan holds the claims, the
// policies, and the volumes a run would touch rather than a sentence about them.

package steps

import (
	"context"
	"fmt"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlaskube "github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/keys"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/retired"
)

// The identities of §16's steps.
const (
	IDRewriteKeys        upgrade.ID = "rewrite-annotation-keys"
	IDDeleteBackupImport upgrade.ID = "delete-backup-imports"
	IDCopyBackupPolicies upgrade.ID = "copy-backup-policies"
	IDAbsorbMigrations   upgrade.ID = "absorb-volume-migrations"
	IDAbsorbRestores     upgrade.ID = "absorb-backup-restores"
	IDNormalizeHandles   upgrade.ID = "normalize-volume-handles"
)

// Migrate returns §16's steps.
func Migrate() []upgrade.Step {
	return []upgrade.Step{
		rewriteKeys{},
		deleteBackupImports{},
		copyBackupPolicies{},
		settleVolumeMigrations{},
		absorbBackupRestores{},
		normalizeHandles{id: IDNormalizeHandles},
		retireBackupPolicies{},
		rewriteStorageVersions{},
	}
}

// rewriteKeys writes the new spelling of every §16.3 key an object carries.
//
// It is done rather than described because it needs nothing that does not
// exist. The inventory is data, the objects are discovered, and the write is
// additive: §16.3 leaves the old key in place for the deprecation window, so
// an operator still reading it keeps working and the step is safe to run
// before the release that stops.
type rewriteKeys struct{}

func (rewriteKeys) ID() upgrade.ID         { return IDRewriteKeys }
func (rewriteKeys) Stage() upgrade.Stage   { return upgrade.StageMigrate }
func (rewriteKeys) Phase() upgrade.Phase   { return upgrade.PhaseTransforming }
func (rewriteKeys) Requires() []upgrade.ID { return nil }

func (rewriteKeys) Description() string {
	return "writes the storage.simplyblock.io spelling of every key an object still carries under the old prefix"
}

// Describe reports the keys this object is missing the new spelling of.
func (r rewriteKeys) Describe(_ context.Context, _ *upgrade.Scope, subject upgrade.Subject) (*upgrade.Action, error) {
	missing := r.missing(subject)
	if len(missing) == 0 {
		return nil, nil
	}
	return &upgrade.Action{
		Rule:   IDRewriteKeys,
		Verb:   upgrade.VerbAnnotate,
		Object: subject.Ref,
		Detail: fmt.Sprintf("%d key(s): %s", len(missing), missing[0].oldKey+" → "+missing[0].newKey),
	}, nil
}

// Done claims an object that carries every new spelling it needs.
func (r rewriteKeys) Done(_ context.Context, _ *upgrade.Scope, subject upgrade.Subject) (bool, error) {
	if subject.IsUpgrade() || subject.Object == nil {
		return false, nil
	}
	return len(r.missing(subject)) == 0 && len(r.carried(subject)) > 0, nil
}

// Validate has nothing to refuse. The write adds a key beside one that is
// already there, so there is no state it can arrive in that makes it unsafe.
func (rewriteKeys) Validate(context.Context, *upgrade.Scope, upgrade.Subject) error { return nil }

// Apply writes the new keys, preserving each value verbatim.
func (r rewriteKeys) Apply(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	obj, ok := subject.Object.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("%T is not a Kubernetes object", subject.Object)
	}

	labels, annotations := obj.GetLabels(), obj.GetAnnotations()
	for _, rewrite := range r.missing(subject) {
		if rewrite.inLabels {
			labels = withKey(labels, rewrite.newKey, rewrite.value)
			continue
		}
		annotations = withKey(annotations, rewrite.newKey, rewrite.value)
	}
	obj.SetLabels(labels)
	obj.SetAnnotations(annotations)

	if err := s.Client.Update(ctx, obj); err != nil {
		return fmt.Errorf("writing the new keys: %w", err)
	}
	s.Adopt(obj)
	return nil
}

// Verify re-reads the object and checks the new spellings are on it.
func (r rewriteKeys) Verify(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	fresh, ok := subject.Object.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("%T is not a Kubernetes object", subject.Object)
	}
	if err := s.Client.Get(ctx, subject.Ref.Key(), fresh); err != nil {
		return fmt.Errorf("re-reading it: %w", err)
	}

	for _, rewrite := range r.carried(upgrade.Subject{Ref: subject.Ref, Object: fresh}) {
		if !rewrite.mirrored {
			return fmt.Errorf("%s was not written", rewrite.newKey)
		}
	}
	return nil
}

// rewrite is one key an object carries, and whether the new spelling is beside
// it.
type rewrite struct {
	oldKey   string
	newKey   string
	value    string
	inLabels bool
	mirrored bool
}

// carried reports every §16.3 key this object holds under an older spelling.
func (rewriteKeys) carried(subject upgrade.Subject) []rewrite {
	if subject.IsUpgrade() || subject.Object == nil {
		return nil
	}

	var out []rewrite
	for _, key := range keys.Moved() {
		for _, held := range []struct {
			values   map[string]string
			inLabels bool
		}{
			{subject.Object.GetLabels(), true},
			{subject.Object.GetAnnotations(), false},
		} {
			for _, found := range key.Carrying(held.values) {
				_, mirrored := held.values[found.NewKey]
				out = append(out, rewrite{
					oldKey:   found.OldKey,
					newKey:   found.NewKey,
					value:    found.Value,
					inLabels: held.inLabels,
					mirrored: mirrored,
				})
			}
		}
	}
	return out
}

// missing narrows that to the ones whose new spelling is not there yet.
func (r rewriteKeys) missing(subject upgrade.Subject) []rewrite {
	var out []rewrite
	for _, found := range r.carried(subject) {
		if !found.mirrored {
			out = append(out, found)
		}
	}
	return out
}

// withKey sets a key on a map that may be nil.
func withKey(values map[string]string, key, value string) map[string]string {
	if values == nil {
		values = map[string]string{}
	}
	values[key] = value
	return values
}

// deleteBackupImports removes the kind §16.2 retires without replacing it,
// because the object store is the inventory and the objects describe nothing
// the target model keeps.
type deleteBackupImports struct{}

func (deleteBackupImports) ID() upgrade.ID         { return IDDeleteBackupImport }
func (deleteBackupImports) Stage() upgrade.Stage   { return upgrade.StageMigrate }
func (deleteBackupImports) Phase() upgrade.Phase   { return upgrade.PhaseDeleting }
func (deleteBackupImports) Requires() []upgrade.ID { return nil }

func (deleteBackupImports) Description() string {
	return "deletes each BackupImport, which §16.2 retires because the store is the inventory"
}

func (deleteBackupImports) Describe(_ context.Context, _ *upgrade.Scope, subject upgrade.Subject) (*upgrade.Action, error) {
	if subject.Ref.GVK.Kind != "BackupImport" {
		return nil, nil
	}
	return &upgrade.Action{
		Rule:   IDDeleteBackupImport,
		Verb:   upgrade.VerbDelete,
		Object: subject.Ref,
		Detail: "retired, and nothing replaces it",
	}, nil
}

// Done is false for an object the graph still holds. A deletion is the one
// change the graph cannot show, so the live read belongs in Verify.
func (deleteBackupImports) Done(context.Context, *upgrade.Scope, upgrade.Subject) (bool, error) {
	return false, nil
}

func (deleteBackupImports) Validate(context.Context, *upgrade.Scope, upgrade.Subject) error {
	return nil
}

func (deleteBackupImports) Apply(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	if err := s.Client.Delete(ctx, subject.Object); err != nil {
		return fmt.Errorf("deleting it: %w", err)
	}
	return nil
}

func (deleteBackupImports) Verify(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	fresh, ok := subject.Object.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("%T is not a Kubernetes object", subject.Object)
	}
	if err := s.Client.Get(ctx, subject.Ref.Key(), fresh); err == nil {
		return fmt.Errorf("it still exists")
	}
	return nil
}

// settleVolumeMigrations refuses the migration while a VolumeMigration is still
// moving a volume, and leaves a finished one where it is.
//
// A finished VolumeMigration is history that nothing reads: the move it
// recorded is over, no operator from this release on reconciles the kind, and
// its CRD keeps serving it until the CRD is deleted. Absorbing it into
// a PersistentVolumeOps would create an operation the controller would have to
// be taught not to run, for a record nobody asks for. A running one is
// different: the target operator has no controller to finish it, so it is
// refused until the source release's controller has finished it, or it is
// deleted. The release check refuses the same set for the same reason.
type settleVolumeMigrations struct{}

func (settleVolumeMigrations) ID() upgrade.ID         { return IDAbsorbMigrations }
func (settleVolumeMigrations) Stage() upgrade.Stage   { return upgrade.StageMigrate }
func (settleVolumeMigrations) Phase() upgrade.Phase   { return upgrade.PhaseTransforming }
func (settleVolumeMigrations) Requires() []upgrade.ID { return nil }

func (settleVolumeMigrations) Description() string {
	return "refuses while a VolumeMigration is still moving a volume; a finished one is left as it is"
}

// Describe names an unfinished VolumeMigration, the one thing this step waits on.
func (settleVolumeMigrations) Describe(
	_ context.Context, _ *upgrade.Scope, subject upgrade.Subject,
) (*upgrade.Action, error) {
	migration, ok := subject.Object.(*retired.VolumeMigration)
	if !ok || volumeMigrationFinished(migration) {
		return nil, nil
	}
	return &upgrade.Action{
		Rule:   IDAbsorbMigrations,
		Verb:   upgrade.VerbAwait,
		Object: subject.Ref,
		Detail: fmt.Sprintf("%s: let it finish on the source release, or delete it", volumeMigrationPhase(migration)),
	}, nil
}

// Done claims a finished VolumeMigration, which needs nothing from the migration.
func (settleVolumeMigrations) Done(_ context.Context, _ *upgrade.Scope, subject upgrade.Subject) (bool, error) {
	migration, ok := subject.Object.(*retired.VolumeMigration)
	return ok && volumeMigrationFinished(migration), nil
}

// Validate refuses the unfinished VolumeMigration Describe named.
func (settleVolumeMigrations) Validate(_ context.Context, _ *upgrade.Scope, subject upgrade.Subject) error {
	migration, ok := subject.Object.(*retired.VolumeMigration)
	if !ok || volumeMigrationFinished(migration) {
		return nil
	}
	return fmt.Errorf("it is %s rather than finished, and no operator from the target release on finishes it; "+
		"let it finish on the source release, or delete it, and run migrate again", volumeMigrationPhase(migration))
}

// Apply is never reached: Validate refuses every subject Describe names.
func (s settleVolumeMigrations) Apply(ctx context.Context, scope *upgrade.Scope, subject upgrade.Subject) error {
	return s.Validate(ctx, scope, subject)
}

// Verify has nothing to read back, since nothing was written.
func (settleVolumeMigrations) Verify(context.Context, *upgrade.Scope, upgrade.Subject) error {
	return nil
}

// volumeMigrationFinished reports a phase the VolumeMigration controller ended a
// move in.
func volumeMigrationFinished(migration *retired.VolumeMigration) bool {
	switch migration.Status.Phase {
	case retired.VolumeMigrationPhaseCompleted, retired.VolumeMigrationPhaseFailed,
		retired.VolumeMigrationPhaseAborted:
		return true
	}
	return false
}

// volumeMigrationPhase is the phase as a reader sees it.
func volumeMigrationPhase(migration *retired.VolumeMigration) string {
	if migration.Status.Phase == "" {
		return "not started"
	}
	return string(migration.Status.Phase)
}

// normalizeHandles records the resolved handle on every object whose own is
// spelled with a pool name rather than a pool UUID.
//
// Detecting one needs no control plane: §16.4's shape is
// clusterID:poolID:volumeID, and lvol.ParseHandle accepts a pool segment that
// is not a UUID precisely because both spellings occur. Resolving the name is
// the half that does, and it is the Scope's PoolResolver.
//
// Nothing here rewrites the handle itself. The API server refuses any edit to a
// PersistentVolume's CSI source or a VolumeSnapshotContent's source, so the
// field keeps the spelling it was provisioned with and the annotation carries
// the identity every reader wants.
type normalizeHandles struct {
	id upgrade.ID
}

func (n normalizeHandles) ID() upgrade.ID       { return n.id }
func (normalizeHandles) Stage() upgrade.Stage   { return upgrade.StageMigrate }
func (normalizeHandles) Phase() upgrade.Phase   { return upgrade.PhaseHandles }
func (normalizeHandles) Requires() []upgrade.ID { return nil }

func (normalizeHandles) Description() string {
	return "records the normalized handle on each volume whose pool segment carries a name rather than a UUID"
}

func (n normalizeHandles) Describe(_ context.Context, _ *upgrade.Scope, subject upgrade.Subject) (*upgrade.Action, error) {
	handle, legacy := legacyHandle(subject)
	if !legacy || normalized(subject) {
		return nil, nil
	}
	return &upgrade.Action{
		Rule:   n.id,
		Verb:   upgrade.VerbAnnotate,
		Object: subject.Ref,
		Detail: fmt.Sprintf("pool %q is a name and not a UUID, and resolves into %s",
			handle.PoolRef, atlaskube.AnnoVolumeHandle),
	}, nil
}

// Done claims a volume this step is about and has already normalized.
func (normalizeHandles) Done(_ context.Context, _ *upgrade.Scope, subject upgrade.Subject) (bool, error) {
	_, legacy := legacyHandle(subject)
	return legacy && normalized(subject), nil
}

// Validate resolves the pool the handle names, and refuses the subject when
// nothing answers to it.
//
// The refusal is here rather than in Apply because this runs in the preflight,
// where nothing has been written yet: a handle naming a pool that no longer
// exists is a finding somebody has to look at, and finding it before the
// migration starts is the difference between a question and a half-migrated
// cluster.
func (normalizeHandles) Validate(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	_, err := resolvedHandle(ctx, s, subject)
	return err
}

// Apply writes the resolved handle to the annotation.
func (normalizeHandles) Apply(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	handle, err := resolvedHandle(ctx, s, subject)
	if err != nil {
		return err
	}

	obj, ok := subject.Object.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("%T is not a Kubernetes object", subject.Object)
	}
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[atlaskube.AnnoVolumeHandle] = handle.String()
	obj.SetAnnotations(annotations)

	if err := s.Client.Update(ctx, obj); err != nil {
		return fmt.Errorf("recording the normalized handle: %w", err)
	}
	s.Adopt(obj)
	return nil
}

// Verify re-reads the object and checks the annotation is on it and agrees with
// the field, which is the same rule every reader applies.
func (normalizeHandles) Verify(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	fresh, ok := subject.Object.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("%T is not a Kubernetes object", subject.Object)
	}
	if err := s.Client.Get(ctx, subject.Ref.Key(), fresh); err != nil {
		return fmt.Errorf("re-reading it: %w", err)
	}

	field, carried := handleOf(fresh)
	if !carried {
		return fmt.Errorf("it no longer carries a handle this migration is about")
	}
	written, wellFormed := atlaskube.NormalizedHandle(field, fresh.GetAnnotations())
	switch {
	case !wellFormed:
		return fmt.Errorf("the handle %q is no longer readable", field)
	case !written.FromAnnotation:
		return fmt.Errorf("%s was not written", atlaskube.AnnoVolumeHandle)
	case written.Ignored != "":
		return fmt.Errorf("the annotation would be ignored by a reader: %s", written.Ignored)
	case !lvol.IsCanonicalUUID(written.Handle.PoolRef):
		return fmt.Errorf("the annotated pool %q is still not a UUID", written.Handle.PoolRef)
	}
	return nil
}

// resolvedHandle is the handle this subject should carry once its pool name is
// resolved, and the error a caller reports when it cannot be.
func resolvedHandle(
	ctx context.Context, s *upgrade.Scope, subject upgrade.Subject,
) (lvol.Handle, error) {
	handle, legacy := legacyHandle(subject)
	if !legacy {
		return lvol.Handle{}, nil
	}
	if s.Pools == nil {
		return lvol.Handle{}, fmt.Errorf(
			"the handle names pool %q rather than a UUID, and only the control plane knows "+
				"which pool that is; give --control-plane the management API's base URL",
			handle.PoolRef)
	}

	uuid, err := s.Pools.PoolUUID(ctx, handle.ClusterID, handle.PoolRef)
	if err != nil {
		return lvol.Handle{}, fmt.Errorf(
			"the handle names pool %q in cluster %s: %w", handle.PoolRef, handle.ClusterID, err)
	}
	handle.PoolRef = uuid
	return handle, nil
}

// normalized reports an object that already carries the resolved handle.
func normalized(subject upgrade.Subject) bool {
	if subject.Object == nil {
		return false
	}
	_, carried := subject.Object.GetAnnotations()[atlaskube.AnnoVolumeHandle]
	return carried
}

// legacyHandle reports the handle of an object whose pool segment is not a
// UUID, and false for everything else.
func legacyHandle(subject upgrade.Subject) (lvol.Handle, bool) {
	raw, carried := handleOf(subject.Object)
	if !carried {
		return lvol.Handle{}, false
	}
	handle, wellFormed := lvol.ParseHandle(raw)
	if !wellFormed || lvol.IsCanonicalUUID(handle.PoolRef) {
		return lvol.Handle{}, false
	}
	return handle, true
}

// handleOf is the handle an object of either kind carries in the field §16.4
// cannot rewrite, and false for an object of any other kind or another driver's.
//
// A VolumeSnapshotContent names one of two things, and both are the same three
// segments: a pre-existing snapshot names itself in spec.source.snapshotHandle,
// and a dynamically taken one names the volume it was taken from in
// spec.source.volumeHandle. Whichever it carries is the one whose pool segment
// may be a name.
func handleOf(obj client.Object) (lvol.VolumeHandle, bool) {
	switch object := obj.(type) {
	case *corev1.PersistentVolume:
		raw, err := atlaskube.VolumeHandleFromPV(object)
		if err != nil {
			return "", false
		}
		return raw, true

	case *snapshotv1.VolumeSnapshotContent:
		if object.Spec.Driver != atlaskube.DriverName {
			return "", false
		}
		for _, source := range []*string{
			object.Spec.Source.SnapshotHandle,
			object.Spec.Source.VolumeHandle,
		} {
			if source != nil && *source != "" {
				return lvol.VolumeHandle(*source), true
			}
		}
		return "", false
	}
	return "", false
}
