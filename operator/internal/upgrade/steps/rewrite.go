// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// §24's storage-version rewrite: every object of a converting kind written back
// unchanged, and then the CRD's status.storedVersions narrowed to the storage
// version.
//
// Applying the two-version CRDs moved the storage version and nothing in etcd.
// An object nobody has written since is still encoded at v1alpha1, and the CRD
// keeps listing v1alpha1 as stored for as long as one might be. The API server
// refuses a CRD that drops a version the list still names, so without this step
// the single-version CRD every install channel ships can never be applied over a
// migrated cluster, and v1alpha1 stays served there indefinitely.
//
// It is a step of its own, in the last phase before the migration verifies,
// because it is the one write that has nothing to do with the resource model:
// it changes how an object is encoded and nothing about what it says.

package steps

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/crds"
)

// IDRewriteStorage is §24's step.
const IDRewriteStorage upgrade.ID = "rewrite-storage-versions"

// Pacing of the rewrite (§24: "it is paced"). The cluster's API server is also
// serving a running storage system, and the operator is writing status to the
// same objects, so the rewrite holds itself to a rate a busy control loop does
// not notice rather than to what the API server could take.
const (
	rewriteQPS   = 10
	rewriteBurst = 10
)

// rewriteStorageVersions drains v1alpha1 from the stored versions of each
// converting CRD, one subject per CRD.
type rewriteStorageVersions struct{}

func (rewriteStorageVersions) ID() upgrade.ID         { return IDRewriteStorage }
func (rewriteStorageVersions) Stage() upgrade.Stage   { return upgrade.StageMigrate }
func (rewriteStorageVersions) Phase() upgrade.Phase   { return upgrade.PhaseRewriting }
func (rewriteStorageVersions) Requires() []upgrade.ID { return nil }

func (rewriteStorageVersions) Description() string {
	return "writes every object of a converting kind back unchanged, so it is encoded at the storage version, " +
		"then narrows the CRD's stored versions to that version"
}

// Subjects is one per converting CRD this binary carries. The kinds born at
// v1alpha2 and the kinds that never converted have one version, so they have
// nothing stored at another and are not asked about (§24).
func (rewriteStorageVersions) Subjects(context.Context, *upgrade.Scope) ([]upgrade.Subject, error) {
	loaded, err := crds.LoadConverting()
	if err != nil {
		return nil, err
	}
	var out []upgrade.Subject
	for _, definition := range loaded {
		if definition.Shape() == crds.ShapeConverting {
			out = append(out, subjectFor(definition))
		}
	}
	return out, nil
}

// Describe reports a CRD that still lists a version other than its storage
// version as stored.
func (r rewriteStorageVersions) Describe(
	ctx context.Context, s *upgrade.Scope, subject upgrade.Subject,
) (*upgrade.Action, error) {
	desired, live, err := r.read(ctx, s, subject)
	if err != nil || desired == nil || live == nil {
		return nil, err
	}
	storage, _ := desired.Storage()
	stale := staleVersions(live, storage)
	if len(stale) == 0 {
		return nil, nil
	}
	return &upgrade.Action{
		Rule:   IDRewriteStorage,
		Verb:   upgrade.VerbRewrite,
		Object: subject.Ref,
		Detail: fmt.Sprintf("every %s, then stored versions %s → %s",
			desired.Kind(), strings.Join(live.Status.StoredVersions, ", "), storage),
	}, nil
}

// Done claims a CRD whose stored versions are its storage version alone.
func (r rewriteStorageVersions) Done(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) (bool, error) {
	desired, live, err := r.read(ctx, s, subject)
	if err != nil || desired == nil || live == nil {
		return false, err
	}
	storage, _ := desired.Storage()
	return len(staleVersions(live, storage)) == 0, nil
}

// Validate refuses three states the rewrite would damage or misreport.
//
//   - The storage version is not yet the one this binary carries (§24 step 1).
//     A write encodes an object at the storage version, so rewriting before the
//     CRD moved re-encodes everything at the old version, and narrowing the list
//     then would claim a drain that did not happen.
//   - The CRD serves more than one version and does not convert through the
//     webhook. The API server then converts by changing apiVersion alone, and an
//     object read at the storage version and written back loses every field
//     that version's schema prunes.
//   - Reading the kind at the storage version fails. That read is what goes
//     through the conversion webhook, so a webhook that is not serving is
//     refused here, before the first write.
func (r rewriteStorageVersions) Validate(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	desired, live, err := r.read(ctx, s, subject)
	if err != nil || desired == nil {
		return err
	}
	if live == nil {
		return fmt.Errorf("%s is not installed, so apply-crds has not run", subject.Ref.Name)
	}
	storage, _ := desired.Storage()
	for _, version := range live.Spec.Versions {
		if version.Storage && version.Name != storage {
			return fmt.Errorf("%s still stores at %s, and the rewrite only drains it once the CRD stores at %s",
				live.Name, version.Name, storage)
		}
	}
	if servedVersions(live) > 1 && (live.Spec.Conversion == nil ||
		live.Spec.Conversion.Strategy != apiextensionsv1.WebhookConverter) {
		return fmt.Errorf("%s serves %d versions and does not convert by Webhook, so an object read at %s "+
			"and written back would lose what that schema prunes", live.Name, servedVersions(live), storage)
	}
	probe := &unstructured.UnstructuredList{}
	probe.SetGroupVersionKind(desiredGVK(desired, storage, desired.Kind()+"List"))
	if err := s.Client.List(ctx, probe, client.Limit(1)); err != nil {
		return fmt.Errorf("reading %s at %s, which goes through the conversion webhook: %w",
			desired.Kind(), storage, err)
	}
	return nil
}

// servedVersions counts the versions a CRD serves.
func servedVersions(crd *apiextensionsv1.CustomResourceDefinition) int {
	n := 0
	for _, version := range crd.Spec.Versions {
		if version.Served {
			n++
		}
	}
	return n
}

// Apply writes every object back, and narrows the stored versions only once
// every write succeeded: an object left at the old encoding with the list no
// longer naming it is an object the API server cannot read once the version
// goes.
func (r rewriteStorageVersions) Apply(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	if err := r.Validate(ctx, s, subject); err != nil {
		return err
	}
	desired, _, err := r.read(ctx, s, subject)
	if err != nil || desired == nil {
		return err
	}
	storage, _ := desired.Storage()

	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(desiredGVK(desired, storage, desired.Kind()+"List"))
	if err := s.Client.List(ctx, list); err != nil {
		return fmt.Errorf("listing every %s: %w", desired.Kind(), err)
	}

	limiter := flowcontrol.NewTokenBucketRateLimiter(rewriteQPS, rewriteBurst)
	defer limiter.Stop()
	for i := range list.Items {
		if err := limiter.Wait(ctx); err != nil {
			return err
		}
		if err := rewriteOne(ctx, s.Client, &list.Items[i]); err != nil {
			return err
		}
	}
	s.Log.Info("rewrote every object at the storage version", "kind", desired.Kind(), "objects", len(list.Items))

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var live apiextensionsv1.CustomResourceDefinition
		if err := s.Client.Get(ctx, types.NamespacedName{Name: subject.Ref.Name}, &live); err != nil {
			return err
		}
		live.Status.StoredVersions = []string{storage}
		return s.Client.Status().Update(ctx, &live)
	})
}

// rewriteConflictRetries is how often one object's write is retried against a
// fresh read before the rewrite gives up on it.
const rewriteConflictRetries = 5

// rewriteOne writes one object back unchanged.
//
// The write carries the resourceVersion it read, so an operator write in
// between is a conflict rather than something this overwrites, and a conflict
// is retried against the fresh object. An object deleted in the meantime needs
// no rewrite.
func rewriteOne(ctx context.Context, c client.Client, obj *unstructured.Unstructured) error {
	for attempt := 0; ; attempt++ {
		err := c.Update(ctx, obj)
		switch {
		case err == nil, apierrors.IsNotFound(err):
			return nil
		case !apierrors.IsConflict(err) || attempt == rewriteConflictRetries:
			return fmt.Errorf("rewriting %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
		}

		fresh := &unstructured.Unstructured{}
		fresh.SetGroupVersionKind(obj.GroupVersionKind())
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), fresh); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("re-reading %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
		}
		obj = fresh
	}
}

// Verify re-reads the CRD and holds it to the storage version alone.
func (r rewriteStorageVersions) Verify(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	desired, live, err := r.read(ctx, s, subject)
	if err != nil || desired == nil {
		return err
	}
	if live == nil {
		return fmt.Errorf("%s is gone", subject.Ref.Name)
	}
	storage, _ := desired.Storage()
	if stale := staleVersions(live, storage); len(stale) > 0 {
		return fmt.Errorf("%s still lists %s as stored", live.Name, strings.Join(stale, ", "))
	}
	return nil
}

// read resolves the subject the way applyCRDs does, against the converting set.
func (rewriteStorageVersions) read(
	ctx context.Context, s *upgrade.Scope, subject upgrade.Subject,
) (*crds.Definition, *apiextensionsv1.CustomResourceDefinition, error) {
	return applyCRDs{}.read(ctx, s, subject)
}

// desiredGVK names a kind of the CRD at one of its versions.
func desiredGVK(definition *crds.Definition, version, kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: definition.Group(), Version: version, Kind: kind}
}

// staleVersions are the stored versions other than the storage version.
func staleVersions(live *apiextensionsv1.CustomResourceDefinition, storage string) []string {
	var out []string
	for _, stored := range live.Status.StoredVersions {
		if stored != storage && !slices.Contains(out, stored) {
			out = append(out, stored)
		}
	}
	return out
}
