// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package seal turns the base file into a release's sealed file
// (design-image-list.md §5.1–§5.3): every tag resolved to the digest of the
// manifest list the registry holds for it, every digest checked to exist and
// to cover the release's platforms, and the release tag recorded. It also
// writes images.txt, the mirror list of every image the release can run.
//
// It lives beside the list's parser because it reads and writes that format,
// and apart from it because only the seal command reaches a registry: the
// manager binary never imports it.
package seal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"go.yaml.in/yaml/v3"

	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// Platforms are the platforms every image of a release covers.
var Platforms = []v1.Platform{{OS: "linux", Architecture: "amd64"}, {OS: "linux", Architecture: "arm64"}}

// Options configure one seal.
type Options struct {
	// Release is the release tag, such as v26.4.0. ${release} becomes it and
	// ${version} its version form (images.VersionOf).
	Release string

	// OperatorImage is the released operator image, which images.txt lists
	// beside the list's images. A tag without a digest is resolved. Empty
	// leaves it out.
	OperatorImage string

	// Remote configures every registry request: credentials and transport.
	Remote []remote.Option
}

// Result is what a seal produces.
type Result struct {
	// Sealed is the sealed file: the base file with every image written as
	// repo:tag@digest and release set, its comments kept.
	Sealed []byte

	// Mirror is images.txt: every image of every entry and alternative, each
	// copy a channel's repository holds, and the operator image, one
	// repo@digest per line, sorted, and unique.
	Mirror []string
}

// Seal resolves every image of base and checks it, and fails naming every
// image that does not pass: a tag the registry does not hold, a digest it does
// not hold, an image that is not a manifest list, or a manifest list missing
// one of Platforms.
func Seal(ctx context.Context, base []byte, opts Options) (Result, error) {
	if opts.Release == "" {
		return Result{}, errors.New("no release tag to seal for")
	}
	list, err := images.Parse(base)
	if err != nil {
		return Result{}, err
	}
	if list.Release != "" {
		return Result{}, fmt.Errorf("the file is sealed already, for %s", list.Release)
	}
	r := &resolver{ctx: ctx, opts: append([]remote.Option{remote.WithContext(ctx)}, opts.Remote...),
		release: opts.Release, version: images.VersionOf(opts.Release), sealed: map[string]string{}}

	var errs []error
	for _, entryName := range slices.Sorted(maps.Keys(list.Images)) {
		entry := list.Images[entryName]
		for _, written := range imagesOf(entry) {
			if err := r.seal(written); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", entryName, err))
			}
		}
	}
	var operator string
	if opts.OperatorImage != "" {
		sealed, err := r.resolve(opts.OperatorImage)
		if err != nil {
			errs = append(errs, fmt.Errorf("the operator image: %w", err))
		}
		operator = sealed
	}
	if len(errs) > 0 {
		return Result{}, errors.Join(errs...)
	}

	sealed, err := rewrite(base, opts.Release, r.sealed)
	if err != nil {
		return Result{}, err
	}
	sealedList, err := images.Parse(sealed)
	if err != nil {
		return Result{}, fmt.Errorf("the sealed file does not parse: %w", err)
	}
	mirror, err := mirrorList(sealedList, operator)
	if err != nil {
		return Result{}, err
	}
	return Result{Sealed: sealed, Mirror: mirror}, nil
}

// imagesOf lists every image an entry writes, its default first.
func imagesOf(e images.Entry) []string {
	out := []string{e.Image}
	for _, a := range e.Alternatives {
		if a.Image != "" {
			out = append(out, a.Image)
		}
	}
	return out
}

// resolver resolves images against their registries, each once.
type resolver struct {
	ctx              context.Context
	opts             []remote.Option
	release, version string
	// sealed maps an image as the base file writes it to its sealed form.
	sealed map[string]string
}

// seal records the sealed form of an image the base file writes.
func (r *resolver) seal(written string) error {
	if _, done := r.sealed[written]; done {
		return nil
	}
	sealed, err := r.resolve(images.Substitute(written, r.release, r.version))
	if err != nil {
		return err
	}
	r.sealed[written] = sealed
	return nil
}

// resolve returns image as repo:tag@digest, after checking that the registry
// holds it as a manifest list covering every platform.
func (r *resolver) resolve(image string) (string, error) {
	if strings.Contains(image, "${") {
		return "", fmt.Errorf("image %s keeps a placeholder", image)
	}
	ref, err := images.ParseReference(image)
	if err != nil {
		return "", err
	}
	var target name.Reference
	if ref.Digest != "" {
		target, err = name.NewDigest(ref.Repository + "@" + ref.Digest)
	} else {
		target, err = name.NewTag(ref.Repository + ":" + ref.Tag)
	}
	if err != nil {
		return "", fmt.Errorf("image %s: %w", image, err)
	}
	desc, err := remote.Get(target, r.opts...)
	if err != nil {
		return "", fmt.Errorf("image %s does not resolve: %w", image, err)
	}
	if err := checkPlatforms(desc); err != nil {
		return "", fmt.Errorf("image %s: %w", image, err)
	}
	if ref.Digest != "" && ref.Digest != desc.Digest.String() {
		return "", fmt.Errorf("image %s: the registry answers with digest %s", image, desc.Digest)
	}
	ref.Digest = desc.Digest.String()
	return ref.String(), nil
}

// checkPlatforms fails unless desc is a manifest list covering Platforms.
func checkPlatforms(desc *remote.Descriptor) error {
	if !desc.MediaType.IsIndex() {
		return fmt.Errorf("%s is a %s, not a manifest list", desc.Digest, desc.MediaType)
	}
	index, err := desc.ImageIndex()
	if err != nil {
		return err
	}
	manifest, err := index.IndexManifest()
	if err != nil {
		return err
	}
	var missing []string
	for _, want := range Platforms {
		if !slices.ContainsFunc(manifest.Manifests, func(d v1.Descriptor) bool {
			return d.Platform != nil && d.Platform.OS == want.OS && d.Platform.Architecture == want.Architecture
		}) {
			missing = append(missing, want.OS+"/"+want.Architecture)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the manifest list %s covers no %s", desc.Digest, strings.Join(missing, ", "))
	}
	return nil
}

// rewrite writes base with every image replaced by its sealed form and the
// release recorded after version, keeping the comments.
func rewrite(base []byte, release string, sealed map[string]string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(base, &doc); err != nil {
		return nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("the base file is not one mapping")
	}
	root := doc.Content[0]
	at := 0
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value == "version" {
			at = i + 2
		}
	}
	root.Content = slices.Insert(root.Content, at,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "release"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: release})
	replaceImages(root, sealed)

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// replaceImages replaces the value of every image key below n.
func replaceImages(n *yaml.Node, sealed map[string]string) {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			if key.Value == "image" && value.Kind == yaml.ScalarNode {
				if s, ok := sealed[value.Value]; ok {
					value.Value = s
				}
			}
		}
	}
	for _, c := range n.Content {
		replaceImages(c, sealed)
	}
}

// mirrorList is images.txt for a sealed list and the sealed operator image.
func mirrorList(list *images.List, operator string) ([]string, error) {
	var out []string
	add := func(ref images.Reference) {
		out = append(out, images.Reference{Repository: ref.Repository, Digest: ref.Digest}.String())
	}
	for _, entryName := range slices.Sorted(maps.Keys(list.Images)) {
		entry := list.Images[entryName]
		chosenByChannel := map[string]bool{}
		for _, a := range entry.Alternatives {
			if a.Channel != "" && a.Image != "" {
				chosenByChannel[a.Image] = true
			}
		}
		for _, image := range imagesOf(entry) {
			ref, err := images.ParseReference(image)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", entryName, err)
			}
			add(ref)
			if chosenByChannel[image] {
				continue
			}
			// The resolver moves an image no channel alternative chose to
			// the channel's repository, keeping its digest.
			for _, repository := range entry.Repositories {
				add(ref.MoveTo(repository))
			}
		}
	}
	if operator != "" {
		ref, err := images.ParseReference(operator)
		if err != nil {
			return nil, err
		}
		add(ref)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
