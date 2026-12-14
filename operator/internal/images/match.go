// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Matching an entry's alternatives against a cluster (design-image-list.md
// §4.3): the alternative naming the most matchers among those that hold wins,
// and the entry's image applies where none holds.

package images

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"

	"github.com/simplyblock/atlas/inventory"
)

// Environment is what matching reads that is fixed at startup: the
// distribution atlas-lib concluded and the channel SB_IMAGE_CHANNEL states.
type Environment struct {
	Distribution inventory.Distribution
	Channel      Channel
}

// NewestFunc returns the first of versions the cluster serves for group, or
// the empty string. At runtime it is served.Cache.NewestVersion.
type NewestFunc func(ctx context.Context, group string, versions ...string) (string, error)

// Matched is the outcome of matching one entry.
type Matched struct {
	// Image is the winning alternative's image, or the entry's. Empty when
	// Rejected is set.
	Image string
	// Rejected is set when the winning alternative rejects the entry.
	Rejected bool
	// Alternative is the winning alternative, nil when the entry's image
	// applies.
	Alternative *Alternative
}

// Matchers names the matchers the alternative sets, in the order environment,
// channel, apiVersion, such as `environment=OpenShift,channel=OpenShiftCertified`.
func (a *Alternative) Matchers() string {
	if a == nil {
		return ""
	}
	var m []string
	if a.Environment != "" {
		m = append(m, "environment="+string(a.Environment))
	}
	if a.Channel != "" {
		m = append(m, "channel="+string(a.Channel))
	}
	if a.APIVersion != "" {
		m = append(m, "apiVersion="+a.APIVersion)
	}
	return strings.Join(m, ",")
}

// specificity is the number of matchers the alternative names.
func (a *Alternative) specificity() int {
	n := 0
	for _, set := range []bool{a.Environment != "", a.Channel != "", a.APIVersion != ""} {
		if set {
			n++
		}
	}
	return n
}

// DeployedOn reports whether the entry is deployed on the distribution: always,
// unless its top-level environment names another.
func (e Entry) DeployedOn(d inventory.Distribution) bool {
	return e.Environment == "" || e.Environment == d
}

// Groups maps every API group the entry's alternatives name to the versions
// they name for it, highest Kubernetes version priority first (v1, v1beta2,
// v1beta1). That order is the order NewestFunc is asked in.
func (e Entry) Groups() map[string][]string {
	out := map[string][]string{}
	for _, gv := range e.APIVersions() {
		out[gv.Group] = append(out[gv.Group], gv.Version)
	}
	for _, versions := range out {
		slices.SortFunc(versions, func(a, b string) int {
			return version.CompareKubeAwareVersionStrings(b, a)
		})
	}
	return out
}

// APIVersions lists the group versions the entry's alternatives name, in the
// order they first appear.
func (e Entry) APIVersions() []schema.GroupVersion {
	var out []schema.GroupVersion
	seen := map[string]bool{}
	for _, a := range e.Alternatives {
		if a.APIVersion == "" || seen[a.APIVersion] {
			continue
		}
		seen[a.APIVersion] = true
		gv, _ := schema.ParseGroupVersion(a.APIVersion) // validated by Parse
		out = append(out, gv)
	}
	return out
}

// TieError reports two winning alternatives of equal specificity. Parse
// refuses a list where one can occur, so Match returns it only for a list
// that did not pass Parse.
type TieError struct {
	Entry Name
	A, B  string
}

func (e *TieError) Error() string {
	msg := fmt.Sprintf("the alternatives %s and %s both match with equal specificity", e.A, e.B)
	if e.Entry != "" {
		msg = fmt.Sprintf("entry %s: %s", e.Entry, msg)
	}
	return msg
}

// Match matches the entry against the environment and the newest served
// version of every group its alternatives name. newest is asked only when an
// alternative names an apiVersion, and once per group.
func (e Entry) Match(ctx context.Context, env Environment, newest NewestFunc) (Matched, error) {
	answers := map[string]string{}
	for group, versions := range e.Groups() {
		v, err := newest(ctx, group, versions...)
		if err != nil {
			return Matched{}, fmt.Errorf("ask which version of %s is served: %w", group, err)
		}
		answers[group] = v
	}
	return e.match(env, answers)
}

// match is Match over the newest served version of every group the entry
// names, the empty string where none is served.
func (e Entry) match(env Environment, served map[string]string) (Matched, error) {
	var winner *Alternative
	tie := false
	for i := range e.Alternatives {
		a := &e.Alternatives[i]
		if !a.holds(env, served) {
			continue
		}
		switch {
		case winner == nil || a.specificity() > winner.specificity():
			winner, tie = a, false
		case a.specificity() == winner.specificity():
			tie = true
		}
	}
	if winner == nil {
		return Matched{Image: e.Image}, nil
	}
	if tie {
		for i := range e.Alternatives {
			a := &e.Alternatives[i]
			if a != winner && a.holds(env, served) && a.specificity() == winner.specificity() {
				return Matched{}, &TieError{A: winner.Matchers(), B: a.Matchers()}
			}
		}
	}
	if winner.Reject {
		return Matched{Rejected: true, Alternative: winner}, nil
	}
	return Matched{Image: winner.Image, Alternative: winner}, nil
}

// holds reports whether every matcher of the alternative holds. An apiVersion
// matcher holds where its version is the newest the cluster serves among the
// versions the entry names for the group.
func (a *Alternative) holds(env Environment, newest map[string]string) bool {
	if a.Environment != "" && a.Environment != env.Distribution {
		return false
	}
	if a.Channel != "" && a.Channel != env.Channel {
		return false
	}
	if a.APIVersion == "" {
		return true
	}
	gv, _ := schema.ParseGroupVersion(a.APIVersion) // validated by Parse
	return newest[gv.Group] == gv.Version
}
