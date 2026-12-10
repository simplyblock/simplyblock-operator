// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The forms a sealed file is published in (design-image-list.md §5.4) that are
// computed from the list: the CSV's relatedImages, and the image an entry
// resolves to under a channel, which the bundle and the chart write.

package images

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/simplyblock/atlas/inventory"
)

// RelatedImage is one entry of a CSV's spec.relatedImages.
type RelatedImage struct {
	Name  string `json:"name"`
	Image string `json:"image"`
}

// RelatedImages lists every image that can resolve on env under channel, in
// every served state of the groups the entries name: what a disconnected
// cluster mirroring a bundle for that channel needs, and nothing it never
// runs. An entry deployed on another distribution is left out, and so is an
// image every match on env rejects.
//
// Each image is repo@digest, since tools built on containers/image have
// refused a reference with both a tag and a digest. The name carries the
// entry and the tag, as <entry>-<tag>. A list without digests is refused: the
// relatedImages of a bundle come from the sealed file.
func (l *List) RelatedImages(env inventory.Distribution, channel Channel) ([]RelatedImage, error) {
	seen := map[RelatedImage]bool{}
	for _, name := range slices.Sorted(maps.Keys(l.Images)) {
		images, err := l.channelImages(name, env, channel)
		if err != nil {
			return nil, err
		}
		for _, image := range images {
			ref, err := ParseReference(image.resolved)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			if ref.Digest == "" {
				return nil, fmt.Errorf("%s: %s names no digest, and a bundle lists sealed images only", name, image.resolved)
			}
			seen[RelatedImage{
				Name:  string(name) + "-" + image.tag,
				Image: Reference{Repository: ref.Repository, Digest: ref.Digest}.String(),
			}] = true
		}
	}
	out := slices.Collect(maps.Keys(seen))
	slices.SortFunc(out, func(a, b RelatedImage) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Image, b.Image))
	})
	return out, nil
}

// channelImage is one image an entry resolves to under a channel, with the
// tag of the image the match chose, which a move to the channel's repository
// drops.
type channelImage struct {
	resolved string
	tag      string
}

// channelImages lists the images name resolves to on env under channel, over
// every served state, without the rejected ones.
func (l *List) channelImages(name Name, env inventory.Distribution, channel Channel) ([]channelImage, error) {
	e := l.Images[name]
	if !e.DeployedOn(env) {
		return nil, nil
	}
	var out []channelImage
	for _, c := range l.Combinations(name) {
		if c.Environment.Distribution != env || c.Environment.Channel != channel {
			continue
		}
		m, err := e.match(c.Environment, c.Newest)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if m.Rejected {
			continue
		}
		chosen, err := ParseReference(m.Image)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, channelImage{resolved: l.channelImage(e, m, channel), tag: chosen.Tag})
	}
	return out, nil
}

// DefaultImage is the image name resolves to on env under channel where none
// of the API versions its alternatives name is served: the image the chart
// and the CSV's samples write for a component they deploy themselves.
func (l *List) DefaultImage(name Name, env inventory.Distribution, channel Channel) (string, error) {
	e, ok := l.Images[name]
	if !ok {
		return "", fmt.Errorf("the image list has no entry %s", name)
	}
	if !e.DeployedOn(env) {
		return "", fmt.Errorf("%s is not deployed on %s", name, env)
	}
	m, err := e.match(Environment{Distribution: env, Channel: channel}, map[string]string{})
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if m.Rejected {
		return "", errors.New(string(name) + " is rejected on " + string(env))
	}
	return l.channelImage(e, m, channel), nil
}
