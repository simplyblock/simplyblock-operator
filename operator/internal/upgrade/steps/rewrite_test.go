// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for §24's storage-version rewrite.
//
// What they hold still is the order: every object of a kind is written back
// before the CRD stops listing v1alpha1 as stored, because the list is the only
// thing that tells the API server, and the next CRD apply, that objects are
// still encoded at the old version.

package steps

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/crds"
)

var rewriter rewriteStorageVersions

const clustersCRD = "storageclusters.storage.simplyblock.io"

// convertingCRD is the embedded StorageCluster CRD, one of the two-version CRDs,
// as the cluster holds it once the upgrade applied it, with the stored versions
// given.
func convertingCRD(t *testing.T, stored ...string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	loaded, err := crds.LoadConverting()
	if err != nil {
		t.Fatalf("LoadConverting: %v", err)
	}
	for _, definition := range loaded {
		if definition.Name() != clustersCRD {
			continue
		}
		crd := installed(definition)
		// The converting CRDs convert through the operator's webhook, which
		// installed() leaves out for the CRDs a release upgrade applies.
		crd.Spec.Conversion = definition.Object.Spec.Conversion.DeepCopy()
		crd.Status.StoredVersions = stored
		return crd
	}
	t.Fatalf("%s is not one of the converting CRDs", clustersCRD)
	return nil
}

// rewriteScope is a migration scope whose fake cluster serves the CRD status
// subresource, which is where storedVersions is written.
func rewriteScope(t *testing.T, funcs *interceptor.Funcs, objects ...client.Object) *upgrade.Scope {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, apiextensionsv1.AddToScheme, simplyblockv1alpha2.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&apiextensionsv1.CustomResourceDefinition{})
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}
	return upgrade.NewScope(builder.Build(), "simplyblock", upgrade.StageMigrate,
		upgrade.Options{}, logf.Log, upgrade.DiscardReporter{})
}

func storageCluster(namespace, name string) *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

// crdSubject is the subject Subjects hands the step for the StorageCluster CRD.
func crdSubject() upgrade.Subject {
	loaded, _ := crds.LoadConverting()
	for _, definition := range loaded {
		if definition.Name() == clustersCRD {
			return subjectFor(definition)
		}
	}
	return upgrade.Subject{}
}

func storedVersionsOf(t *testing.T, scope *upgrade.Scope, name string) []string {
	t.Helper()
	var crd apiextensionsv1.CustomResourceDefinition
	if err := scope.Client.Get(t.Context(), types.NamespacedName{Name: name}, &crd); err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	return crd.Status.StoredVersions
}

func TestRewriteStorageVersions_SubjectsAreTheConvertingKinds(t *testing.T) {
	loaded, err := crds.LoadConverting()
	if err != nil {
		t.Fatalf("LoadConverting: %v", err)
	}
	var converting []string
	for _, definition := range loaded {
		if definition.Shape() == crds.ShapeConverting {
			converting = append(converting, definition.Name())
		}
	}

	subjects, err := rewriter.Subjects(t.Context(), rewriteScope(t, nil))
	if err != nil {
		t.Fatalf("Subjects: %v", err)
	}
	got := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		got = append(got, subject.Ref.Name)
	}
	if !slices.Equal(got, converting) {
		t.Errorf("subjects = %v, want the converting CRDs %v", got, converting)
	}
}

// Regression: GitHub #269. Nothing drained storedVersions, so a migrated
// cluster kept listing v1alpha1 and the single-version CRD could never be
// applied over it.
func TestRewriteStorageVersions_DescribesACRDStillListingV1alpha1(t *testing.T) {
	scope := rewriteScope(t, nil, convertingCRD(t, "v1alpha1", "v1alpha2"))

	action, err := rewriter.Describe(t.Context(), scope, crdSubject())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if action == nil {
		t.Fatal("described nothing for a CRD that still lists v1alpha1 as stored")
	}
	if !strings.Contains(action.Detail, "v1alpha1") {
		t.Errorf("detail = %q, want it to name the version being drained", action.Detail)
	}
	if done, _ := rewriter.Done(t.Context(), scope, crdSubject()); done {
		t.Error("Done claims a CRD that still lists v1alpha1")
	}
}

func TestRewriteStorageVersions_LeavesADrainedCRD(t *testing.T) {
	scope := rewriteScope(t, nil, convertingCRD(t, "v1alpha2"))

	action, err := rewriter.Describe(t.Context(), scope, crdSubject())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if action != nil {
		t.Errorf("described %s for a CRD that stores v1alpha2 alone", action.Verb)
	}
	if done, _ := rewriter.Done(t.Context(), scope, crdSubject()); !done {
		t.Error("Done does not claim a drained CRD")
	}
}

// §24 step 1: a write only re-encodes an object at the storage version, so the
// rewrite is pointless, and the drain a lie, while the CRD still stores v1alpha1.
func TestRewriteStorageVersions_RefusesACRDThatStillStoresV1alpha1(t *testing.T) {
	crd := convertingCRD(t, "v1alpha1")
	for i := range crd.Spec.Versions {
		crd.Spec.Versions[i].Storage = crd.Spec.Versions[i].Name == "v1alpha1"
	}
	scope := rewriteScope(t, nil, crd)

	err := rewriter.Validate(t.Context(), scope, crdSubject())
	if err == nil {
		t.Fatal("Validate accepted a CRD whose storage version is still v1alpha1")
	}
	if !strings.Contains(err.Error(), "v1alpha1") {
		t.Errorf("error = %v, want it to name the storage version", err)
	}
}

func TestRewriteStorageVersions_WritesEveryObjectThenDrainsTheList(t *testing.T) {
	a, b := storageCluster("simplyblock", "a"), storageCluster("tenant", "b")
	scope := rewriteScope(t, nil, convertingCRD(t, "v1alpha1", "v1alpha2"), a, b)
	before := map[string]string{}
	for _, obj := range []*simplyblockv1alpha2.StorageCluster{a, b} {
		var read simplyblockv1alpha2.StorageCluster
		if err := scope.Client.Get(t.Context(), client.ObjectKeyFromObject(obj), &read); err != nil {
			t.Fatal(err)
		}
		before[obj.Name] = read.ResourceVersion
	}

	if err := rewriter.Apply(t.Context(), scope, crdSubject()); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	for _, obj := range []*simplyblockv1alpha2.StorageCluster{a, b} {
		var read simplyblockv1alpha2.StorageCluster
		if err := scope.Client.Get(t.Context(), client.ObjectKeyFromObject(obj), &read); err != nil {
			t.Fatal(err)
		}
		if read.ResourceVersion == before[obj.Name] {
			t.Errorf("%s/%s was not written back, so it is still encoded as it was", obj.Namespace, obj.Name)
		}
	}
	if got := storedVersionsOf(t, scope, clustersCRD); !slices.Equal(got, []string{"v1alpha2"}) {
		t.Errorf("storedVersions = %v, want [v1alpha2]", got)
	}
	if err := rewriter.Verify(t.Context(), scope, crdSubject()); err != nil {
		t.Errorf("Verify: %v", err)
	}
}

// §24: the rewrite races the operator writing status, and a conflict is
// retried against the fresh object rather than ending the run.
func TestRewriteStorageVersions_RetriesAConflict(t *testing.T) {
	conflicts := 1
	funcs := &interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetName() == "a" && conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(schema.GroupResource{Resource: "storageclusters"}, "a", nil)
			}
			return c.Update(ctx, obj, opts...)
		},
	}
	scope := rewriteScope(t, funcs, convertingCRD(t, "v1alpha1", "v1alpha2"),
		storageCluster("simplyblock", "a"))

	if err := rewriter.Apply(t.Context(), scope, crdSubject()); err != nil {
		t.Fatalf("Apply gave up on a conflict: %v", err)
	}
	if conflicts != 0 {
		t.Fatal("the interceptor was never reached, so the test proves nothing")
	}
	if got := storedVersionsOf(t, scope, clustersCRD); !slices.Equal(got, []string{"v1alpha2"}) {
		t.Errorf("storedVersions = %v, want [v1alpha2]", got)
	}
}

// A failed write leaves the list as it was: dropping v1alpha1 from it with an
// object still encoded there makes that object unreadable once the version goes.
func TestRewriteStorageVersions_KeepsTheListWhenAWriteFails(t *testing.T) {
	funcs := &interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetName() == "b" {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "storageclusters"}, "b", nil)
			}
			return c.Update(ctx, obj, opts...)
		},
	}
	scope := rewriteScope(t, funcs, convertingCRD(t, "v1alpha1", "v1alpha2"),
		storageCluster("simplyblock", "a"), storageCluster("simplyblock", "b"))

	if err := rewriter.Apply(t.Context(), scope, crdSubject()); err == nil {
		t.Fatal("Apply succeeded with an object it could not write")
	}
	if got := storedVersionsOf(t, scope, clustersCRD); !slices.Contains(got, "v1alpha1") {
		t.Errorf("storedVersions = %v, and an object is still encoded at v1alpha1", got)
	}
}

// TestRewriteStorageVersions_RefusesACRDThatDoesNotConvertByWebhook. Without
// the webhook, the API server converts by changing apiVersion alone, and an
// object listed at v1alpha2 and written back loses every field the v1alpha2
// schema prunes.
//
// Regression: GitHub #269.
func TestRewriteStorageVersions_RefusesACRDThatDoesNotConvertByWebhook(t *testing.T) {
	crd := convertingCRD(t, "v1alpha1", "v1alpha2")
	crd.Spec.Conversion = &apiextensionsv1.CustomResourceConversion{Strategy: apiextensionsv1.NoneConverter}
	scope := rewriteScope(t, nil, crd)

	err := rewriter.Validate(t.Context(), scope, crdSubject())
	if err == nil {
		t.Fatal("Validate accepted a converting CRD whose conversion strategy is None")
	}
	if !strings.Contains(err.Error(), "Webhook") {
		t.Errorf("error = %v, want it to name the conversion strategy", err)
	}
}

// TestRewriteStorageVersions_RefusesWhenConversionDoesNotAnswer. Reading the
// kind at the storage version is what goes through the webhook, so a webhook
// that is not serving is refused before the first write.
//
// Regression: GitHub #269.
func TestRewriteStorageVersions_RefusesWhenConversionDoesNotAnswer(t *testing.T) {
	funcs := &interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Kind == "StorageClusterList" {
				return apierrors.NewInternalError(fmt.Errorf("conversion webhook for %s failed: connection refused",
					"storage.simplyblock.io/v1alpha1, Kind=StorageCluster"))
			}
			return c.List(ctx, list, opts...)
		},
	}
	scope := rewriteScope(t, funcs, convertingCRD(t, "v1alpha1", "v1alpha2"), storageCluster("simplyblock", "a"))

	if err := rewriter.Validate(t.Context(), scope, crdSubject()); err == nil {
		t.Fatal("Validate accepted a CRD whose conversion webhook does not answer")
	}
}

