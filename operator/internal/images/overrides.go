// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The overrides the resolver applies above the release (design-image-list.md
// §8.1, §8.4, §8.7): overrides.yaml and the per-cluster keys of
// simplyblock-image-overrides, which the installation writes, and the
// per-cluster keys of simplyblock-images, which deployment documents write
// through the expansion. Every key is user input and is validated entry by
// entry. An invalid override is ignored and reported, never fatal.

package images

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// The two image ConfigMaps and their fixed keys.
const (
	// ImagesConfigMap is the ConfigMap the operator writes.
	ImagesConfigMap = "simplyblock-images"
	// OverridesConfigMap is the ConfigMap the installation writes.
	OverridesConfigMap = "simplyblock-image-overrides"
	// OverridesKey holds the installation's overrides by entry name.
	OverridesKey = "overrides.yaml"
	// DefaultsKey records the release's defaults on this cluster (§8.3).
	DefaultsKey = "defaults.yaml"
	// ResolvedKey records every image in use (§8.1).
	ResolvedKey = "resolved.yaml"

	// clusterKeySuffix ends every per-cluster key.
	clusterKeySuffix = "-overrides.yaml"
)

// OverrideData is what the two ConfigMaps hold, as an OverrideReader reads
// them.
type OverrideData struct {
	// OverridesPresent reports whether simplyblock-image-overrides exists.
	// Without it, the environment variables of §10 still set their entries.
	OverridesPresent bool

	// Overrides is the data of simplyblock-image-overrides.
	Overrides map[string]string

	// Images is the data of simplyblock-images.
	Images map[string]string

	// Version changes whenever either ConfigMap does. The resolver parses the
	// data again only when it changes. Empty parses on every read.
	Version string
}

// OverrideReader reads the two image ConfigMaps.
type OverrideReader interface {
	Read(ctx context.Context) (OverrideData, error)
}

// IssueReason says why an override is ignored or reported.
type IssueReason string

// The outcomes of §8.4 that are not a plain application.
const (
	// IssueUnpinned is an override applied without a digest, which a mirror
	// that maps digests cannot serve.
	IssueUnpinned IssueReason = "Unpinned"
	// IssueNoEntry is an override naming no entry of the list.
	IssueNoEntry IssueReason = "NoEntry"
	// IssueInvalidReference is an override whose reference does not parse.
	IssueInvalidReference IssueReason = "InvalidReference"
	// IssueInvalidKey is a key that is not valid YAML: none of it applies.
	IssueInvalidKey IssueReason = "InvalidKey"
	// IssueInstallationEntry is a per-cluster key naming an entry of scope
	// Installation, which no single cluster can run apart.
	IssueInstallationEntry IssueReason = "InstallationEntry"
	// IssueUnknownKey is a key of simplyblock-image-overrides that is neither
	// overrides.yaml nor a per-cluster key.
	IssueUnknownKey IssueReason = "UnknownKey"
	// IssueReadFailed is a failure to read the ConfigMaps at all: no override
	// applies until a read succeeds.
	IssueReadFailed IssueReason = "ReadFailed"
)

// OverrideIssue is one override that is ignored, or applied with a warning.
type OverrideIssue struct {
	// ConfigMap is the ConfigMap that holds it.
	ConfigMap string
	// Key is the ConfigMap key that holds it.
	Key string
	// Entry is the entry it names, empty for an issue of the whole key.
	Entry Name
	// Reason says what is wrong.
	Reason IssueReason
	// Detail is the error behind the reason, where there is one.
	Detail string
}

// Applied reports whether the override applies despite the issue.
func (i OverrideIssue) Applied() bool { return i.Reason == IssueUnpinned }

func (i OverrideIssue) String() string {
	what := "the key " + i.Key
	if i.Entry != "" {
		what = fmt.Sprintf("the override of %s in %s", i.Entry, i.Key)
	}
	switch i.Reason {
	case IssueUnpinned:
		return what + " names no digest, so a mirror that maps digests cannot serve it"
	case IssueNoEntry:
		return what + " names no entry of the image list"
	case IssueInvalidReference:
		return what + " is not an image reference: " + i.Detail
	case IssueInvalidKey:
		return what + " is not valid YAML, so none of it applies: " + i.Detail
	case IssueInstallationEntry:
		return what + " names an entry every cluster shares, which a cluster's key cannot override"
	case IssueUnknownKey:
		return what + " is neither " + OverridesKey + " nor <namespace>.<cluster>" + clusterKeySuffix
	case IssueReadFailed:
		return "the image ConfigMaps cannot be read, so no override applies: " + i.Detail
	}
	return what + ": " + string(i.Reason)
}

// ClusterKey is the per-cluster key of a StorageCluster:
// <namespace>.<cluster>-overrides.yaml.
func ClusterKey(cluster client.ObjectKey) string {
	return cluster.Namespace + "." + cluster.Name + clusterKeySuffix
}

// ParseClusterKey reads a per-cluster key. A namespace is a DNS label and has
// no dot, so the first dot ends it, and the suffix -overrides.yaml ends the
// cluster's name.
func ParseClusterKey(key string) (client.ObjectKey, bool) {
	rest, ok := strings.CutSuffix(key, clusterKeySuffix)
	if !ok {
		return client.ObjectKey{}, false
	}
	namespace, name, ok := strings.Cut(rest, ".")
	if !ok || namespace == "" || name == "" {
		return client.ObjectKey{}, false
	}
	return client.ObjectKey{Namespace: namespace, Name: name}, true
}

// overrideFile is the format of overrides.yaml and of a per-cluster key.
type overrideFile struct {
	// WrittenBy names the deployment document that owns a key of
	// simplyblock-images. It is not an override, and the resolver ignores it.
	WrittenBy string `json:"writtenBy,omitempty"`

	// Images maps entry names to image references.
	Images map[string]string `json:"images,omitempty"`
}

// overrideSet is the overrides of both ConfigMaps, parsed and validated.
type overrideSet struct {
	installation map[Name]Reference
	clusters     map[client.ObjectKey]map[Name]Reference
	documents    map[client.ObjectKey]map[Name]Reference
	issues       []OverrideIssue
}

// parseOverrides validates the data of both ConfigMaps against the list. env,
// whose invalid values envIssues reports, stands in for overrides.yaml while
// simplyblock-image-overrides does not exist and Phase 3 has not yet run.
func parseOverrides(list *List, data OverrideData, env map[Name]Reference, envIssues []OverrideIssue) *overrideSet {
	set := &overrideSet{
		installation: map[Name]Reference{},
		clusters:     map[client.ObjectKey]map[Name]Reference{},
		documents:    map[client.ObjectKey]map[Name]Reference{},
	}
	// The variables stand in for overrides.yaml until Phase 3 first runs,
	// which defaults.yaml records. After that, deleting the ConfigMap returns
	// to the release defaults (§8.2).
	if !data.OverridesPresent && data.Images[DefaultsKey] == "" {
		maps.Copy(set.installation, env)
		set.issues = append(set.issues, envIssues...)
	}
	for _, key := range slices.Sorted(maps.Keys(data.Overrides)) {
		if key == OverridesKey {
			set.installation = set.parse(list, OverridesConfigMap, key, data.Overrides[key], false)
			continue
		}
		cluster, ok := ParseClusterKey(key)
		if !ok {
			set.issues = append(set.issues, OverrideIssue{ConfigMap: OverridesConfigMap, Key: key, Reason: IssueUnknownKey})
			continue
		}
		set.clusters[cluster] = set.parse(list, OverridesConfigMap, key, data.Overrides[key], true)
	}
	for _, key := range slices.Sorted(maps.Keys(data.Images)) {
		// defaults.yaml and resolved.yaml are the operator's records, not
		// overrides.
		cluster, ok := ParseClusterKey(key)
		if !ok {
			continue
		}
		set.documents[cluster] = set.parse(list, ImagesConfigMap, key, data.Images[key], true)
	}
	return set
}

// parse validates one key, recording an issue for each override it ignores or
// applies with a warning.
func (set *overrideSet) parse(list *List, configMap, key, raw string, perCluster bool) map[Name]Reference {
	report := func(i OverrideIssue) {
		i.ConfigMap, i.Key = configMap, key
		set.issues = append(set.issues, i)
	}
	var file overrideFile
	if err := yaml.UnmarshalStrict([]byte(raw), &file); err != nil {
		report(OverrideIssue{Reason: IssueInvalidKey, Detail: err.Error()})
		return nil
	}
	out := map[Name]Reference{}
	for _, entry := range slices.Sorted(maps.Keys(file.Images)) {
		name := Name(entry)
		e, ok := list.Images[name]
		switch {
		case !ok:
			report(OverrideIssue{Entry: name, Reason: IssueNoEntry})
			continue
		case perCluster && e.Scope != ScopeStorageCluster:
			report(OverrideIssue{Entry: name, Reason: IssueInstallationEntry})
			continue
		}
		ref, err := ParseReference(file.Images[entry])
		if err != nil {
			report(OverrideIssue{Entry: name, Reason: IssueInvalidReference, Detail: err.Error()})
			continue
		}
		if ref.Digest == "" {
			report(OverrideIssue{Entry: name, Reason: IssueUnpinned})
		}
		out[name] = ref
	}
	return out
}

// ConfigMapOverrides reads the two image ConfigMaps of the operator's
// namespace. Reader is the manager's cached client. Before its cache has
// started, as when the install's images are resolved in main, Fallback reads
// from the API server.
type ConfigMapOverrides struct {
	Reader    client.Reader
	Fallback  client.Reader
	Namespace string
}

// Read implements OverrideReader.
func (s *ConfigMapOverrides) Read(ctx context.Context) (OverrideData, error) {
	overrides, overridesVersion, err := s.get(ctx, OverridesConfigMap)
	if err != nil {
		return OverrideData{}, err
	}
	images, imagesVersion, err := s.get(ctx, ImagesConfigMap)
	if err != nil {
		return OverrideData{}, err
	}
	data := OverrideData{
		OverridesPresent: overrides != nil,
		Version:          overridesVersion + "/" + imagesVersion,
	}
	if overrides != nil {
		data.Overrides = overrides.Data
	}
	if images != nil {
		data.Images = images.Data
	}
	return data, nil
}

// get reads one ConfigMap, nil where it does not exist, with the version that
// identifies its content.
func (s *ConfigMapOverrides) get(ctx context.Context, name string) (*corev1.ConfigMap, string, error) {
	key := client.ObjectKey{Namespace: s.Namespace, Name: name}
	cm := &corev1.ConfigMap{}
	err := s.Reader.Get(ctx, key, cm)
	var notStarted *cache.ErrCacheNotStarted
	if errors.As(err, &notStarted) && s.Fallback != nil {
		err = s.Fallback.Get(ctx, key, cm)
	}
	switch {
	case apierrors.IsNotFound(err):
		return nil, "absent", nil
	case err != nil:
		return nil, "", fmt.Errorf("read ConfigMap %s: %w", key, err)
	}
	return cm, cm.ResourceVersion, nil
}

// overrides is the override set the resolver applies now, parsed again only
// when the ConfigMaps changed.
func (r *Resolver) overrides(ctx context.Context) (*overrideSet, error) {
	if r.source == nil {
		return r.envSet, nil
	}
	data, err := r.source.Read(ctx)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if data.Version != "" && data.Version == r.parsedVersion && r.parsed != nil {
		return r.parsed, nil
	}
	set := parseOverrides(r.list, data, r.envOverrides, r.envIssues)
	r.parsed, r.parsedVersion = set, data.Version
	return set, nil
}

// OverrideIssues lists every override the resolver ignores or applies with a
// warning, as the ConfigMaps stand now (§8.4). A failure to read them is one
// issue of its own.
func (r *Resolver) OverrideIssues(ctx context.Context) []OverrideIssue {
	set, err := r.overrides(ctx)
	if err != nil {
		return []OverrideIssue{{ConfigMap: OverridesConfigMap, Reason: IssueReadFailed, Detail: err.Error()}}
	}
	return slices.Clone(set.issues)
}
