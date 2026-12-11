// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package served answers whether a cluster serves an API group, a group
// version, a resource, or a kind, from the discovery document or a RESTMapper.
//
// An answer of "not served" comes only from the API server saying so: a
// NotFound from discovery, a NoMatch from the mapper. Every other error is
// returned, so a caller never concludes from a server it could not reach.
//
// The functions of this file cache nothing. [Cache] caches the discovery
// questions, and the RESTMapper questions rely on the manager's mapper, which
// caches by itself.
package served

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

// ResourceLister is the one discovery call the group version and resource
// questions make. Every discovery.DiscoveryInterface satisfies it, and a test
// fake needs this method alone.
type ResourceLister interface {
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// Groups lists the API groups the server registers, by name.
func Groups(ctx context.Context, d discovery.ServerGroupsInterface) ([]string, error) {
	// The discovery calls take no context, so cancellation is checked before.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	list, err := d.ServerGroups()
	if err != nil {
		return nil, fmt.Errorf("discover API groups: %w", err)
	}
	names := make([]string, 0, len(list.Groups))
	for _, group := range list.Groups {
		names = append(names, group.Name)
	}
	return names, nil
}

// GroupServed reports whether the server registers the group.
func GroupServed(ctx context.Context, d discovery.ServerGroupsInterface, group string) (bool, error) {
	groups, err := Groups(ctx, d)
	if err != nil {
		return false, err
	}
	return slices.Contains(groups, group), nil
}

// GroupVersionServed reports whether the server serves the group version.
func GroupVersionServed(ctx context.Context, d ResourceLister, gv schema.GroupVersion) (bool, error) {
	_, served, err := resources(ctx, d, gv)
	return served, err
}

// ResourceServed reports whether the group version lists the resource. A
// group version that is served without the resource reports false.
func ResourceServed(ctx context.Context, d ResourceLister, gvr schema.GroupVersionResource) (bool, error) {
	list, served, err := resources(ctx, d, gvr.GroupVersion())
	if err != nil || !served {
		return false, err
	}
	return slices.ContainsFunc(list.APIResources, func(r metav1.APIResource) bool {
		return r.Name == gvr.Resource
	}), nil
}

// NewestVersion returns the first of versions, in the caller's order of
// preference, that the server serves for group, or the empty string when it
// serves none of them. It stops at the first error, because a version it
// cannot read may be newer than the next one the cluster serves.
func NewestVersion(ctx context.Context, d ResourceLister, group string, versions ...string) (string, error) {
	for _, version := range versions {
		served, err := GroupVersionServed(ctx, d, schema.GroupVersion{Group: group, Version: version})
		if err != nil {
			return "", err
		}
		if served {
			return version, nil
		}
	}
	return "", nil
}

// KindServed reports whether the mapper maps the kind at its version.
func KindServed(m meta.RESTMapper, gvk schema.GroupVersionKind) (bool, error) {
	_, err := m.RESTMapping(gvk.GroupKind(), gvk.Version)
	switch {
	case meta.IsNoMatchError(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("look up %s: %w", gvk, err)
	}
	return true, nil
}

// KindMapping returns the mapping of the kind at the first of versions the
// mapper serves, which carries the version and the scope, or nil when it
// serves none of them.
func KindMapping(m meta.RESTMapper, gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	mapping, err := m.RESTMapping(gk, versions...)
	switch {
	case meta.IsNoMatchError(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("look up %s: %w", gk, err)
	}
	return mapping, nil
}

// resources reads the group version's resource list. A NotFound is the
// server's answer that the group version is not served.
func resources(ctx context.Context, d ResourceLister, gv schema.GroupVersion) (*metav1.APIResourceList, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	list, err := d.ServerResourcesForGroupVersion(gv.String())
	switch {
	case apierrors.IsNotFound(err):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("discover the resources of %s: %w", gv, err)
	}
	return list, true, nil
}

// NewestVersionServing returns the first of versions, in the caller's order of
// preference, at which the server serves every one of names for group, or
// the empty string when there is none. A version serving only some of them,
// such as one CRD an earlier release left behind, is passed over, since the
// component asking needs them all. It reads one resource list per version and
// stops at the first error, as NewestVersion does. Without names it is
// NewestVersion.
func NewestVersionServing(
	ctx context.Context, d ResourceLister, group string, names []string, versions ...string,
) (string, error) {
	for _, version := range versions {
		list, served, err := resources(ctx, d, schema.GroupVersion{Group: group, Version: version})
		if err != nil {
			return "", err
		}
		if served && listsAll(list, names) {
			return version, nil
		}
	}
	return "", nil
}

// listsAll reports whether the resource list names every one of names.
func listsAll(list *metav1.APIResourceList, names []string) bool {
	for _, name := range names {
		if !slices.ContainsFunc(list.APIResources, func(r metav1.APIResource) bool { return r.Name == name }) {
			return false
		}
	}
	return true
}
