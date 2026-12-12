// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The resolver every controller asks for an image (design-image-list.md §6.1,
// §6.2): it reads the list once, matches an entry against the cluster,
// applies the sources above the release's image, moves a release image to the
// channel's repository, and rewrites it to the mirror registry.

package images

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/inventory"
)

// ErrRejected is returned by Resolve when the matching alternative rejects the
// entry on this cluster: the component is not deployed.
var ErrRejected = errors.New("the image list rejects this component on this cluster")

// DefaultListPath is where the operator image carries the list.
const DefaultListPath = "/etc/simplyblock/images.yaml"

// Source says where a resolved image came from.
type Source string

const (
	// SourceSpec is an image the spec of the reconciled object sets (§6.4).
	SourceSpec Source = "Spec"
	// SourceClusterOverride is the StorageCluster's own overrides key (§8.7).
	SourceClusterOverride Source = "ClusterOverride"
	// SourceOverride is overrides.yaml, and before Phase 3 an image
	// environment variable.
	SourceOverride Source = "Override"
	// SourceControlPlane is the control plane's image, which DefaultFrom makes
	// the default of node-agent (§6.4).
	SourceControlPlane Source = "ControlPlane"
	// SourceAlternative is the winning alternative, named in Match.
	SourceAlternative Source = "Alternative"
	// SourceDefault is the entry's image.
	SourceDefault Source = "Default"
	// SourceDevelopment is the entry's development reference, which an
	// operator running the unsealed base file takes in place of its image.
	SourceDevelopment Source = "Development"
)

// Resolution is one entry's resolved image, as Resolve returns it and as
// resolved.yaml records it.
type Resolution struct {
	// Image is the reference to put in a pod spec, rewritten to the mirror.
	// Empty when Rejected is set.
	Image string `json:"image,omitempty"`

	// Unmirrored is Image before the mirror rewrite.
	Unmirrored string `json:"unmirrored,omitempty"`

	// Digest is the manifest list's digest. Empty for an image named by tag
	// alone, in the base file or in an override.
	Digest string `json:"digest,omitempty"`

	// From says where Image came from.
	From Source `json:"from"`

	// Match names the winning alternative's matchers when From is
	// SourceAlternative, such as environment=OpenShift.
	Match string `json:"match,omitempty"`

	// Rollout is the entry's rollout policy.
	Rollout Rollout `json:"rollout,omitempty"`

	// Rejected is set in defaults.yaml and resolved.yaml only. Resolve returns
	// ErrRejected.
	Rejected bool `json:"rejected,omitempty"`

	// Pending is set in resolved.yaml only, by ImageListReconciler (§8.5).
	Pending bool `json:"pending,omitempty"`
}

// String returns Image.
func (r Resolution) String() string { return r.Image }

// SameImage reports whether two resolutions name one image: by digest where
// both carry one, by reference otherwise.
func (r Resolution) SameImage(other Resolution) bool {
	if r.Digest != "" && other.Digest != "" {
		return r.Digest == other.Digest
	}
	return r.Image == other.Image
}

// SamePullReference reports whether a pod template that runs r needs no change
// to run other: the repository, with its registry, and the digest are equal,
// and a tag beside a digest is ignored. Without a digest the references are
// compared whole (§6.2).
func (r Resolution) SamePullReference(other Resolution) bool {
	a, errA := ParseReference(r.Image)
	b, errB := ParseReference(other.Image)
	if errA != nil || errB != nil || a.Digest == "" || b.Digest == "" {
		return r.Image == other.Image
	}
	return a.Repository == b.Repository && a.Digest == b.Digest
}

// Option adjusts one resolution: For and DefaultFrom.
type Option func(*resolveOptions)

// Config is what NewResolver builds a resolver from. Everything in it is fixed
// for the life of the process.
type Config struct {
	// ListPath is the list to read, SB_IMAGE_LIST. Empty is DefaultListPath.
	ListPath string

	// Distribution is the distribution atlas-lib concluded at startup.
	Distribution inventory.Distribution

	// Channel is SB_IMAGE_CHANNEL as it is set. Empty is ChannelUpstream.
	Channel string

	// MirrorRegistry is SB_IMAGE_MIRROR_REGISTRY. Empty rewrites nothing.
	MirrorRegistry string

	// OperatorImage is SB_OPERATOR_IMAGE. Where the list is the base file, an
	// image naming ${release} is taken from the operator image's registry and
	// at its tag, as a development build pushes them together.
	OperatorImage string

	// Newest answers the newest served version of an API group, the shared
	// served.Cache's NewestVersion.
	Newest NewestFunc

	// Served answers whether a resource is served at a group version, the
	// shared served.Cache's ResourceServed. A list whose alternatives name
	// resources needs it.
	Served ServedFunc

	// EnvOverrides are the images the environment variables of design §10 set
	// before Phase 3, by entry. An empty value sets nothing.
	EnvOverrides map[Name]string

	// Overrides reads the two image ConfigMaps.
	Overrides OverrideReader
}

// Resolver resolves an entry of the list to the image a controller deploys. It
// is safe for concurrent use.
type Resolver struct {
	list          *List
	env           Environment
	mirror        string
	mirrorIgnored bool
	operatorImage string
	newest        NewestFunc
	served        ServedFunc
	ignored       []string

	// envOverrides are the environment variables' images, which apply while
	// simplyblock-image-overrides does not exist, and envSet the override set
	// they make without an OverrideReader.
	envOverrides map[Name]Reference
	envRaw       map[Name]string
	envIssues    []OverrideIssue
	envSet       *overrideSet

	// source reads the image ConfigMaps, and parsed caches the last set it
	// read, for the version parsedVersion.
	source        OverrideReader
	mu            sync.Mutex
	parsed        *overrideSet
	parsedVersion string
}

// NewResolver reads the list and fixes the environment. It fails when the
// file is missing or invalid and when the channel is one the list does not
// declare, each of which is a broken build or bundle (§11).
func NewResolver(cfg Config) (*Resolver, error) {
	path := cfg.ListPath
	if path == "" {
		path = DefaultListPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the image list: %w", err)
	}
	list, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	if cfg.Newest == nil {
		return nil, fmt.Errorf("the image resolver needs a way to ask which API versions are served")
	}
	if cfg.Served == nil && list.NamesResources() {
		return nil, fmt.Errorf("the image list names resources, and the image resolver has no way to ask whether they are served")
	}
	channel := Channel(cfg.Channel)
	if channel == "" {
		channel = ChannelUpstream
	}
	if !list.channelKnown(channel) {
		return nil, fmt.Errorf("SB_IMAGE_CHANNEL=%s names a channel the image list does not declare", channel)
	}

	r := &Resolver{
		list:          list,
		env:           Environment{Distribution: cfg.Distribution, Channel: channel},
		mirror:        cfg.MirrorRegistry,
		operatorImage: cfg.OperatorImage,
		newest:        cfg.Newest,
		served:        cfg.Served,
		envOverrides:  map[Name]Reference{},
		envRaw:        map[Name]string{},
		source:        cfg.Overrides,
	}
	if spec, ok := list.Channels[channel]; ok && spec.Mirror != nil && !*spec.Mirror && r.mirror != "" {
		r.mirror, r.mirrorIgnored = "", true
	}
	for _, name := range slices.Sorted(mapKeys(cfg.EnvOverrides)) {
		image := cfg.EnvOverrides[name]
		if image == "" {
			continue
		}
		ref, err := ParseReference(image)
		if err != nil {
			r.ignored = append(r.ignored, fmt.Sprintf("the override of %s: %v", name, err))
			r.envIssues = append(r.envIssues, OverrideIssue{
				Key: "environment", Entry: name, Reason: IssueInvalidReference, Detail: err.Error(),
			})
			continue
		}
		// The chart sets the variables on every installation, to the
		// release's own images, which is no override (§8.2).
		if r.isReleaseDefault(name, ref) {
			continue
		}
		r.envOverrides[name] = ref
		r.envRaw[name] = image
	}
	r.envSet = parseOverrides(list, OverrideData{}, r.envOverrides, r.envIssues)
	return r, nil
}

// isReleaseDefault reports whether ref names the image the release itself
// defaults to for an entry without alternatives, a digest aside.
func (r *Resolver) isReleaseDefault(name Name, ref Reference) bool {
	entry, ok := r.list.Images[name]
	if !ok || len(entry.Alternatives) > 0 {
		return false
	}
	release, err := r.releaseImage(entry.Image)
	return err == nil && release.Repository == ref.Repository && release.Tag == ref.Tag
}

// Sealed reports whether the list is a sealed file, which the seal job marks
// with the release it sealed.
func (r *Resolver) Sealed() bool { return r.list.Release != "" }

// Release is the release the seal job wrote, empty for the base file.
func (r *Resolver) Release() string { return r.list.Release }

// Channel is the channel the resolver resolves under.
func (r *Resolver) Channel() Channel { return r.env.Channel }

// Environment is the distribution and channel the resolver matches against.
func (r *Resolver) Environment() Environment { return r.env }

// List is the list the resolver read. A caller must not modify it.
func (r *Resolver) List() *List { return r.list }

// MirrorRegistry is the registry the resolver rewrites to, empty when none is
// set or the channel ignores it.
func (r *Resolver) MirrorRegistry() string { return r.mirror }

// MirrorIgnored reports whether SB_IMAGE_MIRROR_REGISTRY is set and ignored,
// because the channel declares mirror: false (§4.3).
func (r *Resolver) MirrorIgnored() bool { return r.mirrorIgnored }

// IgnoredOverrides describes every override that was ignored, and why.
func (r *Resolver) IgnoredOverrides() []string { return slices.Clone(r.ignored) }

// Resolve returns the resolution of an entry: the installation's override,
// else the release's matching alternative or default, moved to the entry's
// repository for the channel, and rewritten to the mirror registry where the
// entry allows it.
//
// It fails with ErrRejected when the matching alternative rejects the entry on
// this cluster, before any override is read. Otherwise, it fails when the
// served API versions the entry's alternatives depend on cannot be read.
func (r *Resolver) Resolve(ctx context.Context, name Name, opts ...Option) (Resolution, error) {
	return r.resolve(ctx, name, nil, opts...)
}

// resolve is Resolve with extra overrides above the installation's own, which
// Inspect layers in from a query.
func (r *Resolver) resolve(ctx context.Context, name Name, extra map[Name]Reference, opts ...Option) (Resolution, error) {
	var o resolveOptions
	for _, opt := range opts {
		opt(&o)
	}

	entry, ok := r.list.Images[name]
	if !ok {
		return Resolution{}, fmt.Errorf("the image list has no entry %s", name)
	}
	if o.controlPlane != nil && !TakesControlPlaneImage(name) {
		return Resolution{}, fmt.Errorf("image %s: DefaultFrom applies to %s and %s alone", name, NodeAgent, SPDKProxy)
	}
	m, err := entry.Match(ctx, r.env, r.newest, r.served)
	if err != nil {
		return Resolution{}, fmt.Errorf("image %s: %w", name, err)
	}
	if m.Rejected {
		return Resolution{}, fmt.Errorf("image %s: %w", name, ErrRejected)
	}
	rollout := entry.Rollout
	if rollout == "" {
		rollout = RolloutAuto
	}

	// An image a reconciled object's spec sets, deployed as written.
	if image, ok, err := specImage(o.objects, name); err != nil {
		return Resolution{}, fmt.Errorf("image %s: %w", name, err)
	} else if ok {
		return asWritten(image, Resolution{From: SourceSpec, Rollout: rollout}), nil
	}

	set := &overrideSet{}
	if !o.releaseOnly {
		var err error
		if set, err = r.overrides(ctx); err != nil {
			return Resolution{}, fmt.Errorf("image %s: read the overrides: %w", name, err)
		}
	}
	// A StorageCluster's keys, the installation's before a document's (§8.7).
	if o.cluster != nil {
		for _, keys := range []map[client.ObjectKey]map[Name]Reference{set.clusters, set.documents} {
			if ref, ok := keys[*o.cluster][name]; ok {
				return r.finish(ref, Resolution{From: SourceClusterOverride, Rollout: rollout}, mirrors(entry, nil)), nil
			}
		}
	}
	// A query's override stands in for overrides.yaml (§6.6).
	if ref, ok := extra[name]; ok {
		return r.finish(ref, Resolution{From: SourceOverride, Rollout: rollout}, mirrors(entry, nil)), nil
	}
	if ref, ok := set.installation[name]; ok {
		return r.finish(ref, Resolution{From: SourceOverride, Rollout: rollout}, mirrors(entry, nil)), nil
	}

	// The control plane's image, the default of node-agent and spdk-proxy
	// below every override.
	if o.controlPlane != nil {
		image, err := controlPlaneImage(o.controlPlane)
		if err != nil {
			return Resolution{}, fmt.Errorf("image %s: %w", name, err)
		}
		if image != "" {
			return asWritten(image, Resolution{From: SourceControlPlane, Rollout: rollout}), nil
		}
	}

	// A development build takes the entry's development reference where the
	// entry's own image applies and no declared channel moves it, since a
	// channel states the registries its images come from.
	_, channelMoves := entry.Repositories[r.env.Channel]
	if entry.Development != "" && m.Alternative == nil && !channelMoves && !r.Sealed() {
		ref, err := ParseReference(entry.Development)
		if err != nil {
			return Resolution{}, fmt.Errorf("image %s: %w", name, err)
		}
		return r.finish(ref, Resolution{From: SourceDevelopment, Rollout: rollout}, mirrors(entry, nil)), nil
	}

	ref, err := r.releaseImage(m.Image)
	if err != nil {
		return Resolution{}, fmt.Errorf("image %s: %w", name, err)
	}
	res := Resolution{From: SourceDefault, Rollout: rollout}
	if m.Alternative != nil {
		res.From, res.Match = SourceAlternative, m.Alternative.Matchers()
	}
	if repo, ok := entry.Repositories[r.env.Channel]; ok && (m.Alternative == nil || m.Alternative.Channel == "") {
		ref = ref.MoveTo(repo)
	}
	return r.finish(ref, res, mirrors(entry, m.Alternative)), nil
}

// finish fills the references of a resolution and applies the mirror rewrite
// where mirror allows it.
func (r *Resolver) finish(ref Reference, res Resolution, mirror bool) Resolution {
	res.Unmirrored, res.Digest = ref.String(), ref.Digest
	res.Image = res.Unmirrored
	if mirror && r.mirror != "" {
		res.Image = ref.Mirror(r.mirror).String()
	}
	return res
}

// asWritten is an image an object's spec names, deployed exactly as written:
// never mirrored, and with its digest where the reference states one.
func asWritten(image string, res Resolution) Resolution {
	res.Image, res.Unmirrored = image, image
	if ref, err := ParseReference(image); err == nil {
		res.Digest = ref.Digest
	}
	return res
}

// mirrors reports whether the entry, or the winning alternative where it says
// so, allows the mirror rewrite.
func mirrors(e Entry, a *Alternative) bool {
	if a != nil && a.Mirror != nil {
		return *a.Mirror
	}
	return e.Mirror == nil || *e.Mirror
}

var releasePlaceholder = regexp.MustCompile(regexp.QuoteMeta(PlaceholderRelease))

// releaseImage is a release image of the list as a reference. A sealed file
// holds no placeholder. In the base file a placeholder takes the operator
// image's tag, and an image naming ${release} moves to the operator image's
// registry and namespace, where the same build pushed it.
func (r *Resolver) releaseImage(image string) (Reference, error) {
	if !placeholder.MatchString(image) {
		return ParseReference(image)
	}
	op, err := ParseReference(r.operatorImage)
	if err != nil || op.Tag == "" {
		return Reference{}, fmt.Errorf("%s names a placeholder, and SB_OPERATOR_IMAGE=%q names no tag to take it from",
			image, r.operatorImage)
	}
	ref, err := ParseReference(Substitute(image, op.Tag, VersionOf(op.Tag)))
	if err != nil {
		return Reference{}, err
	}
	if releasePlaceholder.MatchString(image) {
		// The registry is the operator image's, implicit for Docker Hub. An
		// image naming no namespace at all leaves nothing to take it from.
		i := strings.LastIndex(op.Repository, "/")
		if i < 0 {
			return Reference{}, fmt.Errorf("%s is built with the operator, and SB_OPERATOR_IMAGE=%q names no registry to take it from",
				image, r.operatorImage)
		}
		name := ref.Repository[strings.LastIndex(ref.Repository, "/")+1:]
		ref.Repository = op.Repository[:i+1] + name
	}
	return ref, nil
}

// VersionOf turns a release tag into the tag the control plane and SPDK
// images carry: without the leading v, and with a hotfix's dash written as a
// dot (v26.4.0-1 is 26.4.0.1).
func VersionOf(release string) string {
	v := strings.TrimPrefix(release, "v")
	if i := strings.LastIndex(v, "-"); i >= 0 && isDigits(v[i+1:]) {
		v = v[:i] + "." + v[i+1:]
	}
	return v
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
