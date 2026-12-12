// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What an entry resolves to under a channel on one distribution, over every
// served state of the groups it names (design-image-list.md §5.4). The seal's
// images.txt and a bundle's relatedImages both list it, so a mirror holds
// every image a channel's installations can run and nothing else.

package images

import (
	"fmt"

	"github.com/simplyblock/atlas/inventory"
)

// ChannelImage is one image an entry resolves to under a channel.
type ChannelImage struct {
	// Image is the resolved image, moved to the channel's repository when
	// no channel alternative chose it.
	Image string

	// Tag is the tag of the image the match chose, which the move to the
	// channel's repository drops.
	Tag string
}

// ChannelImages lists the images name resolves to on env under channel, in
// every served state, without the rejected ones. An entry deployed on another
// distribution has none.
func (l *List) ChannelImages(name Name, env inventory.Distribution, channel Channel) ([]ChannelImage, error) {
	e, ok := l.Images[name]
	if !ok {
		return nil, fmt.Errorf("the image list has no entry %s", name)
	}
	if !e.DeployedOn(env) {
		return nil, nil
	}
	var out []ChannelImage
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
		out = append(out, ChannelImage{Image: l.channelImage(e, m, channel), Tag: chosen.Tag})
	}
	return out, nil
}
