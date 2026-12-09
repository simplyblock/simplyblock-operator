// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The chart defaults an upgrade changes under a release that does not set them.
//
// `helm upgrade --reset-then-reuse-values` takes the target chart's defaults and
// lays the values the release set over them, so every value the release left to
// the chart follows the target's default. Most defaults are meant to move with
// the release, the images first, but one that describes what is already
// deployed changes the deployment without anyone having asked for it. Reading
// both sets of defaults and the release's own values is what lets the prepare
// stage name those changes before Helm applies them.

package release

import (
	"context"
	_ "embed"
	"fmt"
	"reflect"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// statusPendingUpgrade is the status of the revision `helm upgrade` writes
// before it runs the pre-upgrade hooks.
const statusPendingUpgrade = "pending-upgrade"

// chartDefaults is the values.yaml of the chart this binary was built with,
// which is the target chart's.
//
//go:embed chart-defaults.yaml
var chartDefaults []byte

// TargetDefaults returns the defaults of the chart this binary was built with.
func TargetDefaults() (map[string]any, error) {
	var defaults map[string]any
	if err := yaml.Unmarshal(chartDefaults, &defaults); err != nil {
		return nil, fmt.Errorf("reading the embedded chart defaults: %w", err)
	}
	return defaults, nil
}

// Pending returns the revision of the named release that `helm upgrade` is
// applying, and reports whether there is one. There is one while the
// pre-upgrade hooks run, and none when the prepare stage runs before
// `helm upgrade`.
func Pending(ctx context.Context, c client.Client, namespace, name string) (*Release, bool, error) {
	var secrets corev1.SecretList
	if err := c.List(ctx, &secrets,
		client.InNamespace(namespace),
		client.MatchingLabels{labelOwner: ownerHelm, labelStatus: statusPendingUpgrade},
	); err != nil {
		return nil, false, fmt.Errorf("listing Helm release secrets: %w", err)
	}
	var newest *Release
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if secret.Type != SecretType {
			continue
		}
		found, err := decode(secret)
		if err != nil {
			return nil, false, fmt.Errorf("reading %s: %w", secret.Name, err)
		}
		if found.Name == name && (newest == nil || found.Version > newest.Version) {
			newest = found
		}
	}
	return newest, newest != nil, nil
}

// DefaultChange is one default that differs between two charts.
type DefaultChange struct {
	// Path is the value's dotted path, as `--set` names it.
	Path string

	// From is the default of the deployed chart, and To the target's.
	From, To any
}

// DefaultChanges lists the defaults that differ between from and to at a path
// the release's values in set do not decide, sorted by path. A value is
// decided when set holds it, or holds something other than a map at one of
// its parents, which replaces the whole subtree. A path either chart lacks is
// not a change of a default.
func DefaultChanges(from, to, set map[string]any) []DefaultChange {
	var out []DefaultChange
	collectChanges(from, to, set, "", &out)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// collectChanges walks the keys both charts hold, with set's subtree at the same
// place, and appends the leaves that differ and set does not decide.
func collectChanges(from, to, set map[string]any, prefix string, out *[]DefaultChange) {
	for key, old := range from {
		updated, both := to[key]
		if !both {
			continue
		}
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		var below map[string]any
		if value, held := set[key]; held {
			sub, isMap := value.(map[string]any)
			if !isMap {
				// A value, or null, in place of the subtree: the release
				// decides all of it.
				continue
			}
			below = sub
		}
		oldMap, oldIsMap := old.(map[string]any)
		newMap, newIsMap := updated.(map[string]any)
		if oldIsMap && newIsMap {
			collectChanges(oldMap, newMap, below, path, out)
			continue
		}
		if below != nil || reflect.DeepEqual(old, updated) {
			continue
		}
		*out = append(*out, DefaultChange{Path: path, From: old, To: updated})
	}
}
