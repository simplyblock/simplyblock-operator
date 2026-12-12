// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Spec images (design-image-list.md §6.4): For names an object whose spec may
// set an entry's image, read through the kind's SpecSource, which
// zz_generated.spec.go declares from the +simplyblock:image markers. DefaultFrom
// names the control plane whose image is node-agent's default.

package images

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// SpecSource declares the image fields of one kind.
type SpecSource struct {
	// NewList returns an empty list of the kind, for ImageListReconciler.
	NewList func() client.ObjectList
	// Images returns the images the object's spec sets, by entry. An entry
	// the spec leaves empty is absent.
	Images func(obj client.Object) map[Name]string
}

// set records image for every name, when the spec sets one.
func set(out map[Name]string, image string, names ...Name) {
	if image == "" {
		return
	}
	for _, n := range names {
		out[n] = image
	}
}

type resolveOptions struct {
	objects      []client.Object
	controlPlane client.Object
	// cluster is the StorageCluster ResolveForCluster resolves for.
	cluster *client.ObjectKey
	// releaseOnly leaves out every override, for defaults.yaml.
	releaseOnly bool
}

// For names an object being reconciled. An image its spec sets for the entry
// wins over every other source. Several For options apply in order, and the
// first object whose spec sets the entry wins.
func For(obj client.Object) Option {
	return func(o *resolveOptions) { o.objects = append(o.objects, obj) }
}

// DefaultFrom names the ControlPlane whose image replaces the list's default
// for node-agent, below every field, key, and override.
func DefaultFrom(cp client.Object) Option {
	return func(o *resolveOptions) { o.controlPlane = cp }
}

// SpecSourceOf returns the SpecSource of obj's kind.
func SpecSourceOf(obj client.Object) (SpecSource, bool) {
	gk, ok := groupKind(obj)
	if !ok {
		return SpecSource{}, false
	}
	s, ok := specSources[gk]
	return s, ok
}

// SpecSources returns the table, by kind. A caller must not modify it.
func SpecSources() map[schema.GroupKind]SpecSource { return specSources }

// v1alpha2Scheme maps the Go types of the kinds the table holds to their kinds.
var v1alpha2Scheme = func() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(v1alpha2.AddToScheme(s))
	return s
}()

// groupKind is the kind of a typed API object, from the Go type rather than
// TypeMeta, which a typed object read from the cache leaves empty.
func groupKind(obj client.Object) (schema.GroupKind, bool) {
	kinds, _, err := v1alpha2Scheme.ObjectKinds(obj)
	if err != nil || len(kinds) == 0 {
		return schema.GroupKind{}, false
	}
	return kinds[0].GroupKind(), true
}

// specImage is the image the first of objects sets for the entry, and false
// when none does. An object of a kind the table does not declare is an error.
func specImage(objects []client.Object, name Name) (string, bool, error) {
	for _, obj := range objects {
		source, ok := SpecSourceOf(obj)
		if !ok {
			return "", false, fmt.Errorf("%T declares no image fields: For names an object of a kind the SpecSource table does not hold", obj)
		}
		if image, ok := source.Images(obj)[name]; ok {
			return image, true, nil
		}
	}
	return "", false, nil
}

// controlPlaneImage is the image a ControlPlane names for its storage node
// agents: the local control plane's image, or the managed one's
// storageNodeImage.
func controlPlaneImage(obj client.Object) (string, error) {
	cp, ok := obj.(*v1alpha2.ControlPlane)
	if !ok {
		return "", fmt.Errorf("DefaultFrom names %T, which is not a ControlPlane", obj)
	}
	switch {
	case cp.Spec.Source.Local != nil:
		// The image the control plane runs, which an upgrade moves, rather than
		// its spec, which may name none.
		if cp.Status.Image != "" {
			return cp.Status.Image, nil
		}
		return string(cp.Spec.Source.Local.Image), nil
	case cp.Spec.Source.Managed != nil:
		return string(cp.Spec.Source.Managed.StorageNodeImage), nil
	}
	return "", nil
}

// ResolveForCluster is Resolve for an entry of scope StorageCluster, on the
// named StorageCluster. Its per-cluster keys apply between the spec images and
// overrides.yaml: the installation's key, then a deployment document's (§8.7).
func (r *Resolver) ResolveForCluster(
	ctx context.Context, cluster client.ObjectKey, name ClusterScoped, opts ...Option,
) (Resolution, error) {
	return r.Resolve(ctx, Name(name), append(opts, inCluster(cluster))...)
}

// inCluster resolves for one StorageCluster, applying its keys.
func inCluster(cluster client.ObjectKey) Option {
	return func(o *resolveOptions) { o.cluster = &cluster }
}

// TakesControlPlaneImage reports whether the entry defaults to the
// ControlPlane's image through DefaultFrom: the node agent and the SPDK proxy,
// which run the control plane's own image beside every storage node.
func TakesControlPlaneImage(name Name) bool {
	return name == Name(NodeAgent) || name == Name(SPDKProxy)
}
