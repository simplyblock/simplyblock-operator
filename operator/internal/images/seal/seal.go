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
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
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

	// Remote configures every registry request: credentials and transport.
	Remote []remote.Option
}

// Result is what a seal produces.
type Result struct {
	// Sealed is the sealed file: the base file with every image written as
	// repo:tag@digest and release set, under a header saying so, and its
	// layout and comments otherwise kept line for line.
	Sealed []byte

	// Mirror is images.txt without the operator image: every image of every
	// entry and alternative, and each copy a channel's repository holds of an
	// image the channel resolves to on its environment, one repo@digest per
	// line, sorted, and unique. The released operator image is built after
	// the seal, from the sealed file, so the release workflow adds it.
	Mirror []string
}

// Seal resolves every image of base and checks it, and fails naming every
// image that does not pass: a tag the registry does not hold, a digest it does
// not hold, an image that is not a manifest list, or a manifest list missing
// one of Platforms.
func Seal(ctx context.Context, base []byte, opts Options) (Result, error) {
	if !images.IsReleaseTag(opts.Release) {
		return Result{}, fmt.Errorf("%q is not a release tag, such as v26.4.0", opts.Release)
	}
	if named, err := namesRelease(base); err != nil || named {
		if err != nil {
			return Result{}, err
		}
		return Result{}, errors.New("the file names a release already, so it is sealed or broken")
	}
	list, err := images.Parse(base)
	if err != nil {
		return Result{}, err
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
	if err := checkSealed(sealedList); err != nil {
		return Result{}, err
	}
	mirror, err := mirrorList(sealedList)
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

// namesRelease reports whether base has a top-level release key, whatever
// its value.
func namesRelease(base []byte) (bool, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(base, &doc); err != nil {
		return false, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return false, errors.New("the base file is not one mapping")
	}
	root := doc.Content[0]
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value == "release" {
			return true, nil
		}
	}
	return false, nil
}

// imageLine is a line whose value is an image: `image: <ref>`, as a key of a
// mapping or the first key of a list item, quoted or not, with an optional
// trailing comment.
var imageLine = regexp.MustCompile(`^(\s*(?:- )?image:\s*)(["']?)([^"'\s#]+)(["']?)(\s*(?:#.*)?)$`)

// rewrite writes base line for line, with every image replaced by its sealed
// form, the release recorded after version, and a header saying the file is
// sealed. Rewriting lines keeps the blank lines and comments a YAML encoder
// drops, since the release asset is read by people too.
func rewrite(base []byte, release string, sealed map[string]string) ([]byte, error) {
	out := []string{
		"# The sealed image list of " + release + ", written by simplyblock-seal-images",
		"# (design-image-list.md §5.2): every image is pinned by its digest. The",
		"# comments below are the base file's.",
		"#",
	}
	inserted := false
	for _, line := range strings.Split(string(base), "\n") {
		if m := imageLine.FindStringSubmatch(line); m != nil {
			if s, ok := sealed[m[3]]; ok {
				line = m[1] + m[2] + s + m[4] + m[5]
			}
		}
		out = append(out, line)
		if !inserted && strings.HasPrefix(line, "version:") {
			out = append(out, "release: "+release)
			inserted = true
		}
	}
	if !inserted {
		return nil, errors.New("the base file has no top-level version key to record the release after")
	}
	return []byte(strings.Join(out, "\n")), nil
}

// checkSealed fails on an image the rewrite left without a digest, which an
// image written in a form the line rewrite does not read would be.
func checkSealed(list *images.List) error {
	var errs []error
	for _, entry := range slices.Sorted(maps.Keys(list.Images)) {
		for _, image := range imagesOf(list.Images[entry]) {
			if ref, err := images.ParseReference(image); err != nil || ref.Digest == "" {
				errs = append(errs, fmt.Errorf("%s: the sealed file keeps %s unsealed", entry, image))
			}
		}
	}
	return errors.Join(errs...)
}

// mirrorList is images.txt for a sealed list: every image the list writes,
// and the copies the channels' repositories hold of what each channel
// resolves to on its environment.
func mirrorList(list *images.List) ([]string, error) {
	var out []string
	add := func(image string) error {
		ref, err := images.ParseReference(image)
		if err != nil {
			return err
		}
		out = append(out, images.Reference{Repository: ref.Repository, Digest: ref.Digest}.String())
		return nil
	}
	for _, entry := range slices.Sorted(maps.Keys(list.Images)) {
		for _, image := range imagesOf(list.Images[entry]) {
			if err := add(image); err != nil {
				return nil, fmt.Errorf("%s: %w", entry, err)
			}
		}
		for _, channel := range slices.Sorted(maps.Keys(list.Channels)) {
			resolved, err := list.ChannelImages(entry, list.Channels[channel].Environment, channel)
			if err != nil {
				return nil, err
			}
			for _, image := range resolved {
				if err := add(image.Image); err != nil {
					return nil, fmt.Errorf("%s: %w", entry, err)
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
