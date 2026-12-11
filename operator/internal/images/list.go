// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package images is the list of every image the operator deploys, and the
// resolver controllers ask for one (design-image-list.md).
//
// This file holds the parsed form of the base file and of the sealed file
// (Appendix A of the design). It is not a CRD and carries no kubebuilder
// markers.
package images

import (
	"github.com/simplyblock/atlas/inventory"
)

// Name names one entry of the list. The constants are generated from the base
// file (names.go).
type Name string

// ClusterScoped names an entry of ScopeStorageCluster. Its constants are
// generated as Name's are, and only ResolveForCluster takes one. A constant
// converts to Name, which keys the SpecSource table and the records.
type ClusterScoped Name

// Rollout says whether a change to an entry's image may restart what runs it.
type Rollout string

const (
	// RolloutAuto rolls the workloads that run the entry when its image changes.
	RolloutAuto Rollout = "Auto"
	// RolloutUpgrade restarts nothing. The change waits for the upgrade
	// operation of design-release-upgrade.md §5.
	RolloutUpgrade Rollout = "Upgrade"
)

// Scope says whether one StorageCluster can run an entry's image apart from
// the others.
type Scope string

const (
	// ScopeInstallation is an entry run by workloads that serve every cluster.
	ScopeInstallation Scope = "Installation"
	// ScopeStorageCluster is an entry run by workloads of one StorageCluster,
	// which a per-cluster key can override.
	ScopeStorageCluster Scope = "StorageCluster"
)

// Channel is the catalog the operator was installed from, as SB_IMAGE_CHANNEL
// states it. Every value other than ChannelUpstream is declared in the file.
type Channel string

const (
	// ChannelUpstream is every installation from no certification program,
	// and the value of an unset SB_IMAGE_CHANNEL.
	ChannelUpstream Channel = "Upstream"
	// ChannelOpenShiftCertified is the certified OpenShift catalog.
	ChannelOpenShiftCertified Channel = "OpenShiftCertified"
)

// List is the base file, or the sealed file a release carries.
type List struct {
	// Version is the file format's version.
	Version int `json:"version"`

	// Release is the release tag the seal job wrote. Empty in the base file,
	// which is how the resolver tells the two apart.
	Release string `json:"release,omitempty"`

	// Channels declares every channel other than ChannelUpstream.
	Channels map[Channel]ChannelSpec `json:"channels,omitempty"`

	// Images maps every entry's name to the entry.
	Images map[Name]Entry `json:"images"`
}

// ChannelSpec is one certification program's channel.
type ChannelSpec struct {
	// Environment is the distribution the program certifies for. The
	// completeness check and the bundle's relatedImages read the channel on
	// this distribution only.
	Environment inventory.Distribution `json:"environment"`

	// Registries are the registries an installation on the channel pulls
	// every image from, and an installation on ChannelUpstream none from.
	Registries []string `json:"registries"`

	// Mirror is whether SB_IMAGE_MIRROR_REGISTRY rewrites the images resolved
	// under this channel. Nil is true. False leaves mirroring to the node, as
	// an ImageDigestMirrorSet does.
	Mirror *bool `json:"mirror,omitempty"`
}

// Entry is one component's image and its alternatives.
type Entry struct {
	// Image is the default image: repo:tag@digest, or repo:tag, which the seal
	// resolves. The tag may hold ${release} or ${version}.
	Image string `json:"image"`

	// Development is the image a development build deploys where the entry's
	// own image applies: an operator running the unsealed base file, whose
	// placeholders would otherwise name a tag the entry's repository never
	// pushes. It is on registry.simplyblock.ai, where every repository pushes
	// its branches, and names the main branch's image. A sealed file never
	// uses it.
	Development string `json:"development,omitempty"`

	// Alternatives replace Image where their matchers hold.
	Alternatives []Alternative `json:"alternatives,omitempty"`

	// Rollout defaults to RolloutAuto.
	Rollout Rollout `json:"rollout,omitempty"`

	// Mirror is whether SB_IMAGE_MIRROR_REGISTRY rewrites the image. Nil is
	// true.
	Mirror *bool `json:"mirror,omitempty"`

	// Environment, when set, deploys the entry only on that distribution.
	Environment inventory.Distribution `json:"environment,omitempty"`

	// Scope defaults to ScopeInstallation.
	Scope Scope `json:"scope,omitempty"`

	// Repositories names, per channel, the repository every release image of
	// the entry is pulled from on that channel, with its digest kept.
	Repositories map[Channel]string `json:"repositories,omitempty"`
}

// Alternative is an image that replaces an entry's default where every matcher
// it names holds. At least one matcher is set.
type Alternative struct {
	// Environment holds on that distribution.
	Environment inventory.Distribution `json:"environment,omitempty"`

	// Channel holds where the operator was installed from that channel.
	Channel Channel `json:"channel,omitempty"`

	// APIVersion holds where the cluster serves this group version.
	APIVersion string `json:"apiVersion,omitempty"`

	// Resources narrows APIVersion: the version holds only where the cluster
	// serves every resource named, by its plural, at that version. A group
	// can serve a version through one CRD left behind by an earlier release
	// while the resources a component needs are missing. Every alternative
	// naming the same apiVersion names the same resources.
	Resources []string `json:"resources,omitempty"`

	// Image is written as the entry's Image is. Empty when Reject is set.
	Image string `json:"image,omitempty"`

	// Reject, when true, keeps the component off the clusters where this
	// alternative wins. It excludes Image and Mirror.
	Reject bool `json:"reject,omitempty"`

	// Mirror overrides the entry's Mirror for this alternative. Nil inherits.
	Mirror *bool `json:"mirror,omitempty"`
}
