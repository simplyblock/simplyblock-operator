// The handover of the VolumeGroupSnapshot CRDs, against a real apiserver: only
// one enforces storedVersions, converts between versions, and prunes by schema.

package groupsnapshot_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/simplyblock/simplyblock-operator/internal/groupsnapshot"
	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
)

const (
	oursLabel = "groupsnapshot-test/ours"
	driver    = "csi.simplyblock.io"
	deadline  = 60 * time.Second
)

var crdGVK = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

var volumeSnapshotGVK = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}

const volumeSnapshotCRD = "volumesnapshots.snapshot.storage.k8s.io"

// installVolumeSnapshots gives the cluster a VolumeSnapshot kind, with no
// schema to speak of: the migration reads and writes its metadata only.
func installVolumeSnapshots(ctx context.Context, t *testing.T, c client.Client) {
	t.Helper()
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(crdGVK)
	crd.SetName(volumeSnapshotCRD)
	// A CRD in a *.k8s.io group is refused without this annotation.
	crd.SetAnnotations(map[string]string{"api-approved.kubernetes.io": "unapproved, a test fixture"})
	crd.Object["spec"] = map[string]any{
		"group": volumeSnapshotGVK.Group,
		"scope": "Namespaced",
		"names": map[string]any{
			"kind": "VolumeSnapshot", "listKind": "VolumeSnapshotList",
			"plural": "volumesnapshots", "singular": "volumesnapshot",
		},
		"versions": []any{map[string]any{
			"name": "v1", "served": true, "storage": true,
			"schema": map[string]any{"openAPIV3Schema": map[string]any{
				"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
		}},
	}
	if err := c.Create(ctx, crd); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("installing the VolumeSnapshot kind: %v", err)
	}
	eventually(t, "VolumeSnapshots to be served", func() error {
		l := &unstructured.UnstructuredList{}
		l.SetGroupVersionKind(volumeSnapshotGVK.GroupVersion().WithKind("VolumeSnapshotList"))
		return c.List(ctx, l)
	})
}

// member is a VolumeSnapshot owned by the group snapshot, named as the
// snapshot controller of the old release names it: at v1beta1.
func member(ctx context.Context, t *testing.T, c client.Client, owner *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	snapshot := &unstructured.Unstructured{}
	snapshot.SetGroupVersionKind(volumeSnapshotGVK)
	snapshot.SetNamespace(owner.GetNamespace())
	snapshot.SetName("member")
	snapshot.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: groupsnapshot.Group + "/v1beta1", Kind: groupsnapshot.KindVolumeGroupSnapshot,
		Name: owner.GetName(), UID: owner.GetUID(),
	}})
	snapshot.Object["spec"] = map[string]any{"source": map[string]any{"persistentVolumeClaimName": "data"}}
	if err := c.Create(ctx, snapshot); err != nil {
		t.Fatalf("creating the member snapshot: %v", err)
	}
	return snapshot
}

// envtestAssets is KUBEBUILDER_ASSETS, or the first version under the
// repository's .bin/k8s, which is what lets the test run from an editor.
func envtestAssets() string {
	if dir := os.Getenv("KUBEBUILDER_ASSETS"); dir != "" {
		return dir
	}
	base := filepath.Join("..", "..", "..", ".bin", "k8s")
	entries, _ := os.ReadDir(base)
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join(base, e.Name())
		}
	}
	return ""
}

// existingCluster reports whether the tests run against a cluster that outlives
// them (envtest's USE_EXISTING_CLUSTER), not an apiserver of their own.
func existingCluster() bool { return os.Getenv("USE_EXISTING_CLUSTER") == "true" }

// cluster starts a test apiserver carrying the CRDs simplyblock installed up to
// external-snapshotter 8.2.0. On a cluster that outlives the test they are
// removed again when it ends.
func cluster(t *testing.T, ours bool) client.Client {
	t.Helper()
	env := &envtest.Environment{BinaryAssetsDirectory: envtestAssets()}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start the test apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if existingCluster() {
		removeCRDs(ctx, t, c)
		t.Cleanup(func() { removeCRDs(ctx, t, c) })
	}

	for _, name := range groupsnapshot.CRDNames() {
		plural := strings.TrimSuffix(name, "."+groupsnapshot.Group)
		raw, err := os.ReadFile(filepath.Join("testdata", "v1beta1-"+plural+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		crd := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(raw, &crd.Object); err != nil {
			t.Fatal(err)
		}
		if ours {
			crd.SetLabels(map[string]string{oursLabel: "true"})
		}
		if err := c.Create(ctx, crd); err != nil {
			t.Fatalf("installing %s: %v", name, err)
		}
	}
	eventually(t, "the v1beta1 kinds to be served", func() error { return served(ctx, c, "v1beta1") })
	return c
}

// removeCRDs deletes the group's CRDs and waits until they are gone, so a test
// run against a cluster that outlives it starts from none.
func removeCRDs(ctx context.Context, t *testing.T, c client.Client) {
	t.Helper()
	for _, name := range append(groupsnapshot.CRDNames(), volumeSnapshotCRD) {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdGVK)
		crd.SetName(name)
		if err := c.Delete(ctx, crd); err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("removing %s: %v", name, err)
		}
	}
	eventually(t, "the CRDs to be gone", func() error {
		for _, name := range groupsnapshot.CRDNames() {
			crd := &unstructured.Unstructured{}
			crd.SetGroupVersionKind(crdGVK)
			err := c.Get(ctx, client.ObjectKey{Name: name}, crd)
			if err == nil {
				return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "customresourcedefinitions"}, name)
			}
			if !apierrors.IsNotFound(err) {
				return err
			}
		}
		return nil
	})
}

// served reports an error until the cluster serves all three kinds at version.
func served(ctx context.Context, c client.Client, version string) error {
	for _, kind := range []string{
		groupsnapshot.KindVolumeGroupSnapshot,
		groupsnapshot.KindVolumeGroupSnapshotContent,
		groupsnapshot.KindVolumeGroupSnapshotClass,
	} {
		if err := c.List(ctx, list(kind, version)); err != nil {
			return err
		}
	}
	return nil
}

func eventually(t *testing.T, what string, try func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(deadline); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if err = try(); err == nil {
			return
		}
	}
	t.Fatalf("waiting for %s: %v", what, err)
}

func object(kind, version, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: groupsnapshot.Group, Version: version, Kind: kind})
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

func list(kind, version string) *unstructured.UnstructuredList {
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(schema.GroupVersionKind{Group: groupsnapshot.Group, Version: version, Kind: kind + "List"})
	return l
}

// shipped are the group's CRDs of this release, from the manifest the operator applies.
func shipped(t *testing.T) map[string]*unstructured.Unstructured {
	t.Helper()
	objs, err := prerequisites.SnapshotController.Objects()
	if err != nil {
		t.Fatal(err)
	}
	crds := map[string]*unstructured.Unstructured{}
	for _, o := range objs {
		if o.GetKind() == crdGVK.Kind && slices.Contains(groupsnapshot.CRDNames(), o.GetName()) {
			crds[o.GetName()] = o
		}
	}
	if len(crds) != len(groupsnapshot.CRDNames()) {
		t.Fatalf("the snapshot controller manifest ships %d of the group's CRDs", len(crds))
	}
	return crds
}

func migration(t *testing.T, c client.Client) groupsnapshot.Migration {
	return groupsnapshot.Migration{
		Client:     c,
		Shipped:    shipped(t),
		Ours:       func(crd *unstructured.Unstructured) bool { return crd.GetLabels()[oursLabel] == "true" },
		FieldOwner: "groupsnapshot-test",
	}
}

// A group snapshot as the 8.2 snapshot controller leaves it: class, snapshot,
// and a content that names its two members as handle pairs.
func seed(ctx context.Context, t *testing.T, c client.Client) []any {
	t.Helper()
	class := object(groupsnapshot.KindVolumeGroupSnapshotClass, "v1beta1", "", "gsc")
	class.Object["driver"] = driver
	class.Object["deletionPolicy"] = "Delete"

	snapshot := object(groupsnapshot.KindVolumeGroupSnapshot, "v1beta1", "default", "gs")
	snapshot.Object["spec"] = map[string]any{
		"volumeGroupSnapshotClassName": "gsc",
		"source":                       map[string]any{"volumeGroupSnapshotContentName": "content"},
	}

	content := object(groupsnapshot.KindVolumeGroupSnapshotContent, "v1beta1", "", "content")
	content.Object["spec"] = map[string]any{
		"driver":                       driver,
		"deletionPolicy":               "Retain",
		"volumeGroupSnapshotClassName": "gsc",
		"volumeGroupSnapshotRef":       map[string]any{"name": "gs", "namespace": "default"},
		"source": map[string]any{"groupSnapshotHandles": map[string]any{
			"volumeGroupSnapshotHandle": "group-1",
			"volumeSnapshotHandles":     []any{"snap-1", "snap-2"},
		}},
	}
	for _, o := range []*unstructured.Unstructured{class, snapshot, content} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatalf("creating %s: %v", o.GetKind(), err)
		}
	}
	pairs := []any{
		map[string]any{"volumeHandle": "vol-1", "snapshotHandle": "snap-1"},
		map[string]any{"volumeHandle": "vol-2", "snapshotHandle": "snap-2"},
	}
	content.Object["status"] = map[string]any{
		"readyToUse":                   true,
		"volumeGroupSnapshotHandle":    "group-1",
		"volumeSnapshotHandlePairList": pairs,
	}
	if err := c.Status().Update(ctx, content); err != nil {
		t.Fatalf("writing the content's status: %v", err)
	}
	return pairs
}

func storedVersions(ctx context.Context, t *testing.T, c client.Client) map[string][]string {
	t.Helper()
	stored := map[string][]string{}
	for _, name := range groupsnapshot.CRDNames() {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdGVK)
		if err := c.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
			t.Fatal(err)
		}
		stored[name], _, _ = unstructured.NestedStringSlice(crd.Object, "status", "storedVersions")
	}
	return stored
}

func everyCRD(versions ...string) map[string][]string {
	want := map[string][]string{}
	for _, name := range groupsnapshot.CRDNames() {
		want[name] = versions
	}
	return want
}

// handOver does what a platform that owns the group does: replace each CRD by
// one that has v1 and nothing else.
func handOver(ctx context.Context, c client.Client) error {
	for _, name := range groupsnapshot.CRDNames() {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdGVK)
		if err := c.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
			return err
		}
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		var only []any
		for _, v := range versions {
			version := v.(map[string]any)
			if version["name"] == "v1" {
				version["storage"] = true
				only = append(only, version)
			}
		}
		if len(only) == 0 {
			// The CRDs of the chart today have no v1 to keep; the platform's have.
			only = []any{map[string]any{
				"name": "v1", "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{
					"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
			}}
		}
		if err := unstructured.SetNestedSlice(crd.Object, only, "spec", "versions"); err != nil {
			return err
		}
		if err := c.Update(ctx, crd); err != nil {
			return err
		}
	}
	return nil
}

func TestTheCRDsSimplyblockInstalledAreHandedOverWithTheirGroupSnapshots(t *testing.T) {
	ctx := context.Background()
	c := cluster(t, true)
	pairs := seed(ctx, t, c)
	installVolumeSnapshots(ctx, t, c)
	owner := object(groupsnapshot.KindVolumeGroupSnapshot, "v1beta1", "default", "gs")
	if err := c.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
		t.Fatal(err)
	}
	snapshot := member(ctx, t, c, owner)
	m := migration(t, c)

	// The fault this exists for.
	err := handOver(ctx, c)
	if err == nil || !strings.Contains(err.Error(), "storedVersions") {
		t.Fatalf("a v1-only CRD over v1beta1 objects: err = %v, want a refusal naming storedVersions", err)
	}

	first, err := m.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Applied) != 3 || first.Done() || len(first.Pruned) != 0 {
		t.Fatalf("first pass = %+v, want the three shipped CRDs applied and nothing pruned", first)
	}

	// Between the passes the content has no members for a v1 reader: this is
	// what a rewrite without the conversion would store.
	eventually(t, "v1 to be served", func() error { return served(ctx, c, "v1") })
	before := object(groupsnapshot.KindVolumeGroupSnapshotContent, "v1", "", "content")
	if err := c.Get(ctx, client.ObjectKeyFromObject(before), before); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedSlice(before.Object, "status", "volumeSnapshotInfoList"); found {
		t.Fatal("the content read at v1 has an info list before it was converted; the conversion is not needed")
	}

	var second groupsnapshot.Progress
	eventually(t, "the second pass", func() error {
		second, err = m.Run(ctx)
		return err
	})
	if second.Converted != 1 || second.Retargeted != 1 || second.Rewritten != 3 || len(second.Pruned) != 3 || !second.Done() {
		t.Fatalf("second pass = %+v, want 1 content converted, 1 owner retargeted, 3 objects rewritten, 3 CRDs pruned", second)
	}
	// The member names its group snapshot at v1, the same object as before.
	if err := c.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot); err != nil {
		t.Fatal(err)
	}
	owners := snapshot.GetOwnerReferences()
	if len(owners) != 1 || owners[0].APIVersion != groupsnapshot.Group+"/v1" || owners[0].UID != owner.GetUID() {
		t.Fatalf("owners of the member after the migration = %+v", owners)
	}
	if got := storedVersions(ctx, t, c); !reflect.DeepEqual(got, everyCRD("v1")) {
		t.Fatalf("storedVersions = %v", got)
	}

	third, err := m.Run(ctx)
	if err != nil || third.Changed() {
		t.Fatalf("third pass = %+v, %v; want nothing left to do", third, err)
	}

	if err := handOver(ctx, c); err != nil {
		t.Fatalf("the hand-over after the migration: %v", err)
	}
	content := object(groupsnapshot.KindVolumeGroupSnapshotContent, "v1", "", "content")
	eventually(t, "the content to be read from the platform's CRD", func() error {
		return c.Get(ctx, client.ObjectKeyFromObject(content), content)
	})
	members, _, _ := unstructured.NestedSlice(content.Object, "status", "volumeSnapshotInfoList")
	if !reflect.DeepEqual(members, pairs) {
		t.Errorf("members after the hand-over = %v, want %v", members, pairs)
	}
	handle, _, _ := unstructured.NestedString(content.Object, "status", "volumeGroupSnapshotHandle")
	if handle != "group-1" {
		t.Errorf("group snapshot handle after the hand-over = %q", handle)
	}
	for _, o := range []*unstructured.Unstructured{
		object(groupsnapshot.KindVolumeGroupSnapshot, "v1", "default", "gs"),
		object(groupsnapshot.KindVolumeGroupSnapshotClass, "v1", "", "gsc"),
	} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
			t.Errorf("%s after the hand-over: %v", o.GetKind(), err)
		}
	}
}

func TestCRDsSomebodyElseInstalledAreLeftAlone(t *testing.T) {
	ctx := context.Background()
	c := cluster(t, false)
	seed(ctx, t, c)

	progress, err := migration(t, c).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if progress.Changed() || len(progress.Foreign) != 3 {
		t.Fatalf("pass = %+v, want three foreign CRDs and nothing written", progress)
	}
	if got := storedVersions(ctx, t, c); !reflect.DeepEqual(got, everyCRD("v1beta1")) {
		t.Fatalf("storedVersions = %v, want them untouched", got)
	}
}

// What the migration guards against: storedVersions pruned while an object is
// still stored at the old version. The object cannot be read once the version
// is gone.
func TestPruningWithoutRewritingLosesTheObjects(t *testing.T) {
	if existingCluster() {
		// It ends with CRDs the apiserver can no longer list the instances of,
		// and so can no longer delete.
		t.Skip("leaves the cluster with CRDs that cannot be removed")
	}
	ctx := context.Background()
	c := cluster(t, true)
	seed(ctx, t, c)
	m := migration(t, c)
	if _, err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "v1 to be served", func() error { return served(ctx, c, "v1") })

	for _, name := range groupsnapshot.CRDNames() {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdGVK)
		if err := c.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
			t.Fatal(err)
		}
		_ = unstructured.SetNestedStringSlice(crd.Object, []string{"v1"}, "status", "storedVersions")
		if err := c.Status().Update(ctx, crd); err != nil {
			t.Fatal(err)
		}
	}
	if err := handOver(ctx, c); err != nil {
		t.Fatalf("the hand-over: %v", err)
	}

	snapshot := object(groupsnapshot.KindVolumeGroupSnapshot, "v1", "default", "gs")
	var readErr error
	eventually(t, "the platform's CRD to be the one served", func() error {
		readErr = c.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot)
		if readErr == nil {
			return apierrors.NewInternalError(os.ErrExist)
		}
		return nil
	})
	if !strings.Contains(readErr.Error(), "v1beta1") {
		t.Errorf("reading the group snapshot: %v, want it refused for being stored at v1beta1", readErr)
	}
}
