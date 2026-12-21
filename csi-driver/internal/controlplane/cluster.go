// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// ClusterClient: the control-plane client scoped to one cluster, and
// optionally to one storage pool. It is what every caller outside this
// package holds. The endpoint methods it delegates to are in client.go.
package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/simplyblock/atlas/locks"
	"k8s.io/klog"
)

const (
	envTLSConnect = "SB_TLS_CONNECT"
	envTLSCAFile  = "SB_TLS_CERTIFICATE_AUTHORITY"
	envTLSCert    = "SB_TLS_CERTIFICATE"
	envTLSKey     = "SB_TLS_KEY"

	defaultTLSCAFile = "/etc/simplyblock/tls/ca.crt"
	defaultTLSCert   = "/etc/simplyblock/tls/tls.crt"
	defaultTLSKey    = "/etc/simplyblock/tls/tls.key"

	namespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

	// cfgRPCTimeoutSeconds bounds every control-plane HTTP request.
	cfgRPCTimeoutSeconds = 120
)

type tlsMode int

const (
	tlsDisabled tlsMode = iota
	tlsAnonymous
	tlsAuthenticated
)

func parseTLSMode(s string) (tlsMode, error) {
	switch s {
	case "", "disabled":
		return tlsDisabled, nil
	case "anonymous":
		return tlsAnonymous, nil
	case "authenticated":
		return tlsAuthenticated, nil
	default:
		return tlsDisabled, fmt.Errorf(
			"invalid %s value %q (want disabled, anonymous, or authenticated)",
			envTLSConnect,
			s,
		)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// tlsServerName returns the FQDN service name that matches the TLS certificate
// SANs (e.g., "simplyblock-webappapi.simplyblock.svc") derived from the URL host
// and the pod's own namespace. Falls back to the bare hostname on any error.
func tlsServerName(clusterIP string) string {
	// strip scheme and port to get just the hostname
	host := clusterIP
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	if i := strings.LastIndex(host, ":"); i != -1 {
		host = host[:i]
	}
	// if already a FQDN (contains a dot), use as-is
	if strings.Contains(host, ".") {
		return host
	}
	ns, err := os.ReadFile(namespaceFile)
	if err != nil {
		return host
	}
	return fmt.Sprintf("%s.%s.svc", host, strings.TrimSpace(string(ns)))
}

type ClusterClient struct {
	API    *APIClient
	poolID string // pool scope for this client, empty meaning cluster-level only

	// On a client with no pool scope, the pool each volume was last found in,
	// so a second question about the same volume (the reconnect loop asks for
	// its placement and then its connections) does not scan every pool again.
	//
	// An entry is only ever a pool of this client's cluster, so a stale one
	// cannot send a lookup to the wrong place. A volume that leaves the pool
	// (moved to another pool of this cluster, or relocated to another member of
	// a supercluster, which is another cluster) answers "not found" there, and
	// inVolumePool drops the entry and scans again. A volume this cluster no
	// longer holds then reports ErrVolumeNotFound exactly as on a fresh client,
	// and following it into the cluster that holds it now stays the caller's
	// job, with a client of that cluster.
	//
	// Entries are never evicted otherwise. That bounds the map only because
	// every ClusterClient lives for one request or one reconnect tick
	// (clusters.Client builds a new one per call). A long-lived client without a
	// pool scope would keep an entry for every volume it was ever asked about,
	// deleted ones included, and needs eviction here before it relies on this.
	mu          sync.Mutex
	volumePools map[string]string // lvolID -> pool UUID
}

func (c *ClusterClient) ClusterID() string { return c.API.ClusterID }
func (c *ClusterClient) PoolID() string    { return c.poolID }

// ScopeToPool binds this client to one storage pool, so a volume operation
// need not scan every pool to find its volume. It is set once, immediately
// after construction, by whoever resolved the pool reference.
func (c *ClusterClient) ScopeToPool(poolID string) { c.poolID = poolID }

// volumePool is where poolForVolume located a volume.
type volumePool struct {
	id string
	// record is the volume's control-plane record when locating the pool meant
	// fetching it (a pool scan); nil when the pool came from the client's scope
	// or from an earlier scan.
	record json.RawMessage
	// remembered is set when the pool came from an earlier scan, which the
	// volume may have left since.
	remembered bool
}

// poolForVolume locates lvolID. If this client is scoped to a pool, that pool
// is returned immediately. Otherwise, the pool an earlier scan found it in is
// returned, and failing that, all pools are scanned to locate the volume.
func (c *ClusterClient) poolForVolume(ctx context.Context, lvolID string) (volumePool, error) {
	if c.poolID != "" {
		return volumePool{id: c.poolID}, nil
	}

	var (
		poolID string
		ok     bool
	)
	locks.ViaLock(&c.mu, func() { poolID, ok = c.volumePools[lvolID] })
	if ok {
		return volumePool{id: poolID, remembered: true}, nil
	}

	poolID, record, err := c.API.findPoolForVolume(ctx, lvolID)
	if err != nil {
		return volumePool{}, err
	}
	locks.ViaLock(&c.mu, func() {
		if c.volumePools == nil {
			c.volumePools = map[string]string{}
		}
		c.volumePools[lvolID] = poolID
	})
	return volumePool{id: poolID, record: record}, nil
}

// inVolumePool reads something about lvolID from the pool holding it: it
// locates the pool and returns what fetch reads from there.
//
// A remembered pool that answers "not found" is forgotten and the volume
// located again, once: the volume may have moved to another pool of this
// cluster since it was remembered, and reporting ErrVolumeNotFound for a
// volume the cluster still holds would send the reconnect loop searching
// other clusters for it.
func inVolumePool[R any](
	ctx context.Context, c *ClusterClient, lvolID string, fetch func(volumePool) (R, error),
) (R, error) {
	var zero R
	pool, err := c.poolForVolume(ctx, lvolID)
	if err != nil {
		return zero, fmt.Errorf("failed to resolve pool for volume %s: %w", lvolID, err)
	}
	result, err := fetch(pool)
	if !pool.remembered || !errors.Is(err, ErrVolumeNotFound) {
		return result, err
	}

	locks.ViaLock(&c.mu, func() { delete(c.volumePools, lvolID) })
	if pool, err = c.poolForVolume(ctx, lvolID); err != nil {
		return zero, fmt.Errorf("failed to resolve pool for volume %s: %w", lvolID, err)
	}
	return fetch(pool)
}

// NewConnection builds a shared HTTP connection to a webappapi endpoint.
// TLS is configured from environment variables:
//   - SB_TLS_CONNECT: "disabled" (default), "anonymous", or "authenticated"
//   - SB_TLS_CERTIFICATE_AUTHORITY: path to CA bundle
//   - SB_TLS_CERTIFICATE / SB_TLS_KEY: client cert/key for authenticated mode
//
// The returned Connection may be shared across multiple APIClients that
// all reach the same webappapi service.
func NewConnection(endpoint string) (*Connection, error) {
	endpoint, transport, err := TLSConnect(endpoint)
	if err != nil {
		return nil, err
	}

	return &Connection{
		Endpoint: endpoint,
		HTTP:     &http.Client{Timeout: cfgRPCTimeoutSeconds * time.Second, Transport: transport},
	}, nil
}

// TLSConnect resolves the TLS mode from the environment (SB_TLS_CONNECT, the CA
// bundle, and the client keypair for authenticated mode) and returns the
// endpoint to dial and the transport to dial it with. On "disabled" it returns
// the endpoint unchanged and http.DefaultTransport. Otherwise, it upgrades the
// scheme to HTTPS and builds a transport carrying the CA pool, the server name,
// and (in authenticated mode) the client keypair.
//
// Every control-plane client the driver builds goes through it, so the
// hand-rolled client (NewConnection) and the generated replication client
// (clusters.ReplicationClient) reach a TLS control plane the same way. A client
// that set the transport but not the scheme, or the reverse, would still fail.
func TLSConnect(endpoint string) (string, http.RoundTripper, error) {
	mode, err := parseTLSMode(os.Getenv(envTLSConnect))
	if err != nil {
		return "", nil, err
	}
	if mode == tlsDisabled {
		return endpoint, http.DefaultTransport, nil
	}

	caFile := envOr(envTLSCAFile, defaultTLSCAFile)
	caData, err := os.ReadFile(caFile)
	if err != nil {
		return "", nil, fmt.Errorf("read TLS CA %s: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caData) {
		return "", nil, fmt.Errorf("no certificates parsed from TLS CA %s", caFile)
	}

	endpoint = strings.Replace(endpoint, "http://", "https://", 1)
	// TLS 1.2 floor: the endpoint is user-supplied and may sit behind a TLS 1.2-only
	// proxy. TLS 1.3 and post-quantum key exchange are still negotiated when offered.
	tlsCfg := &tls.Config{RootCAs: pool, ServerName: tlsServerName(endpoint), MinVersion: tls.VersionTLS12}

	if mode == tlsAuthenticated {
		certFile := envOr(envTLSCert, defaultTLSCert)
		keyFile := envOr(envTLSKey, defaultTLSKey)
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return "", nil, fmt.Errorf("load TLS client keypair (%s, %s): %w", certFile, keyFile, err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	return endpoint, &http.Transport{TLSClientConfig: tlsCfg}, nil
}

// NewClusterClient creates a cluster-scoped API client.
// It builds a Connection to the webappapi endpoint and binds it to the
// given cluster credentials. For clusters that share an endpoint, prefer
// building one Connection via NewConnection and constructing APIClient directly.
func NewClusterClient(clusterID, endpoint, clusterSecret string) (*ClusterClient, error) {
	conn, err := NewConnection(endpoint)
	if err != nil {
		return nil, err
	}
	return newClusterClient(clusterID, clusterSecret, conn), nil
}

// NewClusterClientOver creates a cluster-scoped API client that dials endpoint
// as written over transport. The caller resolves both, as TLSConnect does, or
// from a cluster's own CA bundle.
func NewClusterClientOver(clusterID, endpoint, clusterSecret string, transport http.RoundTripper) *ClusterClient {
	conn := &Connection{
		Endpoint: endpoint,
		HTTP:     &http.Client{Timeout: cfgRPCTimeoutSeconds * time.Second, Transport: transport},
	}
	return newClusterClient(clusterID, clusterSecret, conn)
}

func newClusterClient(clusterID, clusterSecret string, conn *Connection) *ClusterClient {
	return &ClusterClient{API: &APIClient{ClusterID: clusterID, Credential: clusterSecret, conn: conn}}
}

func (c *ClusterClient) Info() string {
	return c.API.info()
}

func (c *ClusterClient) ListStoragePools(ctx context.Context) ([]StoragePool, error) {
	return c.API.listStoragePools(ctx)
}

// VolumeInfo returns a string:string map containing information necessary
// for CSI node(initiator) to connect to this target and identify the disk.
// hostNQN is passed to the sbcli API when the volume has allowed_hosts configured.
func (c *ClusterClient) VolumeInfo(ctx context.Context, lvolID string, hostNQN string) (map[string]string, error) {
	return c.API.getVolumeInfo(ctx, c.poolID, lvolID, hostNQN)
}

func (c *ClusterClient) GetRelationship(ctx context.Context, lvolID string) (*ReplicationRelationship, error) {
	return c.API.getReplicationRelationship(ctx, lvolID)
}

// CreateLVolData is the data structure for creating a logical volume
type CreateLVolData struct {
	LvolName string `json:"name"`
	Size     string `json:"size"`
	LvsName  string `json:"pool"`

	// Every optional string below omits itself when empty, and that is load
	// bearing rather than tidiness. None of these has an empty value that means
	// anything: an unstated ceiling is no ceiling, an unstated fabric is the
	// cluster's, an unstated host is any host. The control plane says so too —
	// each one is declared with a default, or read behind a falsy check — but a
	// default only applies to a key that is absent, and a key present with ""
	// is a value somebody chose.
	//
	// What that costs is exact. The API validates the ceilings as integers, so
	// "" is a 422 and the claim never binds; "" for the fabric parses and is
	// worse, reaching add_lvol_ha to build the attribute name active_<fabric>,
	// which names nothing.
	//
	// None of it was reachable until recently. Every class the operator
	// generated carried all four ceilings as "0" and the fabric as `tcp`, because
	// v1alpha1's StorageClassParameters defaulted them on a block that was
	// always materialized. v1alpha2 made them optional, which is the first time
	// a class could state nothing and mean it.
	//
	// The numbers and booleans deliberately keep theirs: false and 0 are values
	// here, not absences, and omitempty cannot tell the two apart.
	Fabric           string `json:"fabric,omitempty"`
	Encryption       bool   `json:"encrypt"`
	MaxRWIOPS        string `json:"max_rw_iops,omitempty"`
	MaxRWmBytes      string `json:"max_rw_mbytes,omitempty"`
	MaxRmBytes       string `json:"max_r_mbytes,omitempty"`
	MaxWmBytes       string `json:"max_w_mbytes,omitempty"`
	MaxSize          string `json:"max_size,omitempty"`
	MaxNamespace     int    `json:"max_namespace_per_subsys"`
	HostID           string `json:"host_id,omitempty"`
	LvolID           string `json:"uid,omitempty"`
	Namespaced       bool   `json:"namespaced"`
	PvcName          string `json:"pvc_name,omitempty"`
	ConsistencyGroup string `json:"consistency_group,omitempty"`
	// PriorityClass is the I/O service class, by name or by the control
	// plane's number; absent is Default.
	PriorityClass string `json:"priority_class,omitempty"`
}

// CreateVolume creates a logical volume and returns volume ID
func (c *ClusterClient) CreateVolume(ctx context.Context, params *CreateLVolData) (string, error) {
	lvolID, err := c.API.createVolume(ctx, c.poolID, params)
	if err != nil {
		return "", err
	}
	klog.V(5).Infof("volume created: %s", lvolID)
	return lvolID, nil
}

// GetVolumeSize returns the size of the volume
func (c *ClusterClient) GetVolumeSize(ctx context.Context, lvolID string) (string, error) {
	lvol, err := c.API.getVolumeByUUID(ctx, c.poolID, lvolID)
	if err != nil {
		return "", err
	}

	size := strconv.FormatInt(lvol.LvolSize, 10)
	return size, err
}

// CheckVolume returns a 404 HTTPError when lvolID is gone. Unlike VolumeInfo it
// needs no host NQN, which a volume with allowed hosts requires.
func (c *ClusterClient) CheckVolume(ctx context.Context, lvolID string) error {
	volume, err := c.API.getVolumeByUUID(ctx, c.poolID, lvolID)
	if err == nil && volume.Status == "deleted" {
		return &HTTPError{Method: http.MethodGet, StatusCode: http.StatusNotFound, Message: "volume is deleted"}
	}
	return err
}

// ListVolumes returns a list of volumes
func (c *ClusterClient) ListVolumes(ctx context.Context) ([]*LvolResp, error) {
	return c.API.listVolumes(ctx, c.poolID)
}

// GetMasterLvols returns master lvols for the given pool UUID
func (c *ClusterClient) GetMasterLvols(ctx context.Context, poolUUID string) ([]MasterLvol, error) {
	return c.API.getMasterLvols(ctx, poolUUID)
}

// GetPoolUUIDByName returns the UUID of the pool with the given name
func (c *ClusterClient) GetPoolUUIDByName(ctx context.Context, poolName string) (string, error) {
	return c.API.getPoolUUIDByName(ctx, poolName)
}

// ResizeVolume resizes a volume
func (c *ClusterClient) ResizeVolume(ctx context.Context, lvolID string, newSize int64) error {
	return c.API.resizeVolume(ctx, c.poolID, lvolID, newSize)
}

// ListSnapshots returns a list of snapshots. When PoolID is not set, iterates all pools.
func (c *ClusterClient) ListSnapshots(ctx context.Context) ([]*SnapshotResp, error) {
	if c.poolID == "" {
		return c.API.listAllSnapshots(ctx)
	}
	return c.API.listSnapshots(ctx, c.poolID)
}

// CloneSnapshot clones a snapshot to a new volume
func (c *ClusterClient) CloneSnapshot(
	ctx context.Context,
	snapshotID, cloneName, newSize, pvcName, consistencyGroup string,
) (string, error) {
	lvolID, err := c.API.cloneSnapshot(ctx, c.poolID, snapshotID, cloneName, newSize, pvcName, consistencyGroup)
	if err != nil {
		return "", err
	}
	klog.V(5).Infof("snapshot cloned: %s", lvolID)
	return lvolID, nil
}

// CloneVolume clones a volume to a new volume
func (c *ClusterClient) CloneVolume(ctx context.Context, lvolID, cloneName, newSize, pvcName string) (string, error) {
	lvolID, err := c.API.cloneVolume(ctx, c.poolID, lvolID, cloneName, newSize, pvcName)
	if err != nil {
		return "", err
	}
	klog.V(5).Infof("snapshot cloned: %s", lvolID)
	return lvolID, nil
}

// CreateSnapshot creates a snapshot of a volume.
// Returns a 3-part CSI snapshot ID: {clusterID}:{poolID}:{snapshotUUID}
func (c *ClusterClient) CreateSnapshot(ctx context.Context, lvolID, snapshotName string) (string, error) {
	snapshotID, err := c.API.snapshot(ctx, c.poolID, lvolID, snapshotName)
	if err != nil {
		return "", err
	}
	csiID := fmt.Sprintf("%s:%s:%s", c.API.ClusterID, c.poolID, snapshotID)
	klog.V(5).Infof("snapshot created: %s", csiID)
	return csiID, nil
}

// DeleteVolume deletes a volume
func (c *ClusterClient) DeleteVolume(ctx context.Context, lvolID string) error {
	err := c.API.deleteVolume(ctx, c.poolID, lvolID)
	if err != nil {
		return err
	}
	klog.V(5).Infof("volume deleted: %s", lvolID)
	return nil
}

// DeleteSnapshot deletes a snapshot
func (c *ClusterClient) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	err := c.API.deleteSnapshot(ctx, c.poolID, snapshotID)
	if err != nil && !errors.Is(err, ErrSnapshotNotFound) {
		return err
	}
	klog.V(5).Infof("snapshot deleted: %s", snapshotID)
	return nil
}

// PublishVolume exports a volume through NVMf target
func (c *ClusterClient) PublishVolume(ctx context.Context, lvolID string) error {
	if err := c.API.publishVolume(ctx, c.poolID, lvolID); err != nil {
		return err
	}
	klog.V(5).Infof("volume published: %s", lvolID)
	return nil
}

// UnpublishVolume unexports a volume through NVMf target
func (c *ClusterClient) UnpublishVolume(ctx context.Context, lvolID string) error {
	if err := c.API.unpublishVolume(ctx, c.poolID, lvolID); err != nil {
		return err
	}
	klog.V(5).Infof("volume unpublished: %s", lvolID)
	return nil
}
