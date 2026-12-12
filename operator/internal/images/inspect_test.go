// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Inspect and All: every image in use, with a query layered over the live
// sources (design-image-list.md §6.6).

package images

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/simplyblock/atlas/crdtypes"
	"github.com/simplyblock/atlas/inventory"

	"github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func liveClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func pinnedDriver(namespace, name, provisioner string) *v1alpha2.SimplyblockDriver {
	d := &v1alpha2.SimplyblockDriver{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	d.Spec.SidecarImages.Provisioner = crdtypes.ImageReference(provisioner)
	return d
}

func TestAllListsEveryDeployedEntryAndEverySpecImage(t *testing.T) { // U-116, U-23 (All)
	r := baseResolver(t, Config{})
	c := liveClient(t, pinnedDriver("simplyblock", "simplyblock", "registry.example.com/csi-provisioner:v9"),
		pinnedDriver("other", "simplyblock", ""))
	all, err := r.All(t.Context(), c)
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if _, ok := all.Images[EBSCSIDriver]; ok {
		t.Error("All lists an EKS-only entry on Vanilla")
	}
	if res := all.Images[CSIProvisioner]; res.From != SourceDefault || res.Image == "" {
		t.Errorf("csi-provisioner: %+v", res)
	}
	objects := all.Objects["SimplyblockDriver/simplyblock/simplyblock"]
	if res := objects[CSIProvisioner]; res.Image != "registry.example.com/csi-provisioner:v9" || res.From != SourceSpec {
		t.Errorf("the pinned driver: %+v", objects)
	}
	if _, ok := all.Objects["SimplyblockDriver/other/simplyblock"]; ok {
		t.Error("an object whose spec sets no image is listed")
	}
	want, err := r.Resolve(t.Context(), CSIProvisioner, For(pinnedDriver("simplyblock", "simplyblock", "registry.example.com/csi-provisioner:v9")))
	if err != nil || objects[CSIProvisioner] != want {
		t.Errorf("the record %+v is not what Resolve returns, %+v (%v)", objects[CSIProvisioner], want, err)
	}
}

func TestARejectedEntryIsRecordedAsRejected(t *testing.T) { // U-93 (record)
	r := baseResolver(t, Config{Distribution: inventory.DistributionOpenShift})
	all, err := r.All(t.Context(), liveClient(t))
	if err != nil {
		t.Fatal(err)
	}
	if res := all.Images[SnapshotController]; !res.Rejected || res.Image != "" || res.Match != "environment=OpenShift" {
		t.Errorf("snapshot-controller: %+v, want a rejection", res)
	}
}

func TestInspectWithAnEmptyQueryIsAll(t *testing.T) { // U-131
	r := baseResolver(t, Config{})
	c := liveClient(t, pinnedDriver("simplyblock", "simplyblock", "registry.example.com/csi-provisioner:v9"))
	all, err := r.All(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	inspected, err := r.Inspect(t.Context(), c, Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Images) != len(inspected.Images) || len(all.Objects) != len(inspected.Objects) {
		t.Errorf("Inspect(Query{}) = %+v, All = %+v", inspected, all)
	}
}

func TestAQueryObjectReplacesOrAddsOne(t *testing.T) { // U-132, U-133
	r := baseResolver(t, Config{})
	c := liveClient(t, pinnedDriver("simplyblock", "simplyblock", "registry.example.com/csi-provisioner:v9"))
	got, err := r.Inspect(t.Context(), c, Query{Objects: []client.Object{
		pinnedDriver("simplyblock", "simplyblock", "registry.example.com/csi-provisioner:v10"),
		pinnedDriver("new", "driver", "registry.example.com/csi-provisioner:v11"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res := got.Objects["SimplyblockDriver/simplyblock/simplyblock"][CSIProvisioner]; res.Image != "registry.example.com/csi-provisioner:v10" {
		t.Errorf("the replaced object: %+v", res)
	}
	if res := got.Objects["SimplyblockDriver/new/driver"][CSIProvisioner]; res.Image != "registry.example.com/csi-provisioner:v11" || res.From != SourceSpec {
		t.Errorf("the added object: %+v", res)
	}
	if _, err := r.Inspect(t.Context(), c, Query{Objects: []client.Object{&corev1.ConfigMap{}}}); err == nil {
		t.Error("a query object of a kind the table does not declare was accepted")
	}
}

func TestAQueryOverride(t *testing.T) { // U-134 (installation), U-135
	r := baseResolver(t, Config{Distribution: inventory.DistributionOpenShift})
	got, err := r.Inspect(t.Context(), liveClient(t), Query{Overrides: map[Name]string{
		CSIProvisioner:     "registry.example.com/csi-provisioner:v9@" + digestA,
		SnapshotController: "registry.example.com/snapshot-controller:v9",
		"no-such-entry":    "registry.example.com/x:v1",
		CSIAttacher:        "Not A Reference",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res := got.Images[CSIProvisioner]; res.From != SourceOverride || res.Digest != digestA {
		t.Errorf("the override: %+v", res)
	}
	if res := got.Images[SnapshotController]; !res.Rejected {
		t.Errorf("an override of a rejected entry applied: %+v", res)
	}
	if res := got.Images[CSIAttacher]; res.From != SourceDefault {
		t.Errorf("an override that does not parse applied: %+v", res)
	}
	if len(got.Ignored) != 3 {
		t.Errorf("ignored = %v, want the unknown entry, the rejected one, and the one that does not parse", got.Ignored)
	}
}

func TestInspectWritesNothing(t *testing.T) { // U-136
	writes := 0
	scheme := runtime.NewScheme()
	if err := v1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	count := func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		writes++
		return nil
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: count,
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			writes++
			return nil
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			writes++
			return nil
		},
	}).Build()
	r := baseResolver(t, Config{})
	if _, err := r.Inspect(t.Context(), c, Query{Objects: []client.Object{pinnedDriver("a", "b", "registry.example.com/x:v1")}}); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Errorf("Inspect wrote %d times", writes)
	}
}

func TestTheQueryNarrowsTheResult(t *testing.T) { // U-137
	r := baseResolver(t, Config{})
	c := liveClient(t, pinnedDriver("simplyblock", "simplyblock", "registry.example.com/csi-provisioner:v9"),
		pinnedDriver("other", "driver", "registry.example.com/csi-provisioner:v10"))
	got, err := r.Inspect(t.Context(), c, Query{Object: "SimplyblockDriver/other/driver"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Objects) != 1 || len(got.Images) != 0 {
		t.Errorf("narrowed to one object: %+v", got)
	}
	none, err := r.Inspect(t.Context(), c, Query{Object: "SimplyblockDriver/missing/driver"})
	if err != nil || len(none.Objects) != 0 || len(none.Images) != 0 {
		t.Errorf("an unknown object: %+v, %v", none, err)
	}
}

// node-agent is recorded as the node controller resolves it: with the
// control plane's image as its default (DefaultFrom), not the list's.
func TestTheRecordOfNodeAgentFollowsTheControlPlane(t *testing.T) {
	r := baseResolver(t, Config{})
	cp := &v1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: "simplyblock"}}
	cp.Spec.Source.Local = &v1alpha2.LocalControlPlane{Image: "registry.example.com/simplyblock:9.9.9"}
	all, err := r.All(t.Context(), liveClient(t, cp))
	if err != nil {
		t.Fatal(err)
	}
	if res := all.Images[Name(NodeAgent)]; res.Image != "registry.example.com/simplyblock:9.9.9" || res.From != SourceControlPlane {
		t.Errorf("node-agent = %+v, want the control plane's image", res)
	}
}

// A query object names its namespace: one without would sit beside the live
// object it was meant to replace.
func TestAQueryObjectWithoutANamespaceIsRefused(t *testing.T) {
	r := baseResolver(t, Config{})
	if _, err := r.Inspect(t.Context(), liveClient(t), Query{Objects: []client.Object{
		pinnedDriver("", "simplyblock", "registry.example.com/csi-provisioner:v10"),
	}}); err == nil {
		t.Error("a query object without a namespace was accepted")
	}
}

// An override of an entry not deployed on this distribution is reported as
// ignored, and one that fails twice is reported once.
func TestEveryIgnoredOverrideIsReportedOnce(t *testing.T) {
	r := baseResolver(t, Config{Distribution: inventory.DistributionOpenShift})
	got, err := r.Inspect(t.Context(), liveClient(t), Query{Overrides: map[Name]string{
		EBSCSIDriver:       "registry.example.com/ebs:v1",
		SnapshotController: "Not A Reference",
	}})
	if err != nil {
		t.Fatal(err)
	}
	count := func(name Name) int {
		n := 0
		for _, i := range got.Ignored {
			if strings.Contains(i, string(name)) {
				n++
			}
		}
		return n
	}
	if count(EBSCSIDriver) != 1 || count(SnapshotController) != 1 {
		t.Errorf("ignored = %v, want the EKS-only entry and the reference that does not parse, once each", got.Ignored)
	}
}
