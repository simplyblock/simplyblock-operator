// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// All and Inspect (design-image-list.md §6.6): every image in use on the
// cluster, computed by the same resolution controllers deploy with, and the
// same with a query of objects and overrides layered over the live sources.
// Neither writes anything.

package images

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Resolutions is what All returns: every image in use on the cluster.
type Resolutions struct {
	// Release is the release the sealed list names, empty for the base file.
	Release string `json:"release,omitempty"`

	// Images is the installation's resolution of every entry deployed here.
	Images map[Name]Resolution `json:"images"`

	// Objects lists, per object as `<Kind>/<namespace>/<name>`, the entries
	// its spec sets an image for.
	Objects map[string]map[Name]Resolution `json:"objects,omitempty"`

	// Clusters lists, per StorageCluster as `<namespace>/<name>`, the entries
	// its keys resolve differently from the installation.
	Clusters map[string]map[Name]Resolution `json:"clusters,omitempty"`

	// Ignored describes every override that was ignored, and why.
	Ignored []string `json:"ignored,omitempty"`
}

// Query layers objects and overrides that are not live over the live sources,
// for Inspect, and selects what Inspect returns.
type Query struct {
	// Objects replace the live object of the same kind, namespace, and name,
	// or add one that does not exist. Each is of a kind the SpecSource table
	// declares.
	Objects []client.Object

	// Overrides replace the entries they name in overrides.yaml, below a
	// cluster's keys.
	Overrides map[Name]string

	// Object, when set, limits the result to the images that object's spec
	// sets, as `<Kind>/<namespace>/<name>`.
	Object string
}

// All resolves every entry deployed on this cluster's environment and every
// image an object's spec sets. It is Inspect with an empty query.
func (r *Resolver) All(ctx context.Context, c client.Reader) (Resolutions, error) {
	return r.Inspect(ctx, c, Query{})
}

// Inspect resolves every entry as All does, with the query's objects and
// overrides layered over the live ones. It writes nothing and changes no
// state, so it answers what a change would deploy before the change is made.
func (r *Resolver) Inspect(ctx context.Context, c client.Reader, q Query) (Resolutions, error) {
	out := Resolutions{
		Release: r.list.Release,
		Images:  map[Name]Resolution{},
		Objects: map[string]map[Name]Resolution{},
	}
	extra, ignored := r.queryOverrides(q.Overrides)
	out.Ignored = append(out.Ignored, ignored...)
	for _, issue := range r.OverrideIssues(ctx) {
		if !issue.Applied() {
			out.Ignored = append(out.Ignored, issue.String())
		}
	}

	objects, err := r.objects(ctx, c, q.Objects)
	if err != nil {
		return Resolutions{}, err
	}

	installation, err := r.installation(ctx, extra, controlPlaneOf(objects))
	if err != nil {
		return Resolutions{}, err
	}
	for _, name := range slices.Sorted(mapKeys(extra)) {
		res, deployed := installation[name]
		switch {
		case !deployed:
			out.Ignored = append(out.Ignored, fmt.Sprintf(
				"the override of %s names an entry not deployed on %s", name, r.env.Distribution))
		case res.Rejected:
			out.Ignored = append(out.Ignored, fmt.Sprintf(
				"the override of %s names an entry the list rejects on this cluster", name))
		}
	}
	slices.Sort(out.Ignored)
	out.Images = installation

	clusters, err := r.clusterResolutions(ctx, extra, objects, installation, controlPlaneOf(objects))
	if err != nil {
		return Resolutions{}, err
	}
	out.Clusters = clusters

	for _, key := range slices.Sorted(mapKeys(objects)) {
		obj := objects[key]
		source, _ := SpecSourceOf(obj)
		set := source.Images(obj)
		if len(set) == 0 {
			continue
		}
		recorded := map[Name]Resolution{}
		for _, name := range slices.Sorted(mapKeys(set)) {
			if _, ok := r.list.Images[name]; !ok {
				continue
			}
			res, err := r.record(ctx, name, extra, For(obj))
			if err != nil {
				return Resolutions{}, err
			}
			recorded[name] = res
		}
		out.Objects[key] = recorded
	}

	if q.Object != "" {
		out.Images = map[Name]Resolution{}
		out.Clusters = nil
		only := out.Objects[q.Object]
		out.Objects = map[string]map[Name]Resolution{}
		if only != nil {
			out.Objects[q.Object] = only
		}
	}
	return out, nil
}

// Defaults resolves every entry deployed on the cluster's distribution with
// no override and no object: what the release itself deploys here, as
// defaults.yaml records it (§8.1).
func (r *Resolver) Defaults(ctx context.Context) (map[Name]Resolution, error) {
	out := map[Name]Resolution{}
	for _, name := range slices.Sorted(mapKeys(r.list.Images)) {
		if !r.list.Images[name].DeployedOn(r.env.Distribution) {
			continue
		}
		res, err := r.record(ctx, name, nil, func(o *resolveOptions) { o.releaseOnly = true })
		if err != nil {
			return nil, err
		}
		out[name] = res
	}
	return out, nil
}

// installation is the installation's resolution of every entry deployed on
// the cluster's distribution, with extra overrides above its own. Where a
// control plane is given, node-agent is resolved with it as its default, as
// the node controller resolves it.
func (r *Resolver) installation(
	ctx context.Context, extra map[Name]Reference, controlPlane client.Object,
) (map[Name]Resolution, error) {
	out := map[Name]Resolution{}
	for _, name := range slices.Sorted(mapKeys(r.list.Images)) {
		if !r.list.Images[name].DeployedOn(r.env.Distribution) {
			continue
		}
		var opts []Option
		if TakesControlPlaneImage(name) && controlPlane != nil {
			opts = append(opts, DefaultFrom(controlPlane))
		}
		res, err := r.record(ctx, name, extra, opts...)
		if err != nil {
			return nil, err
		}
		out[name] = res
	}
	return out, nil
}

// record is the resolution of name as resolved.yaml records it: a rejection
// as a Resolution with Rejected set rather than an error.
func (r *Resolver) record(ctx context.Context, name Name, extra map[Name]Reference, opts ...Option) (Resolution, error) {
	res, err := r.resolve(ctx, name, extra, opts...)
	if !errors.Is(err, ErrRejected) {
		return res, err
	}
	m, merr := r.list.Images[name].Match(ctx, r.env, r.newest, r.served)
	if merr != nil {
		return Resolution{}, merr
	}
	return Resolution{Rejected: true, From: SourceAlternative, Match: m.Alternative.Matchers()}, nil
}

// queryOverrides parses a query's overrides, and describes the ones ignored.
func (r *Resolver) queryOverrides(overrides map[Name]string) (map[Name]Reference, []string) {
	extra := map[Name]Reference{}
	var ignored []string
	for _, name := range slices.Sorted(mapKeys(overrides)) {
		if _, ok := r.list.Images[name]; !ok {
			ignored = append(ignored, fmt.Sprintf("the override of %s names no entry of the image list", name))
			continue
		}
		ref, err := ParseReference(overrides[name])
		if err != nil {
			ignored = append(ignored, fmt.Sprintf("the override of %s: %v", name, err))
			continue
		}
		extra[name] = ref
	}
	return extra, ignored
}

// objects lists every live object of a kind the SpecSource table declares,
// with the query's objects layered over them, by `<Kind>/<namespace>/<name>`.
func (r *Resolver) objects(ctx context.Context, c client.Reader, layered []client.Object) (map[string]client.Object, error) {
	out := map[string]client.Object{}
	for gk, source := range specSources {
		list := source.NewList()
		if err := c.List(ctx, list); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("list %s: %w", gk.Kind, err)
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			obj, ok := item.(client.Object)
			if !ok {
				continue
			}
			out[objectKey(gk.Kind, obj)] = obj
		}
	}
	for _, obj := range layered {
		if obj.GetNamespace() == "" {
			return nil, fmt.Errorf("query object %s names no namespace", obj.GetName())
		}
		gk, ok := groupKind(obj)
		if _, declared := specSources[gk]; !ok || !declared {
			return nil, fmt.Errorf("%T declares no image fields, so it cannot be a query object", obj)
		}
		out[objectKey(gk.Kind, obj)] = obj
	}
	return out, nil
}

// clusterResolutions resolves every entry of scope StorageCluster for every
// StorageCluster among objects, from its keys, and keeps, per cluster, the
// entries whose image differs from the installation's. A cluster's own spec
// image is recorded under objects.
func (r *Resolver) clusterResolutions(
	ctx context.Context, extra map[Name]Reference, objects map[string]client.Object,
	installation map[Name]Resolution, controlPlane client.Object,
) (map[string]map[Name]Resolution, error) {
	out := map[string]map[Name]Resolution{}
	for _, key := range slices.Sorted(mapKeys(objects)) {
		if !strings.HasPrefix(key, "StorageCluster/") {
			continue
		}
		cluster := client.ObjectKeyFromObject(objects[key])
		differs := map[Name]Resolution{}
		for _, name := range slices.Sorted(mapKeys(r.list.Images)) {
			e := r.list.Images[name]
			if e.Scope != ScopeStorageCluster || !e.DeployedOn(r.env.Distribution) {
				continue
			}
			// The cluster's keys alone: a spec image is under objects. The
			// node agent takes the control plane's image below the keys, as
			// the node controller resolves it.
			opts := []Option{inCluster(cluster)}
			if TakesControlPlaneImage(name) && controlPlane != nil {
				opts = append(opts, DefaultFrom(controlPlane))
			}
			res, err := r.resolve(ctx, name, extra, opts...)
			if errors.Is(err, ErrRejected) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if res.Image != installation[name].Image {
				differs[name] = res
			}
		}
		if len(differs) > 0 {
			out[cluster.String()] = differs
		}
	}
	return out, nil
}

// controlPlaneOf is the one ControlPlane among objects, the installation's
// singleton, or nil where there is none or several.
func controlPlaneOf(objects map[string]client.Object) client.Object {
	var found client.Object
	for key, obj := range objects {
		if !strings.HasPrefix(key, "ControlPlane/") {
			continue
		}
		if found != nil {
			return nil
		}
		found = obj
	}
	return found
}

// objectKey names an object as resolved.yaml keys it.
func objectKey(kind string, obj client.Object) string {
	return kind + "/" + obj.GetNamespace() + "/" + obj.GetName()
}
