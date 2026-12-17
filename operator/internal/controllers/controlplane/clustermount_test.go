// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The tests of the one-time hand-over of a cluster-file mount that another
// field manager co-owns. A Deployment the Helm chart created and the operator
// adopted keeps Helm as a co-owner of the old subPath mount, so server-side
// apply alone never removes it. The fake client tracks field ownership with the
// apiserver's own field manager, so the rollback cases run without envtest. The
// end-to-end case runs against a real apiserver as well.

package controlplane

import (
	"bytes"
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The literals are deliberate: they are what earlier releases and the Helm
// chart wrote, and the constants of this release no longer hold them.
const (
	stampAnnotation   = "storage.simplyblock.io/cluster-file-hash"
	legacyMountPath   = "/etc/foundationdb/fdb.cluster"
	legacySubPath     = "fdb.cluster"
	directoryMountDir = "/etc/foundationdb"
)

// operatorApply is the operator's apply entry, as managersOf names it.
var operatorApply = string(fieldOwner) + "/" + string(metav1.ManagedFieldsOperationApply)

// legacyClusterFileMounts is the web API Deployment with every cluster-file
// mount rewritten to the subPath mount the chart and earlier operators wrote.
func legacyClusterFileMounts(t *testing.T, cp *simplyblockv1alpha2.ControlPlane) *appsv1.Deployment {
	t.Helper()
	d := findDeployment(t, managementAPIObjects(cp), ComponentWebAPI).DeepCopy()
	for ci := range d.Spec.Template.Spec.Containers {
		for mi, m := range d.Spec.Template.Spec.Containers[ci].VolumeMounts {
			if m.Name == clusterFileVolume {
				d.Spec.Template.Spec.Containers[ci].VolumeMounts[mi] = corev1.VolumeMount{
					Name: clusterFileVolume, MountPath: legacyMountPath, SubPath: legacySubPath,
				}
			}
		}
	}
	if d.Spec.Template.Annotations == nil {
		d.Spec.Template.Annotations = map[string]string{}
	}
	return d
}

// Regression: #466 — on an install handed over from the
// Helm chart, the subPath mount survived the switch to the directory mount, and
// the two together leave fdb.cluster an empty directory no client can read.
func TestAHelmCoOwnedSubPathMountIsReplacedByTheDirectoryMount(t *testing.T) {
	ctx := context.Background()
	apiClient := apiServer(t)
	cp := localControlPlane()
	cp.Namespace = freshNamespace(t, apiClient)
	cp.ResourceVersion = ""
	// The apiserver has no cert-manager kinds, and TLS has nothing to do with the mount.
	cp.Spec.Source.Local.TLS = simplyblockv1alpha2.ControlPlaneTLS{EnableTLS: ptr.To(false)}
	if err := apiClient.Create(ctx, cp); err != nil {
		t.Fatalf("create the control plane: %v", err)
	}

	legacy := legacyClusterFileMounts(t, cp)
	if err := apiClient.Create(ctx, legacy.DeepCopy(), client.FieldOwner("helm")); err != nil {
		t.Fatalf("create the chart's Deployment: %v", err)
	}
	legacy.Spec.Template.Annotations[stampAnnotation] = "abc"
	if err := applyOne(ctx, apiClient, cp, scheme.Scheme, legacy); err != nil {
		t.Fatalf("adopt it as an earlier operator did: %v", err)
	}

	adopted := &appsv1.Deployment{}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(legacy), adopted); err != nil {
		t.Fatalf("read the adopted Deployment: %v", err)
	}

	r := &ControlPlaneReconciler{Client: apiClient, Scheme: scheme.Scheme}
	if _, _, err := r.performInstallStep(ctx, cp, stepApplyingAPI); err != nil {
		t.Fatalf("apply the management API: %v", err)
	}

	d := &appsv1.Deployment{}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(legacy), d); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if _, stamped := d.Spec.Template.Annotations[stampAnnotation]; stamped {
		t.Errorf("the template still carries %s", stampAnnotation)
	}
	if d.Generation != adopted.Generation+1 {
		t.Errorf("generation went from %d to %d, want one template change so the pods roll once",
			adopted.Generation, d.Generation)
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		var mounts []corev1.VolumeMount
		for _, m := range c.VolumeMounts {
			if m.Name == clusterFileVolume {
				mounts = append(mounts, m)
			}
		}
		if len(mounts) == 0 {
			continue
		}
		if len(mounts) != 1 || mounts[0].MountPath != directoryMountDir || mounts[0].SubPath != "" {
			t.Errorf("container %s mounts the cluster file as %+v, want only the directory %s",
				c.Name, mounts, directoryMountDir)
		}
		if owners := managersOf(t, d, c.Name, directoryMountDir); len(owners) != 1 || owners[0] != operatorApply {
			t.Errorf("container %s: the directory mount is owned by %v, want only %s", c.Name, owners, operatorApply)
		}
	}

	// A rollback: the previous release's apply puts the subPath mount back alone.
	if err := applyOne(ctx, apiClient, cp, scheme.Scheme, legacy.DeepCopy()); err != nil {
		t.Fatalf("apply the previous release's template: %v", err)
	}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(legacy), d); err != nil {
		t.Fatalf("read back after the rollback: %v", err)
	}
	for name, ms := range clusterFileMountsOf(d) {
		if len(ms) != 1 || ms[0].MountPath != legacyMountPath || ms[0].SubPath != legacySubPath {
			t.Errorf("after the rollback container %s mounts the cluster file as %+v, want only %s with subPath %s",
				name, ms, legacyMountPath, legacySubPath)
		}
	}
}

// ownershipClient is a fake client that tracks and returns managed fields, which
// is what the migration reads and what decides what server-side apply removes.
func ownershipClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objects...).
		WithStatusSubresource(&simplyblockv1alpha2.ControlPlane{}).
		WithReturnManagedFields().
		Build()
}

// managersOf lists the field managers that own the container's volume mount at
// mountPath, as manager/operation.
func managersOf(t *testing.T, d *appsv1.Deployment, container, mountPath string) []string {
	t.Helper()
	path := fieldpath.MakePathOrDie("spec", "template", "spec", "containers",
		fieldpath.KeyByFields("name", container), "volumeMounts", fieldpath.KeyByFields("mountPath", mountPath))
	var owners []string
	for _, e := range d.ManagedFields {
		if e.FieldsV1 == nil {
			continue
		}
		set := &fieldpath.Set{}
		if err := set.FromJSON(bytes.NewReader(e.FieldsV1.GetRawBytes())); err != nil {
			t.Fatalf("decode the fields of %s: %v", e.Manager, err)
		}
		if set.Has(path) {
			owners = append(owners, e.Manager+"/"+string(e.Operation))
		}
	}
	return owners
}

// clusterFileMountsOf is every container's cluster-file mounts, by container,
// leaving out the containers without one.
func clusterFileMountsOf(d *appsv1.Deployment) map[string][]corev1.VolumeMount {
	out := map[string][]corev1.VolumeMount{}
	for _, c := range d.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.Name == clusterFileVolume {
				out[c.Name] = append(out[c.Name], m)
			}
		}
	}
	return out
}

// Regression: #1196 — the migration rewrote the mount with a JSON patch,
// whose manager then co-owned the directory mount. A rollback to the previous
// operator, whose apply puts the subPath mount back, could not remove the
// directory mount and left both. Whoever held the old Deployment, this release's
// pass must leave the directory mount to the operator's apply alone, so that the
// previous release's apply swaps it back to exactly one mount.
func TestTheClusterFileMountSurvivesARollbackToThePreviousOperator(t *testing.T) {
	for _, tc := range []struct {
		name          string
		helmCreated   bool
		operatorOwned bool
	}{
		{"adopted from the Helm chart", true, true},
		{"only ever the operator's", false, true},
		{"the Helm chart's, never adopted", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cp := localControlPlane()
			c := ownershipClient(t, cp)
			s := testScheme(t)

			legacy := legacyClusterFileMounts(t, cp)
			if tc.helmCreated {
				if err := c.Create(ctx, legacy.DeepCopy(), client.FieldOwner("helm")); err != nil {
					t.Fatalf("create the chart's Deployment: %v", err)
				}
			}
			legacy.Spec.Template.Annotations[stampAnnotation] = "abc"
			if tc.operatorOwned {
				if err := applyOne(ctx, c, cp, s, legacy.DeepCopy()); err != nil {
					t.Fatalf("apply it as the previous operator did: %v", err)
				}
			}

			r := &ControlPlaneReconciler{Client: c, Scheme: s}
			if err := r.applyManagementAPI(ctx, cp); err != nil {
				t.Fatalf("apply the management API: %v", err)
			}
			d := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(legacy), d); err != nil {
				t.Fatalf("read back: %v", err)
			}
			if _, stamped := d.Spec.Template.Annotations[stampAnnotation]; stamped && tc.operatorOwned {
				t.Errorf("the template still carries %s", stampAnnotation)
			}
			mounts := clusterFileMountsOf(d)
			if len(mounts) == 0 {
				t.Fatal("no container mounts the cluster file")
			}
			for name, ms := range mounts {
				if len(ms) != 1 || ms[0].MountPath != directoryMountDir || ms[0].SubPath != "" {
					t.Errorf("container %s mounts the cluster file as %+v, want only the directory %s",
						name, ms, directoryMountDir)
				}
				if owners := managersOf(t, d, name, directoryMountDir); len(owners) != 1 || owners[0] != operatorApply {
					t.Errorf("container %s: the directory mount is owned by %v, want only %s", name, owners, operatorApply)
				}
			}

			// The previous release's apply, as a rollback runs it.
			if err := applyOne(ctx, c, cp, s, legacy.DeepCopy()); err != nil {
				t.Fatalf("apply the previous release's template: %v", err)
			}
			rolledBack := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(legacy), rolledBack); err != nil {
				t.Fatalf("read back after the rollback: %v", err)
			}
			for name, ms := range clusterFileMountsOf(rolledBack) {
				if len(ms) != 1 || ms[0].MountPath != legacyMountPath || ms[0].SubPath != legacySubPath {
					t.Errorf("after the rollback container %s mounts the cluster file as %+v, want only %s with subPath %s",
						name, ms, legacyMountPath, legacySubPath)
				}
			}
		})
	}
}

// A Deployment only the operator's apply ever owned needs no hand-over, since
// the apply alone swaps its mount, and is not written before the apply.
func TestADeploymentOnlyTheOperatorOwnsIsNotWrittenBeforeTheApply(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	c := ownershipClient(t, cp)
	s := testScheme(t)
	legacy := legacyClusterFileMounts(t, cp)
	if err := applyOne(ctx, c, cp, s, legacy.DeepCopy()); err != nil {
		t.Fatalf("apply it as the previous operator did: %v", err)
	}
	before := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(legacy), before); err != nil {
		t.Fatalf("read: %v", err)
	}

	r := &ControlPlaneReconciler{Client: c, Scheme: s}
	if err := r.handOverSubPathClusterFileMounts(ctx, client.ObjectKeyFromObject(legacy)); err != nil {
		t.Fatalf("hand over: %v", err)
	}
	after := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(legacy), after); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("resourceVersion went from %s to %s, want the Deployment left alone",
			before.ResourceVersion, after.ResourceVersion)
	}
}
