// The handover of the VolumeGroupSnapshot CRDs: from v1beta1 as the stored
// version, which is what simplyblock installed up to external-snapshotter 8.2,
// to v1.
//
// An API server refuses a CRD update that drops a version still listed in
// status.storedVersions. A platform that owns the group and applies it at v1
// only (OpenShift from 5.0) therefore cannot take over CRDs that say they hold
// v1beta1 objects, and its upgrade stops there. The way out is the one every
// CRD takes when its storage version moves: serve the new version beside the
// old, make it the stored one, rewrite every object, and only then say that
// nothing is stored at the old version any more.
//
// Two things make this more than a rewrite:
//
//   - VolumeGroupSnapshotContent changed shape. v1beta1 carries the members of
//     a group snapshot as status.volumeSnapshotHandlePairList; v1beta2 and v1
//     carry them as status.volumeSnapshotInfoList. The CRDs convert with
//     strategy None, so an object stored at v1beta1 and read at v1 has no
//     members at all, and a rewrite at v1 would store it that way. Each content
//     is therefore converted first: its pairs, read at v1beta1, are written as
//     the info list at v1. It is the mapping the upstream conversion webhook
//     applies (external-snapshotter pkg/webhook/convert.go).
//
//   - The members of a group snapshot name it as their owner, with the version
//     it had when they were made. A platform that serves v1 only cannot resolve
//     an owner at v1beta1: the garbage collector then leaves the members behind
//     when their group snapshot is deleted, and a snapshot controller that
//     speaks v1 no longer takes them for members. Each such owner reference is
//     moved to v1 before the CRD is declared migrated.
//
//   - Saying "nothing is stored at v1beta1" while something is makes that
//     object unreadable the moment the version is dropped. storedVersions is
//     pruned only in a pass that rewrote every object of the kind itself.

package groupsnapshot

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// StorageVersion is the version the CRDs simplyblock ships store their objects
// at, and the one version every platform that owns the group serves.
const StorageVersion = "v1"

// legacyVersion is the version whose content objects have the other shape.
const legacyVersion = "v1beta1"

const (
	handlePairsField = "volumeSnapshotHandlePairList"
	infoListField    = "volumeSnapshotInfoList"
)

var crdGVK = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

// volumeSnapshotListGVK is the kind whose objects are owned by group snapshots.
var volumeSnapshotListGVK = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotList"}

// migratedCRD is one CRD of the group and the kind it defines.
type migratedCRD struct {
	name string
	kind string
}

// The contents go first: a group snapshot is only as good as the content that
// names its members, so nothing else is declared migrated before they are.
var migratedCRDs = []migratedCRD{
	{"volumegroupsnapshotcontents." + Group, KindVolumeGroupSnapshotContent},
	{"volumegroupsnapshots." + Group, KindVolumeGroupSnapshot},
	{"volumegroupsnapshotclasses." + Group, KindVolumeGroupSnapshotClass},
}

// CRDNames are the names of the three CRDs of the group.
func CRDNames() []string {
	names := make([]string, 0, len(migratedCRDs))
	for _, m := range migratedCRDs {
		names = append(names, m.name)
	}
	return names
}

// Migration moves the group's CRDs to StorageVersion.
type Migration struct {
	// Client reads and writes without a cache: what is decided here is decided
	// on what the API server holds now.
	Client client.Client

	// Shipped are the CRDs of this release by name: all versions served,
	// StorageVersion stored.
	Shipped map[string]*unstructured.Unstructured

	// Ours reports whether simplyblock installed a CRD found in the cluster. A
	// CRD somebody else installed is theirs to migrate and is never touched.
	Ours func(crd *unstructured.Unstructured) bool

	// FieldOwner is the server-side apply owner the shipped CRDs are applied as.
	FieldOwner client.FieldOwner
}

// Progress is what one pass found and did.
type Progress struct {
	// Applied names the CRDs replaced by the shipped ones in this pass. Their
	// objects are migrated in the next, once the server stores at the new version.
	Applied []string
	// Converted counts the contents whose members were moved to the info list.
	Converted int
	// Retargeted counts the VolumeSnapshots whose owner, a group snapshot, is
	// now named at StorageVersion.
	Retargeted int
	// Rewritten counts the objects written again so they are stored at StorageVersion.
	Rewritten int
	// Pruned names the CRDs whose storedVersions now list StorageVersion alone.
	Pruned []string
	// Foreign names the CRDs that still store an older version and are not ours.
	Foreign []string
}

// Done reports whether nothing is left for a later pass.
func (p Progress) Done() bool { return len(p.Applied) == 0 }

// Changed reports whether the pass wrote anything.
func (p Progress) Changed() bool {
	return len(p.Applied) > 0 || p.Converted > 0 || p.Retargeted > 0 || p.Rewritten > 0 || len(p.Pruned) > 0
}

// Run makes one pass over the three CRDs. It is safe to repeat: a pass that
// fails part way leaves storedVersions as it was, and the next starts over.
func (m Migration) Run(ctx context.Context) (Progress, error) {
	var progress Progress
	for _, target := range migratedCRDs {
		if err := m.migrate(ctx, target, &progress); err != nil {
			return progress, fmt.Errorf("migrating %s to %s: %w", target.name, StorageVersion, err)
		}
	}
	return progress, nil
}

func (m Migration) migrate(ctx context.Context, target migratedCRD, progress *Progress) error {
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(crdGVK)
	if err := m.Client.Get(ctx, client.ObjectKey{Name: target.name}, crd); err != nil {
		return client.IgnoreNotFound(err)
	}
	stored, _, _ := unstructured.NestedStringSlice(crd.Object, "status", "storedVersions")
	migrated := slices.Equal(stored, []string{StorageVersion})
	if !m.Ours(crd) {
		if !migrated {
			progress.Foreign = append(progress.Foreign, target.name)
		}
		return nil
	}

	if storageVersion(crd) != StorageVersion {
		shipped, ok := m.Shipped[target.name]
		if !ok {
			return fmt.Errorf("this release ships no CRD of that name")
		}
		if err := m.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(shipped.DeepCopy()),
			m.FieldOwner, client.ForceOwnership); err != nil {
			return fmt.Errorf("applying the shipped CRD: %w", err)
		}
		progress.Applied = append(progress.Applied, target.name)
		return nil
	}

	// Run while the old version is served, pruned or not: a snapshot controller
	// of the old release still running through the rollout writes pairs, and
	// they are stored where a v1 reader does not see them.
	if target.kind == KindVolumeGroupSnapshotContent && serves(crd, legacyVersion) {
		converted, err := m.convertContents(ctx)
		progress.Converted += converted
		if err != nil {
			return err
		}
	}
	// Likewise for the members a controller of the old release makes meanwhile.
	if target.kind == KindVolumeGroupSnapshot && (!migrated || serves(crd, legacyVersion)) {
		retargeted, err := m.retargetOwners(ctx)
		progress.Retargeted += retargeted
		if err != nil {
			return err
		}
	}
	if migrated {
		return nil
	}

	rewritten, err := m.rewrite(ctx, target.kind)
	progress.Rewritten += rewritten
	if err != nil {
		return err
	}
	// On the CRD as read before the rewrite: had anybody changed it since, to
	// another storage version above all, the update is refused and the pass is
	// made again.
	if err := unstructured.SetNestedStringSlice(crd.Object, []string{StorageVersion}, "status", "storedVersions"); err != nil {
		return err
	}
	if err := m.Client.Status().Update(ctx, crd); err != nil {
		return fmt.Errorf("pruning storedVersions: %w", err)
	}
	progress.Pruned = append(progress.Pruned, target.name)
	return nil
}

// convertContents writes the members of every content that has them only in
// the v1beta1 shape as the info list of the v1 shape.
func (m Migration) convertContents(ctx context.Context) (int, error) {
	legacy, err := m.list(ctx, KindVolumeGroupSnapshotContent, legacyVersion)
	if err != nil {
		return 0, err
	}
	converted := 0
	for i := range legacy {
		pairs, found, err := unstructured.NestedSlice(legacy[i].Object, "status", handlePairsField)
		if err != nil {
			return converted, fmt.Errorf("content %s: reading status.%s: %w", legacy[i].GetName(), handlePairsField, err)
		}
		if !found || len(pairs) == 0 {
			continue
		}
		current := &unstructured.Unstructured{}
		current.SetGroupVersionKind(gvk(KindVolumeGroupSnapshotContent, StorageVersion))
		if err := m.Client.Get(ctx, client.ObjectKey{Name: legacy[i].GetName()}, current); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return converted, err
		}
		// The same object: a content deleted and made again under the name
		// between the two reads has members of its own.
		if current.GetUID() != legacy[i].GetUID() {
			continue
		}
		if info, found, _ := unstructured.NestedSlice(current.Object, "status", infoListField); found && len(info) > 0 {
			continue
		}
		if err := unstructured.SetNestedSlice(current.Object, pairs, "status", infoListField); err != nil {
			return converted, err
		}
		if err := m.Client.Status().Update(ctx, current); err != nil {
			return converted, fmt.Errorf("content %s: writing status.%s: %w", current.GetName(), infoListField, err)
		}
		converted++
	}
	return converted, nil
}

// retargetOwners names the group snapshot that owns a VolumeSnapshot at
// StorageVersion, wherever it is named at another version of the group. The
// owner's UID, which is what ownership is decided on, stays as it is.
func (m Migration) retargetOwners(ctx context.Context) (int, error) {
	snapshots := &unstructured.UnstructuredList{}
	snapshots.SetGroupVersionKind(volumeSnapshotListGVK)
	if err := m.Client.List(ctx, snapshots); err != nil {
		// A cluster without VolumeSnapshots has no members to own.
		if meta.IsNoMatchError(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("listing VolumeSnapshots: %w", err)
	}
	retargeted := 0
	for i := range snapshots.Items {
		snapshot := &snapshots.Items[i]
		owners := snapshot.GetOwnerReferences()
		changed := false
		for j := range owners {
			gv, err := schema.ParseGroupVersion(owners[j].APIVersion)
			if err != nil || gv.Group != Group || owners[j].Kind != KindVolumeGroupSnapshot || gv.Version == StorageVersion {
				continue
			}
			owners[j].APIVersion = schema.GroupVersion{Group: Group, Version: StorageVersion}.String()
			changed = true
		}
		if !changed {
			continue
		}
		snapshot.SetOwnerReferences(owners)
		err := m.Client.Update(ctx, snapshot)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return retargeted, fmt.Errorf("VolumeSnapshot %s: naming its owner at %s: %w",
				client.ObjectKeyFromObject(snapshot), StorageVersion, err)
		default:
			retargeted++
		}
	}
	return retargeted, nil
}

// rewrite writes every object of kind again, unchanged, at StorageVersion. The
// API server stores what it is given at the CRD's storage version, so each
// object is stored there afterward whatever it was stored at before.
func (m Migration) rewrite(ctx context.Context, kind string) (int, error) {
	objects, err := m.list(ctx, kind, StorageVersion)
	if err != nil {
		return 0, err
	}
	rewritten := 0
	for i := range objects {
		err := m.Client.Update(ctx, &objects[i])
		switch {
		case apierrors.IsNotFound(err):
			// Deleted since the list: nothing of it is stored at any version.
		case err != nil:
			return rewritten, fmt.Errorf("rewriting %s %s: %w", kind, client.ObjectKeyFromObject(&objects[i]), err)
		default:
			rewritten++
		}
	}
	return rewritten, nil
}

func (m Migration) list(ctx context.Context, kind, version string) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk(kind+"List", version))
	if err := m.Client.List(ctx, list); err != nil {
		return nil, fmt.Errorf("listing %s at %s: %w", kind, version, err)
	}
	return list.Items, nil
}

func gvk(kind, version string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: Group, Version: version, Kind: kind}
}

// storageVersion is the version a CRD stores its objects at.
func storageVersion(crd *unstructured.Unstructured) string {
	for _, v := range versionsOf(crd) {
		if storage, _, _ := unstructured.NestedBool(v, "storage"); storage {
			name, _, _ := unstructured.NestedString(v, "name")
			return name
		}
	}
	return ""
}

func serves(crd *unstructured.Unstructured, version string) bool {
	for _, v := range versionsOf(crd) {
		name, _, _ := unstructured.NestedString(v, "name")
		if served, _, _ := unstructured.NestedBool(v, "served"); served && name == version {
			return true
		}
	}
	return false
}

func versionsOf(crd *unstructured.Unstructured) []map[string]any {
	raw, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	versions := make([]map[string]any, 0, len(raw))
	for _, v := range raw {
		if version, ok := v.(map[string]any); ok {
			versions = append(versions, version)
		}
	}
	return versions
}
