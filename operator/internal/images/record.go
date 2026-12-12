// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the image list reconciler reads from the resolver to write and explain
// simplyblock-images (design-image-list.md §8.1–§8.4): the release's defaults
// without any override, the overrides in force by entry and key, the
// environment variables' images for the migration into the ConfigMap, and the
// comparison of two releases' defaults.

package images

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClusterKeyInfo is one per-cluster key, in either ConfigMap.
type ClusterKeyInfo struct {
	// Cluster is the StorageCluster the key names.
	Cluster client.ObjectKey
	// Key is the ConfigMap key.
	Key string
	// ConfigMap is the ConfigMap that holds it: OverridesConfigMap for the
	// installation's, ImagesConfigMap for a deployment document's.
	ConfigMap string
	// Entries are the entries the key overrides, sorted.
	Entries []Name
}

// Overridden lists the overrides in force.
type Overridden struct {
	// Installation lists the entries overrides.yaml overrides, sorted.
	Installation []Name
	// ClusterKeys lists every per-cluster key that overrides an entry,
	// sorted by ConfigMap and key.
	ClusterKeys []ClusterKeyInfo
}

// Overridden lists the overrides in force, as the ConfigMaps stand now.
func (r *Resolver) Overridden(ctx context.Context) (Overridden, error) {
	set, err := r.overrides(ctx)
	if err != nil {
		return Overridden{}, err
	}
	out := Overridden{Installation: slices.Sorted(maps.Keys(set.installation))}
	for _, keys := range []struct {
		configMap string
		clusters  map[client.ObjectKey]map[Name]Reference
	}{{OverridesConfigMap, set.clusters}, {ImagesConfigMap, set.documents}} {
		for cluster, entries := range keys.clusters {
			if len(entries) == 0 {
				continue
			}
			out.ClusterKeys = append(out.ClusterKeys, ClusterKeyInfo{
				Cluster: cluster, Key: ClusterKey(cluster), ConfigMap: keys.configMap,
				Entries: slices.Sorted(maps.Keys(entries)),
			})
		}
	}
	slices.SortFunc(out.ClusterKeys, func(a, b ClusterKeyInfo) int {
		return cmp.Or(cmp.Compare(a.ConfigMap, b.ConfigMap), cmp.Compare(a.Key, b.Key))
	})
	return out, nil
}

// EnvironmentOverrides are the images the environment variables of §10 set,
// by entry, as written: what the migration into simplyblock-image-overrides
// records (§8.2).
func (r *Resolver) EnvironmentOverrides() map[Name]string { return maps.Clone(r.envRaw) }

// ChangeKind says how an entry's default changed between two releases.
type ChangeKind string

// The changes CompareDefaults reports.
const (
	// ChangeMoved is an entry whose default is another image.
	ChangeMoved ChangeKind = "Moved"
	// ChangeAdded is an entry only the new release has.
	ChangeAdded ChangeKind = "Added"
	// ChangeRemoved is an entry only the old release has.
	ChangeRemoved ChangeKind = "Removed"
)

// DefaultChange is one entry two releases default differently (§8.3).
type DefaultChange struct {
	Name Name
	Old  Resolution
	New  Resolution
	Kind ChangeKind
}

// CompareDefaults compares two releases' defaults on one cluster, entry by
// entry. An entry moved when its image is another (SameImage): by digest where
// both carry one, so a reference written in another form is not a move.
func CompareDefaults(old, updated map[Name]Resolution) []DefaultChange {
	names := slices.Sorted(maps.Keys(old))
	for name := range updated {
		if _, ok := old[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var out []DefaultChange
	for _, name := range names {
		before, wasThere := old[name]
		after, isThere := updated[name]
		switch {
		case !wasThere:
			out = append(out, DefaultChange{Name: name, New: after, Kind: ChangeAdded})
		case !isThere:
			out = append(out, DefaultChange{Name: name, Old: before, Kind: ChangeRemoved})
		case before.Rejected != after.Rejected || (!before.Rejected && !before.SameImage(after)):
			out = append(out, DefaultChange{Name: name, Old: before, New: after, Kind: ChangeMoved})
		}
	}
	return out
}

// SpecKinds lists the kinds whose specs set images (§6.4), which the image list
// reconciler watches for the objects map of resolved.yaml.
func SpecKinds() []schema.GroupKind {
	return slices.SortedFunc(maps.Keys(specSources), func(a, b schema.GroupKind) int {
		return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(a.Kind, b.Kind))
	})
}
