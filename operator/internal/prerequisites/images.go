// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The add-on images. Every one is pinned by digest in the embedded manifests
// and is the default of an entry of the image list (images.yaml), which
// resolves it for the cluster: moved to the mirror registry where one is
// configured, replaced by an override, or rejected where the platform runs the
// component itself.

package prerequisites

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// InstallOptions adjusts what Install applies.
type InstallOptions struct {
	// Images is what every image the manifests name resolves to on this
	// cluster, from ResolveImages. A reference it does not hold is installed
	// as the manifest names it.
	Images ImageTable

	// Namespace is where a namespaced add-on is installed instead of its
	// upstream namespace. Empty keeps the upstream one.
	Namespace string

	// Tolerations are added to the pods of every Deployment and Job an add-on
	// runs, so it schedules where the control plane does on a cluster whose
	// nodes are all tainted. They are not part of the digest: changing them
	// later does not reinstall an add-on.
	Tolerations []corev1.Toleration

	// AWSRoleARN annotates the ServiceAccount of an add-on that calls AWS
	// APIs, the EBS CSI driver's controller, so it authenticates through that
	// IAM role on Amazon EKS. Empty leaves it to the node's instance role.
	AWSRoleARN string
}

// pinnedImage finds an image in a manifest: a container's image, and the
// images an add-on's flags name (cert-manager's ACME solver and the
// prometheus-operator's config reloader).
var pinnedImage = regexp.MustCompile(`(?:image: "?|-image=|-config-reloader=)([^"\s]+@sha256:[0-9a-f]{64})`)

// Images lists every image the embedded manifests use, sorted and unique.
func Images() []string {
	var out []string
	for _, p := range All() {
		raw, err := readManifest(p.file)
		if err != nil {
			panic(err) // the embedded set is fixed at build time
		}
		for _, m := range pinnedImage.FindAllStringSubmatch(string(raw), -1) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ImageTable is what the manifests' images resolve to on one cluster.
type ImageTable struct {
	// Images maps a manifest's reference to the image to install.
	Images map[string]string
	// Rejected holds the references whose entry the list rejects here.
	Rejected map[string]bool
}

// ResolveImages resolves every image the manifests name through the entry of
// the image list whose default it is. A manifest image no entry holds is an
// error, since the list is what a disconnected installation mirrors from.
func ResolveImages(ctx context.Context, r *images.Resolver) (ImageTable, error) {
	if r == nil {
		return ImageTable{}, errors.New("no image resolver is configured")
	}
	byImage := map[string]images.Name{}
	for name, entry := range r.List().Images {
		byImage[entry.Image] = name
	}
	table := ImageTable{Images: map[string]string{}, Rejected: map[string]bool{}}
	for _, ref := range Images() {
		name, ok := byImage[ref]
		if !ok {
			return ImageTable{}, fmt.Errorf("the image list has no entry for %s, which a prerequisite manifest names", ref)
		}
		res, err := r.Resolve(ctx, name)
		switch {
		case errors.Is(err, images.ErrRejected):
			table.Rejected[ref] = true
		case err != nil:
			return ImageTable{}, err
		default:
			table.Images[ref] = res.Image
		}
	}
	return table, nil
}

// Rejected reports whether the list rejects an image p installs on this
// cluster, which keeps p off it.
func (p Prerequisite) Rejected(table ImageTable) bool {
	raw, err := readManifest(p.file)
	if err != nil {
		panic(err) // the embedded set is fixed at build time
	}
	for _, m := range pinnedImage.FindAllStringSubmatch(string(raw), -1) {
		if table.Rejected[m[1]] {
			return true
		}
	}
	return false
}

// rewriteImages replaces every image reference in every string of obj with
// its resolution, which covers container images, flags, and images embedded
// in ConfigMap data.
func rewriteImages(obj *unstructured.Unstructured, table ImageTable) {
	replacer := make([]string, 0, 2*len(table.Images))
	for _, ref := range slices.Sorted(maps.Keys(table.Images)) {
		if resolved := table.Images[ref]; resolved != ref {
			replacer = append(replacer, ref, resolved)
		}
	}
	if len(replacer) == 0 {
		return
	}
	r := strings.NewReplacer(replacer...)
	obj.Object = rewriteValue(obj.Object, r).(map[string]any)
}

func rewriteValue(v any, r *strings.Replacer) any {
	switch t := v.(type) {
	case string:
		return r.Replace(t)
	case map[string]any:
		for k, e := range t {
			t[k] = rewriteValue(e, r)
		}
		return t
	case []any:
		for i, e := range t {
			t[i] = rewriteValue(e, r)
		}
		return t
	default:
		return v
	}
}
