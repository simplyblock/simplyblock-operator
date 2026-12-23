// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// How the management API's objects are applied, and the one-time hand-over of
// the cluster file's old subPath mount on a live Deployment that comes before
// it. Server-side apply removes a list entry the applier no longer sends only
// when no other field manager owns it, and the Helm chart owns that mount on
// every Deployment it created before the upgrade handed the Deployment over to
// the operator. Left to apply alone, the old mount stays beside the directory
// mount, and the nested mount turns fdb.cluster into an empty directory no
// FoundationDB client can read.
//
// The hand-over rewrites only metadata.managedFields: the other managers' claims
// on the old mount move to the operator's apply entry, and the apply after it
// swaps the mount. The template is never written by anything but the apply, so
// the directory mount has a single owner, and the previous release's apply can
// swap it back on a rollback.

package controlplane

import (
	"bytes"
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// applyManagementAPI applies the management API's objects, after handing any
// old cluster-file mount on the live Deployments among them over to the apply.
func (r *ControlPlaneReconciler) applyManagementAPI(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	_, err := r.applyManagementAPIObjects(ctx, cp)
	return err
}

// applyManagementAPIObjects is applyManagementAPI, returning the objects it
// applied.
func (r *ControlPlaneReconciler) applyManagementAPIObjects(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) ([]client.Object, error) {
	objects := managementAPIObjects(cp)
	if r.OpenShift {
		objects = openShiftPrometheus(cp, objects)
	}
	objects, err := r.prometheusGated(ctx, cp, objects)
	if err != nil {
		return nil, err
	}
	if err := r.namePeerAddress(ctx, cp, objects); err != nil {
		return nil, err
	}
	if objects, err = r.trustPeers(ctx, cp, objects); err != nil {
		return nil, err
	}
	for _, obj := range objects {
		if d, ok := obj.(*appsv1.Deployment); ok {
			if err := r.handOverSubPathClusterFileMounts(ctx, client.ObjectKeyFromObject(d)); err != nil {
				return nil, err
			}
		}
	}
	return objects, applyAll(ctx, r.Client, cp, r.Scheme, objects)
}

// handOverSubPathClusterFileMounts moves every other field manager's claim on a
// subPath mount of the cluster file on the live Deployment to the operator's
// apply entry. A Deployment only the operator's apply owns needs nothing, and is
// not written. The patch changes no field of the object, so it neither rolls the
// pods nor records a manager of its own. It carries the resourceVersion it read,
// so a Deployment changed since then fails it and the next reconcile retries.
func (r *ControlPlaneReconciler) handOverSubPathClusterFileMounts(ctx context.Context, key client.ObjectKey) error {
	var live appsv1.Deployment
	if err := r.Get(ctx, key, &live); err != nil {
		return client.IgnoreNotFound(err)
	}
	legacy, err := subPathClusterFileMounts(live.Spec.Template.Spec)
	if err != nil || legacy.Empty() {
		return err
	}
	managed, changed, err := handOverFields(live.ManagedFields, legacy)
	if err != nil {
		return fmt.Errorf("read the field owners of Deployment %s: %w", key.Name, err)
	}
	if !changed {
		return nil
	}
	handedOver := live.DeepCopy()
	handedOver.ManagedFields = managed
	patch := client.MergeFromWithOptions(&live, client.MergeFromWithOptimisticLock{})
	if err := r.Patch(ctx, handedOver, patch, fieldOwner); err != nil {
		return fmt.Errorf("hand the subPath cluster-file mount of Deployment %s over to the apply: %w", key.Name, err)
	}
	return nil
}

// subPathClusterFileMounts is the field path of each subPath mount of the
// cluster file in the pod spec, keyed as managedFields records them.
func subPathClusterFileMounts(spec corev1.PodSpec) (*fieldpath.Set, error) {
	set := fieldpath.NewSet()
	for _, list := range []struct {
		field      string
		containers []corev1.Container
	}{{"containers", spec.Containers}, {"initContainers", spec.InitContainers}} {
		for _, c := range list.containers {
			for _, m := range c.VolumeMounts {
				if m.Name != clusterFileVolume || m.SubPath == "" {
					continue
				}
				path, err := fieldpath.MakePath("spec", "template", "spec", list.field,
					fieldpath.KeyByFields("name", c.Name), "volumeMounts", fieldpath.KeyByFields("mountPath", m.MountPath))
				if err != nil {
					return nil, fmt.Errorf("the field path of mount %s in container %s: %w", m.MountPath, c.Name, err)
				}
				set.Insert(path)
			}
		}
	}
	return set, nil
}

// handOverFields takes the claims on the paths, and everything under them, away
// from every manager but the operator's apply and adds them to the operator's
// apply entry, creating it if the operator never applied the object. A manager
// left with nothing is dropped. It reports whether any claim moved.
func handOverFields(
	entries []metav1.ManagedFieldsEntry, paths *fieldpath.Set,
) ([]metav1.ManagedFieldsEntry, bool, error) {
	out := make([]metav1.ManagedFieldsEntry, 0, len(entries)+1)
	taken := fieldpath.NewSet()
	own := -1
	for _, e := range entries {
		if e.Manager == string(fieldOwner) && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == "" {
			own = len(out)
			out = append(out, e)
			continue
		}
		if e.FieldsV1 == nil {
			out = append(out, e)
			continue
		}
		set, err := decodeFields(e.FieldsV1)
		if err != nil {
			return nil, false, fmt.Errorf("manager %s: %w", e.Manager, err)
		}
		kept := set.RecursiveDifference(paths)
		if kept.Equals(set) {
			out = append(out, e)
			continue
		}
		taken = taken.Union(set.Difference(kept))
		if kept.Empty() {
			continue
		}
		if e.FieldsV1, err = encodeFields(kept); err != nil {
			return nil, false, fmt.Errorf("manager %s: %w", e.Manager, err)
		}
		out = append(out, e)
	}
	if taken.Empty() {
		return entries, false, nil
	}

	now := metav1.Now()
	if own < 0 {
		out = append(out, metav1.ManagedFieldsEntry{
			Manager:    string(fieldOwner),
			Operation:  metav1.ManagedFieldsOperationApply,
			APIVersion: appsv1.SchemeGroupVersion.String(),
			FieldsType: "FieldsV1",
		})
		own = len(out) - 1
	} else if out[own].FieldsV1 != nil {
		set, err := decodeFields(out[own].FieldsV1)
		if err != nil {
			return nil, false, fmt.Errorf("manager %s: %w", fieldOwner, err)
		}
		taken = taken.Union(set)
	}
	fields, err := encodeFields(taken)
	if err != nil {
		return nil, false, fmt.Errorf("manager %s: %w", fieldOwner, err)
	}
	out[own].FieldsV1 = fields
	out[own].Time = &now
	return out, true, nil
}

func decodeFields(f *metav1.FieldsV1) (*fieldpath.Set, error) {
	set := &fieldpath.Set{}
	if err := set.FromJSON(bytes.NewReader(f.GetRawBytes())); err != nil {
		return nil, fmt.Errorf("decode managed fields: %w", err)
	}
	return set, nil
}

func encodeFields(set *fieldpath.Set) (*metav1.FieldsV1, error) {
	raw, err := set.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("encode managed fields: %w", err)
	}
	fields := &metav1.FieldsV1{}
	fields.SetRawBytes(raw)
	return fields, nil
}
