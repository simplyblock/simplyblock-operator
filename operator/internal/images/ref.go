// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Image references as the list writes them: parsed into repository, tag, and
// digest, moved to a channel's repository, and rewritten to a mirror registry.
// The grammar is the distribution reference grammar's, restricted to what a
// pod spec takes.

package images

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	// pathComponent is one lowercase component of a repository path.
	pathComponent = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	// hostComponent is a registry host, a domain or a bracketed IPv6 literal,
	// with an optional port.
	hostComponent = regexp.MustCompile(`^(?:(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)*|\[[0-9a-fA-F:.]+\])(?::[0-9]+)?$`)
	tagPattern    = regexp.MustCompile(`^[\w][\w.-]{0,127}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// defaultRegistry is the registry of a reference that names none.
const defaultRegistry = "docker.io"

// Reference is an image reference taken apart: repo[:tag][@digest].
type Reference struct {
	// Repository is the reference before the tag and the digest, with its
	// registry host when it names one.
	Repository string
	// Tag is empty when the reference names none.
	Tag string
	// Digest is `sha256:<hex>`, or empty.
	Digest string
}

// ParseReference parses a reference. It names a tag, a digest, both, or
// neither, which a runtime pulls as latest. The list's own images name a tag,
// which Parse checks.
func ParseReference(s string) (Reference, error) {
	var ref Reference
	rest := s
	if before, digest, ok := strings.Cut(rest, "@"); ok {
		if !digestPattern.MatchString(digest) {
			return Reference{}, fmt.Errorf("image %q: the digest is not sha256:<64 hex digits>", s)
		}
		ref.Digest, rest = digest, before
	}
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		ref.Tag, rest = rest[i+1:], rest[:i]
		if !tagPattern.MatchString(ref.Tag) {
			return Reference{}, fmt.Errorf("image %q: the tag %q is not a valid tag", s, ref.Tag)
		}
	}
	if err := validRepository(rest); err != nil {
		return Reference{}, fmt.Errorf("image %q: %w", s, err)
	}
	ref.Repository = rest
	return ref, nil
}

func validRepository(repo string) error {
	parts := strings.Split(repo, "/")
	path := parts
	if hasHost(parts) {
		if !hostComponent.MatchString(parts[0]) {
			return fmt.Errorf("the repository's registry %q is not a host name", parts[0])
		}
		path = parts[1:]
	}
	for _, p := range path {
		if !pathComponent.MatchString(p) {
			return fmt.Errorf("the repository %q holds the component %q, which is not lowercase alphanumerics and separators", repo, p)
		}
	}
	return nil
}

// hasHost reports whether the first component of a repository is a registry
// host, by the rule the container runtimes apply.
func hasHost(parts []string) bool {
	if len(parts) < 2 {
		return false
	}
	first := parts[0]
	return strings.ContainsAny(first, ".:") || first == "localhost" || strings.ToLower(first) != first
}

// String writes the reference back: repo[:tag][@digest].
func (r Reference) String() string {
	s := r.Repository
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// Registry is the registry host the reference is pulled from.
func (r Reference) Registry() string {
	parts := strings.Split(r.Repository, "/")
	if hasHost(parts) {
		return parts[0]
	}
	return defaultRegistry
}

// Mirror moves the reference to registry, keeping everything after the host.
// An empty registry returns the reference unchanged.
func (r Reference) Mirror(registry string) Reference {
	if registry == "" {
		return r
	}
	parts := strings.Split(r.Repository, "/")
	switch {
	case hasHost(parts):
		parts = parts[1:]
	case len(parts) == 1:
		// A Docker Hub short name is library/<name> on the registry.
		parts = []string{"library", parts[0]}
	}
	r.Repository = strings.TrimSuffix(registry, "/") + "/" + strings.Join(parts, "/")
	return r
}

// MoveTo moves the reference to another repository. With a digest the result
// is repository@digest, since the digest is the same manifest list in either
// repository and the tag need not exist there. Without one it keeps the tag.
func (r Reference) MoveTo(repository string) Reference {
	if r.Digest != "" {
		return Reference{Repository: repository, Digest: r.Digest}
	}
	return Reference{Repository: repository, Tag: r.Tag}
}
