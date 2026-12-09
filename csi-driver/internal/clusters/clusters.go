// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package clusters resolves a cluster ID to a connected control-plane client.
//
// It owns the driver's cluster secret (which clusters exist, where their
// control planes are, and what credential reaches them) and is the only place
// that file is read. Three call sites used to parse it independently, each with
// its own environment-variable default and its own error handling, which is how
// a cluster could be visible to one of them and not the others.
package clusters

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	atlascp "github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/errs/deferrers"
	"github.com/simplyblock/atlas/lvol"
	"k8s.io/klog"

	"github.com/simplyblock/csi-driver/internal/controlplane"
)

const (
	// secretPathEnv names the file holding the cluster secret, and
	// defaultSecretPath is where the chart mounts it.
	secretPathEnv     = "SPDKCSI_SECRET"
	defaultSecretPath = "/etc/spdkcsi-secret/secret.json"

	// apiTokenPathEnv names a file holding an API token that supersedes the
	// per-cluster cluster_secret when it is set and readable.
	apiTokenPathEnv = "SPDKCSI_API_TOKEN_PATH"
)

// Config is one cluster's entry in the driver's secret.
type Config struct {
	ClusterID       string `json:"cluster_id"`
	ClusterEndpoint string `json:"cluster_endpoint"`
	ClusterSecret   string `json:"cluster_secret"`
	// Local marks a cluster of the site this driver runs on (written by the
	// site's operator); an entry without it belongs to another site, kept so
	// that a failed-over volume's handle still resolves.
	Local bool `json:"local,omitempty"`
	// Sync and Site mark one site of a stretched, sync-replicated cluster: the
	// cluster replicates synchronously between two sites, and Site is the one
	// this driver runs on (written by the site's operator).
	Sync bool   `json:"sync,omitempty"`
	Site string `json:"site,omitempty"`
	// Peer marks a cluster on another site's control plane (written by a
	// ReplicationPair with spec.peer). A group promote of such a cluster's
	// group runs on this site's own control plane, from the copies here: the
	// other site's may be cut off, which is when a fail-over is ordered.
	Peer bool `json:"peer,omitempty"`
	// ClusterCA is the PEM CA bundle this cluster's endpoint is verified
	// against (written for a remote cluster with a private CA). When set, it
	// replaces the SB_TLS_* settings for this cluster: the endpoint is dialed as
	// written, with no client certificate.
	ClusterCA string `json:"cluster_ca,omitempty"`
}

// Info is the secret file as a whole.
type Info struct {
	Clusters []Config `json:"clusters"`
}

// ParseJSONFile decodes the JSON document in fileName into result.
func ParseJSONFile(fileName string, result interface{}) error {
	file, err := os.Open(fileName)
	if err != nil {
		return err
	}
	defer deferrers.Close(file)

	bytes, err := io.ReadAll(file)
	if err != nil {
		return err
	}

	return json.Unmarshal(bytes, result)
}

// FromEnv returns the value of environment variable env, or def when it is
// unset or empty.
func FromEnv(env, def string) string {
	s := os.Getenv(env)
	if s != "" {
		return s
	}
	return def
}

// SecretPath is the file the cluster secret is read from.
func SecretPath() string {
	return FromEnv(secretPathEnv, defaultSecretPath)
}

// Load reads the driver's cluster secret.
func Load() (Info, error) {
	var clusters Info
	if err := ParseJSONFile(SecretPath(), &clusters); err != nil {
		return Info{}, fmt.Errorf("failed to parse secret file: %w", err)
	}
	return clusters, nil
}

// FailoverClusters returns the clusters of this site's own control plane that a
// group promote of clusterID's group goes to, from the replicated copies there,
// when clusterID belongs to another control plane: its entry is a Peer, or the
// secret does not list it. It returns nil when clusterID's own control plane
// serves the promote, as with one control plane for both sites.
func FailoverClusters(clusterID string) ([]string, error) {
	info, err := Load()
	if err != nil {
		return nil, err
	}
	for _, cluster := range info.Clusters {
		if cluster.ClusterID == clusterID && !cluster.Peer {
			return nil, nil
		}
	}
	var local []string
	for _, cluster := range info.Clusters {
		if cluster.Local {
			local = append(local, cluster.ClusterID)
		}
	}
	if len(local) == 0 {
		return nil, fmt.Errorf(
			"cluster %s is on another control plane and the secret marks no cluster of this site local: %w",
			clusterID, controlplane.ErrClusterNotFound)
	}
	return local, nil
}

// Local returns the ids of the clusters the secret marks local, and whether
// the secret marks any: a secret written by an operator that predates the
// flag marks none, and callers then fall back to treating every cluster as
// local.
func Local() (map[string]bool, bool, error) {
	clusters, err := Load()
	if err != nil {
		return nil, false, err
	}
	local := map[string]bool{}
	for _, cluster := range clusters.Clusters {
		if cluster.Local {
			local[cluster.ClusterID] = true
		}
	}
	return local, len(local) > 0, nil
}

// SyncSite reports whether the secret marks clusterID as a sync cluster, and
// the site this driver runs on when it does.
func SyncSite(clusterID string) (site string, sync bool, err error) {
	clusters, err := Load()
	if err != nil {
		return "", false, err
	}
	for _, cluster := range clusters.Clusters {
		if cluster.ClusterID == clusterID {
			return cluster.Site, cluster.Sync, nil
		}
	}
	return "", false, nil
}

// List returns the ID of every cluster in the secret.
func List() ([]string, error) {
	clusters, err := Load()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(clusters.Clusters))
	for _, cluster := range clusters.Clusters {
		ids = append(ids, cluster.ClusterID)
	}
	return ids, nil
}

// Client creates a control-plane client scoped to a cluster and optionally a
// pool. poolIDOrName may be a pool UUID (used as-is), a pool name (resolved via
// the API), or empty (no pool context, so only cluster-level operations work).
func Client(ctx context.Context, clusterID, poolIDOrName string) (*controlplane.ClusterClient, error) {
	clusterConfig, credential, err := resolve(clusterID)
	if err != nil {
		return nil, err
	}

	klog.Infof("Simplyblock client created for ClusterID:%s, Endpoint:%s",
		clusterConfig.ClusterID,
		clusterConfig.ClusterEndpoint,
	)

	endpoint, transport, err := connect(clusterConfig)
	if err != nil {
		return nil, err
	}
	client := controlplane.NewClusterClientOver(clusterID, endpoint, credential, transport)

	if poolIDOrName != "" {
		poolUUID, err := resolvePoolUUID(ctx, client, poolIDOrName)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve pool %q: %w", poolIDOrName, err)
		}
		client.ScopeToPool(poolUUID)
	}

	return client, nil
}

// ReplicationClient creates the generated, atlas-lib control-plane client for
// a cluster, sharing this package's secret.json resolution and credential
// precedence with Client. It is a sibling rather than a Client return-type
// change: Client's hand-rolled controlplane.ClusterClient is what every
// existing Volume/Snapshot/Clone RPC already depends on, and only the
// Replication service (csi-addons) is built against the generated client.
func ReplicationClient(_ context.Context, clusterID string) (*atlascp.Client, error) {
	clusterConfig, credential, err := resolve(clusterID)
	if err != nil {
		return nil, err
	}
	// Share Client's TLS resolution: the endpoint scheme and the transport (CA
	// pool, server name, client certificate) come from the same place, so the
	// replication path reaches a TLS control plane exactly as every other RPC
	// does. Without this a sync-cluster DeleteVolume fails its replica-chain
	// cleanup on every call.
	endpoint, transport, err := connect(clusterConfig)
	if err != nil {
		return nil, err
	}
	return atlascp.New(atlascp.Config{Endpoint: endpoint, Token: credential, Transport: transport})
}

// connect is the endpoint and transport for a cluster: its own CA bundle when
// the entry carries one, dialing the endpoint as written, and otherwise the
// SB_TLS_* settings of the local control plane.
func connect(cfg *Config) (string, http.RoundTripper, error) {
	if cfg.ClusterCA == "" {
		return controlplane.TLSConnect(cfg.ClusterEndpoint)
	}
	transport, err := atlascp.CATransport([]byte(cfg.ClusterCA))
	if err != nil {
		return "", nil, fmt.Errorf("cluster %s: %w", cfg.ClusterID, err)
	}
	return cfg.ClusterEndpoint, transport, nil
}

// resolve looks up the named cluster's endpoint and credential in the driver's
// secret.json. It is the lookup Client and ReplicationClient share, so a
// cluster missing from the secret is invisible to neither or both, never one.
func resolve(clusterID string) (*Config, string, error) {
	clusters, err := Load()
	if err != nil {
		return nil, "", err
	}

	var clusterConfig *Config
	for _, cluster := range clusters.Clusters {
		if cluster.ClusterID == clusterID {
			clusterConfig = &cluster
			break
		}
	}

	if clusterConfig == nil {
		return nil, "", fmt.Errorf("failed to find secret for clusterID %s: %w", clusterID, controlplane.ErrClusterNotFound)
	}
	if clusterConfig.ClusterEndpoint == "" {
		return nil, "", fmt.Errorf("invalid cluster configuration for clusterID %s: missing endpoint", clusterID)
	}

	credential := credentialFor(clusterConfig)
	if credential == "" {
		return nil, "", fmt.Errorf(
			"invalid cluster configuration for clusterID %s: no cluster_secret and no API token available",
			clusterID,
		)
	}
	return clusterConfig, credential, nil
}

// credentialFor returns the bearer credential for a cluster: the API token when
// SPDKCSI_API_TOKEN_PATH is set and names a readable, non-empty file, otherwise
// the cluster_secret from the secret entry.
func credentialFor(cfg *Config) string {
	tokenPath := os.Getenv(apiTokenPathEnv)
	if tokenPath == "" {
		return cfg.ClusterSecret
	}

	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		klog.Warningf(
			"%s is set but token file %q could not be read for cluster %s: %v; falling back to cluster_secret",
			apiTokenPathEnv, tokenPath, cfg.ClusterID, err,
		)
		return cfg.ClusterSecret
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		klog.Warningf("%s is set but token file %q is empty for cluster %s; falling back to cluster_secret",
			apiTokenPathEnv, tokenPath, cfg.ClusterID)
		return cfg.ClusterSecret
	}
	klog.Infof("Using API token from file for cluster %s", cfg.ClusterID)
	return token
}

// resolvePoolUUID returns poolIDOrName as-is if it is already a UUID, otherwise
// looks up the pool UUID by name via the API.
func resolvePoolUUID(ctx context.Context, c *controlplane.ClusterClient, poolIDOrName string) (string, error) {
	if lvol.IsCanonicalUUID(poolIDOrName) {
		return poolIDOrName, nil
	}
	return c.GetPoolUUIDByName(ctx, poolIDOrName)
}
