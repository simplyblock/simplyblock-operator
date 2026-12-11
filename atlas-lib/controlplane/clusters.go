// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The cluster calls: creating a cluster, reading one, listing them, and its
// capacity. They live here, beside the other resources' calls, so that a cluster
// is created and read through the same generated, spec-validated client as
// everything inside it, and a field the control plane renames or drops fails
// here rather than reaching the operator as a zero.

package controlplane

import (
	"context"
	"fmt"
	"net/http"

	"github.com/simplyblock/atlas/internal/cpapi"
	"github.com/simplyblock/atlas/ptr"
)

// Cluster is a simplyblock cluster as the control plane reports it.
type Cluster struct {
	ID                string
	Name              string
	NQN               string
	Secret            string
	Status            string
	Rebalancing       bool
	Shrinking         bool
	NDCS              int
	NPCS              int
	MaxFaultTolerance int
	WorkloadNames     ClusterWorkloadNames
	// SyncReplication is whether the cluster spans two sites, every write
	// landing on both before it is acknowledged.
	SyncReplication bool
	// FlexGeometry is whether the cluster was created with flex geometry, every
	// lvstore using an 8 MiB cluster whatever its scheme. False from a control
	// plane that predates the field, which created no cluster with it.
	FlexGeometry bool
	// LeaderSite is the site the cluster record names as leader; empty when
	// none is recorded.
	LeaderSite string
	// LostSite is the site recorded as out of service, empty while both are
	// in, and LostSiteState how far its drain or fence got.
	LostSite      string
	LostSiteState string
	// WriteProtectionV2 is whether every distrib of the cluster runs v2 write
	// protection. An upgraded cluster stays on v1 until SwitchWriteProtection.
	// Nil from a control plane that predates the field.
	WriteProtectionV2 *bool
	// DefaultSpdkImage and DefaultSpdkProxyImage are the images the control
	// plane starts a node with when its add or restart names none, behind the
	// cluster's image prefix. Empty from a control plane that predates them.
	DefaultSpdkImage      string
	DefaultSpdkProxyImage string
	// BackupConfigured is whether the cluster already has a backup
	// configuration. It is the control plane's own authoritative answer: a
	// StorageCluster's spec.backup says a configuration was written, not that
	// the control plane accepted it, so a caller that needs to know whether a
	// spec.backup edit would still succeed reads this instead.
	BackupConfigured bool
	// BackupStoreChanging is whether a backup store change is in progress:
	// the objects are being copied to the new store, and backups, restores,
	// and deletes wait for it. Nil from a control plane that predates store
	// changes, which refuses to change a store it already holds.
	BackupStoreChanging *bool
}

// ClusterWorkloadNames are the Services a cluster's storage nodes are reached
// through, the SPDK proxy's certificate Secret, and the suffix on a node's
// hostname. A control plane that predates them reports none, and an empty
// name means the constant one.
type ClusterWorkloadNames struct {
	NodeAPIService     string
	SpdkProxyService   string
	SpdkProxyTLSSecret string
	NodeLabelSuffix    string
}

// ClusterKMS selects where a cluster stores volume encryption keys. At most
// one of VaultEndpoint/KMIPEndpoint may be set; both empty means no external
// KMS (DEKs are held in the control plane's own FoundationDB).
type ClusterKMS struct {
	VaultEndpoint string
	KMIPEndpoint  string
}

// ClusterBackup is where a cluster's backups go.
type ClusterBackup struct {
	Endpoint        string
	BucketName      string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	SnapshotBackups *bool
	WithCompression *bool
	SecondaryTarget *int
}

// CreateClusterParams are the inputs for creating a cluster. MaxSubsys and
// SpdkVCPUCount are required by the control plane, and every other zero value
// is left to its default.
type CreateClusterParams struct {
	Name                string
	CapWarn             int
	CapCrit             int
	ProvCapWarn         int
	ProvCapCrit         int
	NDCS                int
	NPCS                int
	EnableNodeAffinity  bool
	Fabric              string
	CRName              string
	CRNamespace         string
	CRPlural            string
	ClientDataNIC       string
	NvmfBasePort        int
	RPCBasePort         int
	SnodeAPIPort        int
	Backup              *ClusterBackup
	KMS                 *ClusterKMS
	EnableFailureDomain bool
	SpdkVCPUCount       int
	HugepagesMemBytes   int64
	MaxSubsys           int
	InlineChecksum      bool
	Atomic4K            bool
	// MetadataJournal journals the lvstore metadata pages against torn
	// writes, for devices that are not 4K-write atomic. It is always sent,
	// because the control plane journals unless told not to.
	MetadataJournal bool
	DeviceMode      string
	// SingleNode creates a cluster of one storage node, which is also created
	// without HA.
	SingleNode bool
	// RaidDevices declares that every data device is protected below
	// simplyblock (a hardware RAID LUN, md, or dm RAID), which lowers the
	// control plane's device floor for the stripe to ndcs+npcs.
	RaidDevices bool
	// MultiAttach creates a cluster on multi-attach array LUNs: each node's
	// LUN is presented to its secondary and tertiary as well, and taken over
	// by one of them when the node fails. It needs RaidDevices, and
	// FaultTolerance says how many node failures it tolerates (1 or 2).
	MultiAttach    bool
	FaultTolerance int
	WorkloadNames  ClusterWorkloadNames
	// SyncReplication creates a cluster whose writes land on both of its
	// sites before they are acknowledged. The backend accepts it at create
	// only.
	SyncReplication bool
	// FlexGeometry gives every lvstore of the cluster an 8 MiB cluster size (and
	// raid0 strip), whatever its erasure-coding scheme. Off, the lvstore cluster
	// is one 2 MiB page per data chunk. The backend accepts it at create only.
	FlexGeometry bool
	// LeaderSite names the creating site the leader of a sync-replicated
	// cluster; empty leaves it unset.
	LeaderSite string
}

// ClusterCapacityReading is one capacity sample of a cluster, in bytes.
type ClusterCapacityReading struct {
	TotalBytes       int64
	UsedBytes        int64
	ProvisionedBytes int64
}

// CreateCluster creates a cluster and returns it as the control plane recorded
// it, which is where a caller learns whether the workload names were kept: a
// control plane that predates them accepts the body and drops them.
func (c *Client) CreateCluster(ctx context.Context, params CreateClusterParams) (Cluster, error) {
	what := fmt.Sprintf("create cluster %q", params.Name)
	resp, err := c.api.ClustersCreateApiV2ClustersPostWithResponse(ctx, nil, clusterParamsOf(params))
	if err != nil {
		return Cluster{}, fmt.Errorf("%s: %w", what, err)
	}
	// The create endpoint answers with the full ClusterDTO, which the spec
	// leaves untyped, so it is decoded here.
	d, err := decodeBody[cpapi.ClusterDTO](what, resp.StatusCode(), resp.Body)
	if err != nil {
		return Cluster{}, err
	}
	return clusterFromDTO(d), nil
}

// SetClusterBackupConfig gives a cluster a backup store, or moves it to
// another one, and reports whether this call started that: true for a first
// store or a different one (202), whose objects the control plane then copies
// in the background, and false when nothing changed (204) -- the cluster's own
// store, or the change already in progress -- so a caller that sends its
// desired store on every pass reports a change once.
//
// Refused with 409 (surfaced as *StatusError, matching errs.ErrAlreadyExists)
// while another store change is in progress, and by a control plane that
// predates store changes once the cluster has any store; 400 if the store is
// invalid or would change how the objects already in it are read. A store
// cannot be cleared.
func (c *Client) SetClusterBackupConfig(ctx context.Context, clusterID string, backup ClusterBackup) (bool, error) {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return false, err
	}
	what := fmt.Sprintf("set backup config of cluster %s", clusterID)
	resp, err := c.api.ClustersUpdateApiV2ClustersClusterIdPutWithResponse(ctx, cluster, cpapi.UpdatableClusterParameters{
		BackupConfig: backupConfigOf(&backup),
	})
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	code := resp.StatusCode()
	if code < 200 || code >= 300 {
		return false, respError(what, code, resp.Body)
	}
	return code == http.StatusAccepted, nil
}

// GetCluster returns one cluster by id. It wraps errs.ErrNotFound when the
// cluster does not exist.
func (c *Client) GetCluster(ctx context.Context, clusterID string) (Cluster, error) {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return Cluster{}, err
	}
	resp, err := c.api.ClustersDetailApiV2ClustersClusterIdGetWithResponse(ctx, cluster, nil)
	if err != nil {
		return Cluster{}, fmt.Errorf("get cluster %s: %w", clusterID, err)
	}
	d, err := payload("cluster "+clusterID, resp.JSON200, resp.StatusCode(), resp.Body)
	if err != nil {
		return Cluster{}, err
	}
	return clusterFromDTO(*d), nil
}

// ListClusters returns every cluster of the control plane.
func (c *Client) ListClusters(ctx context.Context) ([]Cluster, error) {
	resp, err := c.api.ClustersListApiV2ClustersGetWithResponse(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list clusters: %w", err)
	}
	ds, err := payload("list clusters", resp.JSON200, resp.StatusCode(), resp.Body)
	if err != nil {
		return nil, err
	}
	out := make([]Cluster, 0, len(*ds))
	for _, d := range *ds {
		out = append(out, clusterFromDTO(d))
	}
	return out, nil
}

// ClusterCapacity returns the cluster's newest capacity sample, or nil when it
// has none. The endpoint answers with a list of dated samples, which the spec
// leaves untyped.
func (c *Client) ClusterCapacity(ctx context.Context, clusterID string) (*ClusterCapacityReading, error) {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return nil, err
	}
	resp, err := c.api.ClustersCapacityApiV2ClustersClusterIdCapacityGetWithResponse(ctx, cluster, nil)
	if err != nil {
		return nil, fmt.Errorf("get the capacity of cluster %s: %w", clusterID, err)
	}
	samples, err := decodeBody[[]cpapi.CapacityStatDTO]("capacity of cluster "+clusterID, resp.StatusCode(), resp.Body)
	if err != nil || len(samples) == 0 {
		return nil, err
	}
	newest := samples[0]
	for _, sample := range samples[1:] {
		if sample.Date > newest.Date {
			newest = sample
		}
	}
	return &ClusterCapacityReading{
		TotalBytes:       int64(newest.SizeTotal),
		UsedBytes:        int64(newest.SizeUsed),
		ProvisionedBytes: int64(newest.SizeProv),
	}, nil
}

func clusterFromDTO(d cpapi.ClusterDTO) Cluster {
	return Cluster{
		ID:                d.Id.String(),
		Name:              ptr.From(d.Name, ""),
		NQN:               d.Nqn,
		Secret:            ptr.From(d.Secret, ""),
		Status:            string(d.Status),
		Rebalancing:       d.IsReBalancing,
		Shrinking:         ptr.BoolFromOrFalse(d.IsShrinking),
		NDCS:              d.DistrNdcs,
		NPCS:              d.DistrNpcs,
		MaxFaultTolerance: d.MaxFaultTolerance,
		WorkloadNames: ClusterWorkloadNames{
			NodeAPIService:     d.SnodeApiService,
			SpdkProxyService:   d.SpdkProxyService,
			SpdkProxyTLSSecret: d.SpdkProxyTlsSecret,
			NodeLabelSuffix:    d.NodeLabelSuffix,
		},
		SyncReplication:     ptr.BoolFromOrFalse(d.SyncReplication),
		FlexGeometry:        ptr.BoolFromOrFalse(d.FlexGeometry),
		LeaderSite:          ptr.From(d.LeaderSite, ""),
		LostSite:            ptr.From(d.LostSite, ""),
		LostSiteState:       ptr.From(d.LostSiteState, ""),
		BackupConfigured:    d.BackupEnabled,
		BackupStoreChanging: d.BackupStoreChanging,

		WriteProtectionV2:     d.WriteProtectionV2,
		DefaultSpdkImage:      ptr.From(d.DefaultSpdkImage, ""),
		DefaultSpdkProxyImage: ptr.From(d.DefaultSpdkProxyImage, ""),
	}
}

// SwitchWriteProtection moves a cluster's distribs from v1 to v2 write
// protection. The control plane switches every online node at runtime and
// stores v2 for the others, so nothing has to restart. It is idempotent: a
// cluster already on v2 succeeds without anything changing. A 409 means the
// switch did not complete (no node online, or a node rejected it) and the
// cluster stays on v1, so the call is worth repeating once the nodes are back.
func (c *Client) SwitchWriteProtection(ctx context.Context, clusterID string) error {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return err
	}
	resp, err := c.api.ClustersSwitchWriteProtectionApiV2ClustersClusterIdSwitchWriteProtectionPostWithResponse(ctx, cluster)
	if err != nil {
		return fmt.Errorf("switch the write protection of cluster %s: %w", clusterID, err)
	}
	if code := resp.StatusCode(); code < 200 || code >= 300 {
		return respError("switch the write protection of cluster "+clusterID, code, resp.Body)
	}
	return nil
}

// clusterParamsOf is the create body. A zero value is left out, so the control
// plane applies its own default for it, except where that default is not the
// zero value: md_journal defaults to on, so it is always stated.
func clusterParamsOf(p CreateClusterParams) cpapi.ClusterParams {
	body := cpapi.ClusterParams{
		MaxSubsys:           p.MaxSubsys,
		SpdkVcpuCount:       p.SpdkVCPUCount,
		Name:                nonEmpty(p.Name),
		CapWarn:             nonZero(p.CapWarn),
		CapCrit:             nonZero(p.CapCrit),
		ProvCapWarn:         nonZero(p.ProvCapWarn),
		ProvCapCrit:         nonZero(p.ProvCapCrit),
		DistrNdcs:           nonZero(p.NDCS),
		DistrNpcs:           nonZero(p.NPCS),
		EnableNodeAffinity:  isTrue(p.EnableNodeAffinity),
		Fabric:              nonEmpty(p.Fabric),
		CrName:              nonEmpty(p.CRName),
		CrNamespace:         nonEmpty(p.CRNamespace),
		CrPlural:            nonEmpty(p.CRPlural),
		ClientDataNic:       nonEmpty(p.ClientDataNIC),
		NvmfBasePort:        nonZero(p.NvmfBasePort),
		RpcBasePort:         nonZero(p.RPCBasePort),
		SnodeApiPort:        nonZero(p.SnodeAPIPort),
		EnableFailureDomain: isTrue(p.EnableFailureDomain),
		HugepagesMem:        nonZero(int(p.HugepagesMemBytes)),
		InlineChecksum:      isTrue(p.InlineChecksum),
		Atomic4k:            isTrue(p.Atomic4K),
		MdJournal:           ptr.To(p.MetadataJournal),
		IsSingleNode:        isTrue(p.SingleNode),
		RaidDevices:         isTrue(p.RaidDevices),
		FlexGeometry:        isTrue(p.FlexGeometry),
		SyncReplication:     isTrue(p.SyncReplication),
		LeaderSite:          nonEmpty(p.LeaderSite),
		SnodeApiService:     nonEmpty(p.WorkloadNames.NodeAPIService),
		SpdkProxyService:    nonEmpty(p.WorkloadNames.SpdkProxyService),
		SpdkProxyTlsSecret:  nonEmpty(p.WorkloadNames.SpdkProxyTLSSecret),
		NodeLabelSuffix:     nonEmpty(p.WorkloadNames.NodeLabelSuffix),
		KmsSettings:         kmsSettingsOf(p.KMS),
		BackupConfig:        backupConfigOf(p.Backup),
	}
	if p.MultiAttach {
		body.MultiAttach = ptr.To(true)
		if p.FaultTolerance > 0 {
			body.Ftt = ptr.To(cpapi.ClusterParamsFtt(p.FaultTolerance))
		}
	}
	if p.DeviceMode != "" {
		body.DeviceMode = ptr.To(cpapi.ClusterParamsDeviceMode(p.DeviceMode))
	}
	// A single-node cluster has no second node to place a secondary on. Left
	// to the control plane's default, 'ha', every volume of it would ask for
	// one.
	if p.SingleNode {
		body.HaType = ptr.To(cpapi.ClusterParamsHaTypeSingle)
	}
	return body
}

func kmsSettingsOf(kms *ClusterKMS) *cpapi.KMSSettings {
	if kms == nil {
		return nil
	}
	settings := &cpapi.KMSSettings{}
	switch {
	case kms.VaultEndpoint != "":
		// FromVaultKMSSettings only fails if the value cannot be marshaled to
		// JSON, which a plain string-fielded struct never does. Provider must
		// be set explicitly (it is `omitempty`): the control plane's
		// kms_settings is a discriminated union and resolves the variant by
		// this field, so an absent one fails validation rather than defaulting.
		if err := settings.FromVaultKMSSettings(cpapi.VaultKMSSettings{
			BaseUrl:  kms.VaultEndpoint,
			Provider: ptr.To(cpapi.Vault),
		}); err != nil {
			panic(fmt.Sprintf("marshal VaultKMSSettings: %v", err))
		}
	case kms.KMIPEndpoint != "":
		if err := settings.FromKMIPKMSSettings(cpapi.KMIPKMSSettings{
			ServerUrl: kms.KMIPEndpoint,
			Provider:  ptr.To(cpapi.KMIPKMSSettingsProviderKmip),
		}); err != nil {
			panic(fmt.Sprintf("marshal KMIPKMSSettings: %v", err))
		}
	default:
		return nil
	}
	return settings
}

func backupConfigOf(b *ClusterBackup) *cpapi.UnresolvedBackupConfig {
	if b == nil {
		return nil
	}
	config := &cpapi.UnresolvedBackupConfig{
		Endpoint:        nonEmpty(b.Endpoint),
		BucketName:      nonEmpty(b.BucketName),
		Region:          nonEmpty(b.Region),
		SnapshotBackups: b.SnapshotBackups,
		WithCompression: b.WithCompression,
	}
	if b.AccessKeyID != "" || b.SecretAccessKey != "" {
		config.Credentials = &cpapi.S3Credentials{
			AccessKeyId:     nonEmpty(b.AccessKeyID),
			SecretAccessKey: nonEmpty(b.SecretAccessKey),
		}
	}
	if b.SecondaryTarget != nil {
		config.SecondaryTarget = ptr.To(cpapi.SecondaryTarget(*b.SecondaryTarget))
	}
	return config
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nonZero(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}

func isTrue(b bool) *bool {
	if !b {
		return nil
	}
	return &b
}
