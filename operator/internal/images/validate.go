// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Parsing the base file and the sealed file, and the rules every list obeys
// (design-image-list.md §4.4). The tie and completeness checks enumerate every
// combination of distribution, channel, and served state rather than sampling,
// because the three dimensions are finite and small.

package images

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/simplyblock/atlas/inventory"
)

// FormatVersion is the only file format version this package reads.
const FormatVersion = 1

// The placeholders a tag may hold, substituted by the seal or, in a
// development build, by the resolver.
const (
	PlaceholderRelease = "${release}"
	PlaceholderVersion = "${version}"
)

var placeholder = regexp.MustCompile(`\$\{[^}]*\}`)

// Parse reads a list and checks every rule of §4.4. Unknown fields are
// refused rather than ignored, so a misspelled attribute cannot pass silently.
func Parse(data []byte) (*List, error) {
	var l List
	if err := yaml.UnmarshalStrict(data, &l); err != nil {
		return nil, fmt.Errorf("parse the image list: %w", err)
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	return &l, nil
}

// Validate checks every rule of §4.4 and reports every violation it finds.
func (l *List) Validate() error {
	if l.Version != FormatVersion {
		return fmt.Errorf("the image list is version %d, and this operator reads version %d", l.Version, FormatVersion)
	}
	var errs []error
	for _, c := range slices.Sorted(mapKeys(l.Channels)) {
		if c == ChannelUpstream {
			errs = append(errs, fmt.Errorf("channel %s is implied and is not declared", c))
		}
		if env := l.Channels[c].Environment; !slices.Contains(inventory.Distributions(), env) {
			errs = append(errs, fmt.Errorf("channel %s declares environment %q, which is not a distribution", c, env))
		}
		if len(l.Channels[c].Registries) == 0 {
			errs = append(errs, fmt.Errorf("channel %s declares no registries", c))
		}
	}
	for _, name := range slices.Sorted(mapKeys(l.Images)) {
		for _, err := range l.validateEntry(name) {
			errs = append(errs, fmt.Errorf("entry %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func (l *List) validateEntry(name Name) []error {
	e := l.Images[name]
	var errs []error
	if err := validImage(e.Image); err != nil {
		errs = append(errs, err)
	}
	if e.Development != "" {
		errs = append(errs, validDevelopment(e.Development)...)
	}
	switch e.Rollout {
	case "", RolloutAuto, RolloutUpgrade:
	default:
		errs = append(errs, fmt.Errorf("rollout %q is neither %s nor %s", e.Rollout, RolloutAuto, RolloutUpgrade))
	}
	switch e.Scope {
	case "", ScopeInstallation, ScopeStorageCluster:
	default:
		errs = append(errs, fmt.Errorf("scope %q is neither %s nor %s", e.Scope, ScopeInstallation, ScopeStorageCluster))
	}
	if e.Environment != "" && !slices.Contains(inventory.Distributions(), e.Environment) {
		errs = append(errs, fmt.Errorf("environment %q is not a distribution", e.Environment))
	}
	for _, c := range slices.Sorted(mapKeys(e.Repositories)) {
		if !l.channelKnown(c) {
			errs = append(errs, fmt.Errorf("repositories name channel %s, which the list does not declare", c))
		}
		if err := validRepository(e.Repositories[c]); err != nil {
			errs = append(errs, fmt.Errorf("repository for %s: %w", c, err))
		}
	}

	seen := map[string]bool{}
	for i := range e.Alternatives {
		a := &e.Alternatives[i]
		matchers := a.Matchers()
		if matchers == "" {
			errs = append(errs, fmt.Errorf("alternative %d names no matcher", i+1))
			continue
		}
		if seen[matchers] {
			errs = append(errs, fmt.Errorf("two alternatives name the same matchers (%s)", matchers))
		}
		seen[matchers] = true
		errs = append(errs, l.validateAlternative(a)...)
	}
	errs = append(errs, sameResourcesPerVersion(e)...)
	errs = append(errs, shadowedImages(e)...)
	if len(errs) > 0 {
		// The enumeration below assumes well-formed alternatives.
		return errs
	}
	return append(errs, l.checkCombinations(name)...)
}

func (l *List) validateAlternative(a *Alternative) []error {
	matchers := a.Matchers()
	var errs []error
	switch {
	case a.Reject && a.Image != "":
		errs = append(errs, fmt.Errorf("alternative %s carries both an image and reject", matchers))
	case !a.Reject && a.Image == "":
		errs = append(errs, fmt.Errorf("alternative %s carries neither an image nor reject", matchers))
	case a.Reject && a.Mirror != nil:
		errs = append(errs, fmt.Errorf("alternative %s rejects and sets mirror", matchers))
	case a.Image != "":
		if err := validImage(a.Image); err != nil {
			errs = append(errs, fmt.Errorf("alternative %s: %w", matchers, err))
		}
	}
	if a.Environment != "" && !slices.Contains(inventory.Distributions(), a.Environment) {
		errs = append(errs, fmt.Errorf("alternative %s: environment %q is not a distribution", matchers, a.Environment))
	}
	if a.Channel != "" && !l.channelKnown(a.Channel) {
		errs = append(errs, fmt.Errorf("alternative %s names channel %s, which the list does not declare", matchers, a.Channel))
	}
	if a.APIVersion != "" {
		if gv, err := schema.ParseGroupVersion(a.APIVersion); err != nil || gv.Group == "" || gv.Version == "" {
			errs = append(errs, fmt.Errorf("alternative %s: apiVersion %q is not group/version", matchers, a.APIVersion))
		}
	}
	if len(a.Resources) > 0 && a.APIVersion == "" {
		errs = append(errs, fmt.Errorf("alternative %s names resources without an apiVersion", matchers))
	}
	for _, r := range a.Resources {
		if r == "" || strings.ContainsAny(r, "/. ") || strings.ToLower(r) != r {
			errs = append(errs, fmt.Errorf("alternative %s: resources entry %q is not a resource's plural", matchers, r))
		}
	}
	return errs
}

// sameResourcesPerVersion refuses two alternatives that name one apiVersion
// with different resources, since whether a version is usable is one answer
// for the entry.
func sameResourcesPerVersion(e Entry) []error {
	var errs []error
	first := map[string][]string{}
	for _, a := range e.Alternatives {
		if a.APIVersion == "" {
			continue
		}
		want := slices.Sorted(slices.Values(a.Resources))
		got, ok := first[a.APIVersion]
		if !ok {
			first[a.APIVersion] = want
			continue
		}
		if !slices.Equal(got, want) {
			errs = append(errs, fmt.Errorf("alternatives naming apiVersion %s name different resources (%v and %v)",
				a.APIVersion, got, want))
		}
	}
	return errs
}

// validImage checks an image as the list writes it: a tag, optionally a
// digest, and placeholders only in the tag.
func validImage(image string) error {
	for _, p := range placeholder.FindAllString(image, -1) {
		if p != PlaceholderRelease && p != PlaceholderVersion {
			return fmt.Errorf("image %q holds %s, which is neither %s nor %s",
				image, p, PlaceholderRelease, PlaceholderVersion)
		}
	}
	withoutDigest, _, _ := strings.Cut(image, "@")
	tagStart := strings.LastIndex(withoutDigest, ":")
	if tagStart <= strings.LastIndex(withoutDigest, "/") {
		tagStart = -1
	}
	if placeholder.MatchString(image) {
		if tagStart < 0 || placeholder.MatchString(withoutDigest[:tagStart]) || placeholder.MatchString(image[len(withoutDigest):]) {
			return fmt.Errorf("image %q holds a placeholder outside its tag", image)
		}
	}
	ref, err := ParseReference(Substitute(image, "v0.0.0", "0.0.0"))
	if err != nil {
		return err
	}
	if ref.Tag == "" {
		return fmt.Errorf("image %q names no tag", image)
	}
	return nil
}

// Substitute replaces the placeholders of an image with release and version.
func Substitute(image, release, version string) string {
	return strings.NewReplacer(PlaceholderRelease, release, PlaceholderVersion, version).Replace(image)
}

func (l *List) channelKnown(c Channel) bool {
	if c == ChannelUpstream {
		return true
	}
	_, ok := l.Channels[c]
	return ok
}

// ChannelNames lists ChannelUpstream and every declared channel, sorted after
// it.
func (l *List) ChannelNames() []Channel {
	return append([]Channel{ChannelUpstream}, slices.Sorted(mapKeys(l.Channels))...)
}

// Combination is one cluster an entry is matched against: a distribution, a
// channel, and the newest served version of every group the entry's
// alternatives name, the empty string where it serves none of them.
type Combination struct {
	Environment Environment
	Newest      map[string]string
}

// Combinations enumerates every distribution, every channel, and every served
// state of the groups the entry names: no named version served, or one of them
// the newest. An entry the list does not hold has none.
func (l *List) Combinations(name Name) []Combination {
	e, ok := l.Images[name]
	if !ok {
		return nil
	}
	states := []map[string]string{{}}
	for _, group := range slices.Sorted(mapKeys(e.Groups())) {
		var next []map[string]string
		for _, state := range states {
			for _, v := range append([]string{""}, e.Groups()[group]...) {
				s := maps.Clone(state)
				s[group] = v
				next = append(next, s)
			}
		}
		states = next
	}
	var out []Combination
	for _, d := range inventory.Distributions() {
		for _, c := range l.ChannelNames() {
			for _, state := range states {
				out = append(out, Combination{Environment: Environment{Distribution: d, Channel: c}, Newest: state})
			}
		}
	}
	return out
}

// checkCombinations is the tie check, the rejected-everywhere check, and the
// channel completeness check of §4.4, over every combination.
func (l *List) checkCombinations(name Name) []error {
	e := l.Images[name]
	var errs []error
	reported := map[string]bool{}
	report := func(err error) {
		if !reported[err.Error()] {
			reported[err.Error()] = true
			errs = append(errs, err)
		}
	}
	deployed, rejected := 0, 0
	for _, c := range l.Combinations(name) {
		if !e.DeployedOn(c.Environment.Distribution) {
			continue
		}
		deployed++
		m, err := e.match(c.Environment, c.Newest)
		var tie *TieError
		if errors.As(err, &tie) {
			report(fmt.Errorf("the alternatives %s and %s tie", tie.A, tie.B))
			continue
		}
		if m.Rejected {
			rejected++
			continue
		}
		if ch := c.Environment.Channel; ch != ChannelUpstream && l.Channels[ch].Environment != c.Environment.Distribution {
			// A channel's installations run on its environment only, so
			// completeness reads it there (§4.4). The tie check above reads
			// every distribution.
			continue
		}
		ref, err := ParseReference(Substitute(l.channelImage(e, m, c.Environment.Channel), "v0.0.0", "0.0.0"))
		if err != nil {
			report(err)
			continue
		}
		report2 := l.checkRegistry(ref, c.Environment.Channel)
		if report2 != nil {
			report(report2)
		}
	}
	if deployed > 0 && rejected == deployed {
		report(errors.New("the entry is rejected in every combination it is deployed in"))
	}
	return errs
}

// channelImage is the matched image, moved to the entry's repository for the
// channel unless a channel alternative chose it.
func (l *List) channelImage(e Entry, m Matched, c Channel) string {
	repo, ok := e.Repositories[c]
	if !ok || (m.Alternative != nil && m.Alternative.Channel != "") {
		return m.Image
	}
	ref, err := ParseReference(Substitute(m.Image, "v0.0.0", "0.0.0"))
	if err != nil {
		return m.Image
	}
	return ref.MoveTo(repo).String()
}

// checkRegistry is channel completeness for one resolved image: under a
// declared channel it is on one of the channel's registries, and under
// ChannelUpstream on none a declared channel lists.
func (l *List) checkRegistry(ref Reference, c Channel) error {
	registry := ref.Registry()
	if c != ChannelUpstream {
		if !slices.Contains(l.Channels[c].Registries, registry) {
			return fmt.Errorf("under channel %s the entry resolves to %s, which is on none of the channel's registries %v",
				c, ref, l.Channels[c].Registries)
		}
		return nil
	}
	for _, other := range slices.Sorted(mapKeys(l.Channels)) {
		if slices.Contains(l.Channels[other].Registries, registry) {
			return fmt.Errorf("under channel %s the entry resolves to %s, which is on %s, a registry of channel %s",
				ChannelUpstream, ref, registry, other)
		}
	}
	return nil
}

// CheckFoundationDBVersion reports an error when the tag of the FoundationDB
// monitor's entry, whose tag the FoundationDB operator builds the database's
// image from (design §5.4), is not version, the FoundationDB version the
// control plane writes.
func (l *List) CheckFoundationDBVersion(version string) error {
	e, ok := l.Images[FDBKubernetesMonitor]
	if !ok {
		return fmt.Errorf("the image list has no %s entry", FDBKubernetesMonitor)
	}
	ref, err := ParseReference(e.Image)
	if err != nil {
		return err
	}
	if ref.Tag != version {
		return fmt.Errorf("entry %s is tagged %s, and the control plane writes FoundationDB version %s",
			FDBKubernetesMonitor, ref.Tag, version)
	}
	return nil
}

func mapKeys[K comparable, V any](m map[K]V) func(func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// shadowedImages refuses an image alternative that names every matcher a
// rejection names, with the same values: it holds only where the rejection
// holds too, and a rejection that holds wins, so it can never be chosen.
func shadowedImages(e Entry) []error {
	var errs []error
	for _, a := range e.Alternatives {
		if a.Reject {
			continue
		}
		for _, r := range e.Alternatives {
			if !r.Reject {
				continue
			}
			if (r.Environment == "" || r.Environment == a.Environment) &&
				(r.Channel == "" || r.Channel == a.Channel) &&
				(r.APIVersion == "" || r.APIVersion == a.APIVersion) {
				errs = append(errs, fmt.Errorf("alternative %s is never chosen: the rejection %s holds wherever it does",
					a.Matchers(), r.Matchers()))
				break
			}
		}
	}
	return errs
}

// DevelopmentRegistry is where every repository pushes its branch builds, and
// where a development reference points.
const DevelopmentRegistry = "registry.simplyblock.ai"

// validDevelopment checks a development reference: a plain image on
// DevelopmentRegistry, without a placeholder.
func validDevelopment(image string) []error {
	if placeholder.MatchString(image) {
		return []error{fmt.Errorf("development %q holds a placeholder, and names a fixed image", image)}
	}
	ref, err := ParseReference(image)
	if err != nil {
		return []error{fmt.Errorf("development %q: %w", image, err)}
	}
	if !strings.HasPrefix(ref.Repository, DevelopmentRegistry+"/") {
		return []error{fmt.Errorf("development %q is not on %s", image, DevelopmentRegistry)}
	}
	return nil
}
