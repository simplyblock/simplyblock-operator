package groupsnapshot

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
)

func crdWith(labels, annotations map[string]string) *unstructured.Unstructured {
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(crdGVK)
	crd.SetName("volumegroupsnapshots." + Group)
	crd.SetLabels(labels)
	crd.SetAnnotations(annotations)
	return crd
}

func TestWhoseCRDsAreSimplyblocks(t *testing.T) {
	helm := map[string]string{helmManagedByLabel: helmManagedBy}
	for name, tc := range map[string]struct {
		labels, annotations map[string]string
		want                bool
	}{
		"the operator's own manifest": {
			labels: map[string]string{prerequisites.LabelInstalledBy: prerequisites.SnapshotController.Name}, want: true},
		"the chart, released into the operator's namespace": {
			labels: helm, annotations: map[string]string{helmReleaseNamespaceKey: "simplyblock"}, want: true},
		"another chart, released elsewhere": {
			labels: helm, annotations: map[string]string{helmReleaseNamespaceKey: "snapshots"}},
		"a release namespace without Helm's label": {
			annotations: map[string]string{helmReleaseNamespaceKey: "simplyblock"}},
		"another prerequisite's label": {
			labels: map[string]string{prerequisites.LabelInstalledBy: "cert-manager"}},
		"a platform's, with no mark at all": {},
	} {
		t.Run(name, func(t *testing.T) {
			if got := InstalledBySimplyblock("simplyblock")(crdWith(tc.labels, tc.annotations)); got != tc.want {
				t.Errorf("ours = %v, want %v", got, tc.want)
			}
		})
	}
}

// An operator that does not know its namespace cannot tell the simplyblock
// chart from any other, and takes none for its own.
func TestAnUnknownOperatorNamespaceClaimsNoChart(t *testing.T) {
	crd := crdWith(map[string]string{helmManagedByLabel: helmManagedBy}, map[string]string{helmReleaseNamespaceKey: ""})
	if InstalledBySimplyblock("")(crd) {
		t.Error("a Helm release with no namespace was taken for the simplyblock chart")
	}
}

func TestTheShippedCRDsServeEveryVersionAndStoreV1(t *testing.T) {
	shipped, err := ShippedCRDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(shipped) != 3 {
		t.Fatalf("shipped = %d CRDs", len(shipped))
	}
	for name, crd := range shipped {
		if got := storageVersion(crd); got != StorageVersion {
			t.Errorf("%s stores %q", name, got)
		}
		// Every version an object or a manifest of an earlier release is
		// written at, and the one a platform hands the group over at.
		for _, version := range Versions {
			if !serves(crd, version) {
				t.Errorf("%s does not serve %s", name, version)
			}
		}
		if _, marked := crd.GetLabels()[prerequisites.LabelInstalledBy]; marked {
			t.Errorf("%s says the operator installed it; applied over the chart's CRD it would claim it", name)
		}
		if _, marked := crd.GetAnnotations()[prerequisites.AnnotationDigest]; marked {
			t.Errorf("%s carries the manifest digest of a prerequisite", name)
		}
	}
}

func TestTheSnapshotControllerIsRolledOnceTheCRDsAreMigrated(t *testing.T) {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: snapshotControllerNamespace, Name: snapshotControllerName}}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(deployment).Build()
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	h := &Handover{Migration: Migration{Client: c}, Now: func() time.Time { return at }}

	if err := h.restartSnapshotController(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := &appsv1.Deployment{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(deployment), got); err != nil {
		t.Fatal(err)
	}
	if stamp := got.Spec.Template.Annotations[restartedAnnotation]; stamp != "2026-12-01T12:00:00Z" {
		t.Errorf("pod template annotation = %q, want the time of the migration", stamp)
	}
}

// OpenShift and any cluster whose administrator runs the controller have none
// of ours to roll.
func TestAClusterWithoutOurSnapshotControllerIsNotAnError(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	h := &Handover{Migration: Migration{Client: c}}
	if err := h.restartSnapshotController(context.Background()); err != nil {
		t.Errorf("err = %v", err)
	}
}

// A cluster with none of the group's CRDs, which is every cluster the platform
// has not given them to and the chart was told not to: one look, nothing done.
func TestAClusterWithoutTheCRDsHasNothingToMigrate(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	m := Migration{Client: c, Ours: func(*unstructured.Unstructured) bool { return true }}
	progress, err := m.Run(context.Background())
	if err != nil || progress.Changed() || !progress.Done() || len(progress.Foreign) != 0 {
		t.Errorf("progress = %+v, err = %v", progress, err)
	}
}

// A platform's CRDs, already at v1: not ours, and not reported as something
// somebody still has to migrate.
func TestCRDsAlreadyAtV1AreNotReported(t *testing.T) {
	objs := make([]client.Object, 0, len(CRDNames()))
	for _, name := range CRDNames() {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdGVK)
		crd.SetName(name)
		_ = unstructured.SetNestedStringSlice(crd.Object, []string{StorageVersion}, "status", "storedVersions")
		objs = append(objs, crd)
	}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()
	m := Migration{Client: c, Ours: func(*unstructured.Unstructured) bool { return false }}
	progress, err := m.Run(context.Background())
	if err != nil || progress.Changed() || len(progress.Foreign) != 0 {
		t.Errorf("progress = %+v, err = %v", progress, err)
	}
}

// Only the reference to a group snapshot at another version is touched: other
// owners, and members already naming v1, are as they were.
func TestOnlyGroupSnapshotOwnersAtAnotherVersionAreRetargeted(t *testing.T) {
	snapshot := func(name string, owners ...metav1.OwnerReference) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("snapshot.storage.k8s.io/v1")
		u.SetKind("VolumeSnapshot")
		u.SetNamespace("default")
		u.SetName(name)
		u.SetOwnerReferences(owners)
		return u
	}
	group := func(version string) metav1.OwnerReference {
		return metav1.OwnerReference{APIVersion: Group + "/" + version, Kind: KindVolumeGroupSnapshot, Name: "gs", UID: "group-uid"}
	}
	other := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "cm", UID: "cm-uid"}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		snapshot("old-member", group("v1beta1"), other),
		snapshot("beta2-member", group("v1beta2")),
		snapshot("new-member", group(StorageVersion)),
		snapshot("standalone", other),
		snapshot("no-owner"),
	).Build()

	retargeted, err := Migration{Client: c}.retargetOwners(context.Background())
	if err != nil || retargeted != 2 {
		t.Fatalf("retargeted = %d, err = %v; want the two members named at an older version", retargeted, err)
	}
	for name, want := range map[string][]metav1.OwnerReference{
		"old-member":   {group(StorageVersion), other},
		"beta2-member": {group(StorageVersion)},
		"new-member":   {group(StorageVersion)},
		"standalone":   {other},
		"no-owner":     nil,
	} {
		got := snapshot(name)
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(got), got); err != nil {
			t.Fatal(err)
		}
		if owners := got.GetOwnerReferences(); len(owners) != len(want) {
			t.Errorf("%s: owners = %+v, want %+v", name, owners, want)
		} else {
			for i := range want {
				if owners[i].APIVersion != want[i].APIVersion || owners[i].UID != want[i].UID || owners[i].Kind != want[i].Kind {
					t.Errorf("%s: owner %d = %+v, want %+v", name, i, owners[i], want[i])
				}
			}
		}
	}
}
