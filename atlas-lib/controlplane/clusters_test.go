// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/simplyblock/atlas/errs"
	"github.com/simplyblock/atlas/ptr"
)

// clusterDTOOpen is clusterDTO without its closing brace, so a test can add
// fields a newer control plane reports.
const clusterDTOOpen = `{"id":"` + testCluster + `","name":"prod","nqn":"nqn.2023-02.io.simplyblock:` + testCluster + `",` +
	`"status":"active","is_re_balancing":false,"is_shrinking":true,"block_size":512,"distr_ndcs":2,"distr_npcs":1,` +
	`"ha":true,"utilization_critical":0,"utilization_warning":0,"provisioned_capacity_critical":0,` +
	`"provisioned_capacity_warning":0,"node_affinity":false,"anti_affinity":false,"enable_failure_domain":false,` +
	`"device_mode":"nvme","inline_checksum":false,"atomic_4k":false,"secret":"s3cret","tls_enabled":true,` +
	`"max_fault_tolerance":1,"backup_enabled":false,"capacity":{"date":0,"size_free":0,"size_prov":0,` +
	`"size_total":0,"size_used":0,"size_util":0},"snode_api_service":"sb-prod-node-api",` +
	`"spdk_proxy_service":"sb-prod-spdk-proxy","spdk_proxy_tls_secret":"sb-prod-spdk-proxy-tls",` +
	`"node_label_suffix":"-kqv"`

// clusterDTO is a cluster as a control plane with the workload names reports it.
const clusterDTO = clusterDTOOpen + "}"

func prodWorkloadNames() ClusterWorkloadNames {
	return ClusterWorkloadNames{
		NodeAPIService: "sb-prod-node-api", SpdkProxyService: "sb-prod-spdk-proxy",
		SpdkProxyTLSSecret: "sb-prod-spdk-proxy-tls", NodeLabelSuffix: "-kqv",
	}
}

func TestClientCreateClusterSendsTheSpecsFieldNames(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/clusters/" {
			t.Errorf("request = %s %s, want POST /api/v2/clusters/", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode the body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(clusterDTO))
	})

	got, err := c.CreateCluster(context.Background(), CreateClusterParams{
		Name: "prod", NDCS: 2, NPCS: 1, MaxSubsys: 20, SpdkVCPUCount: 8, ClientDataNIC: "eth1",
		CRName: "prod", CRNamespace: "sb", CRPlural: "storageclusters", DeviceMode: "nvme",
		WorkloadNames: prodWorkloadNames(),
		Backup:        &ClusterBackup{Endpoint: "http://minio:9000", AccessKeyID: "AKID", SecretAccessKey: "SK"},
		KMS:           &ClusterKMS{VaultEndpoint: "https://vault:8200"},
	})
	if err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]any{
		"name": "prod", "distr_ndcs": float64(2), "distr_npcs": float64(1), "max_subsys": float64(20),
		"spdk_vcpu_count": float64(8), "client_data_nic": "eth1", "cr_namespace": "sb", "device_mode": "nvme",
		"snode_api_service": "sb-prod-node-api", "spdk_proxy_service": "sb-prod-spdk-proxy",
		"spdk_proxy_tls_secret": "sb-prod-spdk-proxy-tls", "node_label_suffix": "-kqv",
	} {
		if body[key] != want {
			t.Errorf("body[%q] = %v, want %v", key, body[key], want)
		}
	}
	backup, _ := body["backup_config"].(map[string]any)
	credentials, _ := backup["credentials"].(map[string]any)
	if backup["endpoint"] != "http://minio:9000" || credentials["access_key_id"] != "AKID" {
		t.Errorf("backup_config = %v", body["backup_config"])
	}
	kms, _ := body["kms_settings"].(map[string]any)
	if kms["base_url"] != "https://vault:8200" || kms["provider"] != "vault" {
		t.Errorf("kms_settings = %v", body["kms_settings"])
	}

	if got.ID != testCluster || got.Secret != "s3cret" || got.NDCS != 2 || got.NPCS != 1 || !got.Shrinking {
		t.Errorf("CreateCluster = %+v", got)
	}
	if got.WorkloadNames != prodWorkloadNames() {
		t.Errorf("WorkloadNames = %+v, want %+v", got.WorkloadNames, prodWorkloadNames())
	}
}

// Checksum validation and atomicity are sent when on and left out when off,
// which is the control plane's own default for both. The metadata journal is
// the other way about: the control plane journals unless told not to, so off
// has to be said.
func TestClientCreateClusterSendsTheIntegritySettings(t *testing.T) {
	for _, on := range []bool{true, false} {
		var body map[string]any
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("decode the body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(clusterDTO))
		})

		_, err := c.CreateCluster(context.Background(), CreateClusterParams{
			Name: "prod", MaxSubsys: 20, SpdkVCPUCount: 8,
			InlineChecksum: on, Atomic4K: on, MetadataJournal: on,
		})
		if err != nil {
			t.Fatal(err)
		}

		for _, key := range []string{"inline_checksum", "atomic_4k"} {
			value, sent := body[key]
			if on && value != true {
				t.Errorf("on: body[%q] = %v, want true", key, value)
			}
			if !on && sent {
				t.Errorf("off: body[%q] = %v, want it left out", key, value)
			}
		}
		if value, sent := body["md_journal"]; !sent || value != on {
			t.Errorf("body[md_journal] = %v (sent %v), want %v stated", value, sent, on)
		}
	}
}

// The control plane's refusal keeps its status and body, which is what an
// event about the refusal quotes.
func TestClientCreateClusterRefusalCarriesTheAnswer(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"detail":"a cluster of that name exists"}`))
	})

	_, err := c.CreateCluster(context.Background(), CreateClusterParams{Name: "prod", MaxSubsys: 20, SpdkVCPUCount: 8})

	var refusal *StatusError
	if !errors.As(err, &refusal) || refusal.StatusCode != http.StatusConflict {
		t.Fatalf("err = %v, want a 409 StatusError", err)
	}
	if !errors.Is(err, errs.ErrAlreadyExists) {
		t.Errorf("err = %v, want ErrAlreadyExists", err)
	}
}

func TestClientSetClusterBackupConfigSendsTheLocation(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/api/v2/clusters/"+testCluster+"/" {
			t.Errorf("request = %s %s, want PUT /api/v2/clusters/%s/", r.Method, r.URL.Path, testCluster)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode the body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	_, err := c.SetClusterBackupConfig(context.Background(), testCluster, ClusterBackup{
		Endpoint: "http://minio:9000", BucketName: "backups", AccessKeyID: "AKID", SecretAccessKey: "SK",
	})
	if err != nil {
		t.Fatal(err)
	}

	backup, _ := body["backup_config"].(map[string]any)
	credentials, _ := backup["credentials"].(map[string]any)
	if backup["endpoint"] != "http://minio:9000" || backup["bucket_name"] != "backups" ||
		credentials["access_key_id"] != "AKID" {
		t.Errorf("backup_config = %v", body["backup_config"])
	}
	if _, sent := body["name"]; sent {
		t.Errorf("body[name] sent = %v, want left out", body["name"])
	}
}

// A store behind a private CA: the bundle travels as the PEM text, and a store
// without one sends no ca_bundle key, so an older control plane is not handed
// a field it would refuse.
func TestClientSetClusterBackupConfigSendsTheCABundle(t *testing.T) {
	const pem = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	for _, tc := range []struct {
		name   string
		bundle string
	}{
		{name: "with a bundle", bundle: pem},
		{name: "without one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Errorf("decode the body: %v", err)
				}
				w.WriteHeader(http.StatusNoContent)
			})

			_, err := c.SetClusterBackupConfig(context.Background(), testCluster, ClusterBackup{
				Endpoint: "https://s3.internal.example", BucketName: "backups", CABundle: tc.bundle,
			})
			if err != nil {
				t.Fatal(err)
			}

			backup, _ := body["backup_config"].(map[string]any)
			got, sent := backup["ca_bundle"]
			if tc.bundle == "" {
				if sent {
					t.Errorf("ca_bundle sent = %v, want left out", got)
				}
				return
			}
			if got != tc.bundle {
				t.Errorf("ca_bundle = %v, want the PEM", got)
			}
		})
	}
}

// The control plane answers 202 when the request starts a backup store change
// (a first store, or a different one) and 204 when it changes nothing (the
// cluster's own store, or the change already in progress). A caller that sends
// its desired store on every pass reads the difference as "this pass started
// it," and reports the change once rather than on every pass.
func TestClientSetClusterBackupConfigReportsWhetherItStartedAChange(t *testing.T) {
	for _, tc := range []struct {
		status  int
		started bool
	}{
		{http.StatusAccepted, true},
		{http.StatusNoContent, false},
	} {
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
		})

		started, err := c.SetClusterBackupConfig(context.Background(), testCluster, ClusterBackup{BucketName: "backups"})
		if err != nil {
			t.Fatalf("%d: %v", tc.status, err)
		}
		if started != tc.started {
			t.Errorf("%d: started = %v, want %v", tc.status, started, tc.started)
		}
	}
}

// The control plane answers 409 while another backup store change is in
// progress, and one that predates store changes answers it once the cluster has
// a store at all -- a state conflict either way, not a bad request -- so the
// caller tells it apart from an invalid configuration by status code alone,
// with errors.Is(err, errs.ErrAlreadyExists) rather than matching the body text.
func TestClientSetClusterBackupConfigAlreadyConfiguredIsErrAlreadyExists(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"message":"Cluster ` + testCluster + ` already has a backup configuration"}`))
	})

	_, err := c.SetClusterBackupConfig(context.Background(), testCluster, ClusterBackup{BucketName: "backups"})

	var refusal *StatusError
	if !errors.As(err, &refusal) || refusal.StatusCode != http.StatusConflict {
		t.Fatalf("err = %v, want a 409 StatusError", err)
	}
	if !errors.Is(err, errs.ErrAlreadyExists) {
		t.Errorf("err = %v, want ErrAlreadyExists", err)
	}
}

// An invalid configuration stays a 400, with no sentinel: the caller surfaces
// it verbatim rather than treating it as the benign already-configured case.
func TestClientSetClusterBackupConfigInvalidIsPlainStatusError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"bucket_name is required"}`))
	})

	_, err := c.SetClusterBackupConfig(context.Background(), testCluster, ClusterBackup{BucketName: ""})

	var refusal *StatusError
	if !errors.As(err, &refusal) || refusal.StatusCode != http.StatusBadRequest {
		t.Fatalf("err = %v, want a 400 StatusError", err)
	}
	if errors.Is(err, errs.ErrAlreadyExists) {
		t.Errorf("err = %v, want it not to match ErrAlreadyExists", err)
	}
}

// BackupConfigured is the control plane's own authoritative answer to "does
// this cluster already have a backup configuration" -- an admission webhook
// needs it to refuse a spec.backup edit before the CR is ever written, which
// is a fact CEL cannot reach and the CR's own fields cannot answer (they can
// only say the field was set, not that the control plane accepted it).
func TestClientGetClusterReadsBackupConfigured(t *testing.T) {
	for _, configured := range []bool{true, false} {
		body := `{"id":"` + testCluster + `","name":"prod","nqn":"nqn.2023-02.io.simplyblock:` + testCluster + `",` +
			`"status":"active","is_re_balancing":false,"is_shrinking":false,"block_size":512,"distr_ndcs":2,` +
			`"distr_npcs":1,"ha":true,"utilization_critical":0,"utilization_warning":0,` +
			`"provisioned_capacity_critical":0,"provisioned_capacity_warning":0,"node_affinity":false,` +
			`"anti_affinity":false,"enable_failure_domain":false,"device_mode":"nvme","inline_checksum":false,` +
			`"atomic_4k":false,"secret":"s3cret","tls_enabled":true,"max_fault_tolerance":1,` +
			`"backup_enabled":` + boolString(configured) + `,"capacity":{"date":0,"size_free":0,"size_prov":0,` +
			`"size_total":0,"size_used":0,"size_util":0},"snode_api_service":"sb-prod-node-api",` +
			`"spdk_proxy_service":"sb-prod-spdk-proxy","spdk_proxy_tls_secret":"sb-prod-spdk-proxy-tls",` +
			`"node_label_suffix":"-kqv"}`
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})

		got, err := c.GetCluster(context.Background(), testCluster)
		if err != nil {
			t.Fatal(err)
		}
		if got.BackupConfigured != configured {
			t.Errorf("BackupConfigured = %v, want %v", got.BackupConfigured, configured)
		}
	}
}

// BackupStoreChanging is whether a backup store change is in progress. Nil
// says the control plane predates store changes, which a caller has to tell
// apart from "not changing": such a control plane refuses any change of a store
// it already holds.
func TestClientGetClusterReadsBackupStoreChanging(t *testing.T) {
	for _, tc := range []struct {
		field string
		want  *bool
	}{
		{"", nil},
		{`,"backup_store_changing":true`, ptr.To(true)},
		{`,"backup_store_changing":false`, ptr.To(false)},
	} {
		body := `{"id":"` + testCluster + `","name":"prod","nqn":"nqn.2023-02.io.simplyblock:` + testCluster + `",` +
			`"status":"active","is_re_balancing":false,"is_shrinking":false,"block_size":512,"distr_ndcs":2,` +
			`"distr_npcs":1,"ha":true,"utilization_critical":0,"utilization_warning":0,` +
			`"provisioned_capacity_critical":0,"provisioned_capacity_warning":0,"node_affinity":false,` +
			`"anti_affinity":false,"enable_failure_domain":false,"device_mode":"nvme","inline_checksum":false,` +
			`"atomic_4k":false,"secret":"s3cret","tls_enabled":true,"max_fault_tolerance":1,` +
			`"backup_enabled":true,"capacity":{"date":0,"size_free":0,"size_prov":0,` +
			`"size_total":0,"size_used":0,"size_util":0},"snode_api_service":"sb-prod-node-api",` +
			`"spdk_proxy_service":"sb-prod-spdk-proxy","spdk_proxy_tls_secret":"sb-prod-spdk-proxy-tls",` +
			`"node_label_suffix":"-kqv"` + tc.field + `}`
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})

		got, err := c.GetCluster(context.Background(), testCluster)
		if err != nil {
			t.Fatal(err)
		}
		if (got.BackupStoreChanging == nil) != (tc.want == nil) ||
			(got.BackupStoreChanging != nil && *got.BackupStoreChanging != *tc.want) {
			t.Errorf("field %q: BackupStoreChanging = %v, want %v",
				tc.field, ptr.From(got.BackupStoreChanging, false), tc.want)
		}
	}
}

func boolString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestClientGetClusterReadsItsWorkloadNames(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(clusterDTO))
	})

	got, err := c.GetCluster(context.Background(), testCluster)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != testCluster || got.Name != "prod" || got.Status != "active" || got.MaxFaultTolerance != 1 {
		t.Errorf("GetCluster = %+v", got)
	}
	if got.WorkloadNames != prodWorkloadNames() {
		t.Errorf("WorkloadNames = %+v, want %+v", got.WorkloadNames, prodWorkloadNames())
	}
}

// A control plane that predates the workload names sends none, which reads as
// empty names rather than an error: an empty name is the constant one.
func TestClientGetClusterFromAControlPlaneWithoutWorkloadNames(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + testCluster + `","nqn":"nqn.x","status":"active","distr_ndcs":1,"distr_npcs":1}`))
	})

	got, err := c.GetCluster(context.Background(), testCluster)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkloadNames != (ClusterWorkloadNames{}) {
		t.Errorf("WorkloadNames = %+v, want none", got.WorkloadNames)
	}
}

func TestClientGetClusterRefusesABodyWithoutAnID(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"active"}`))
	})

	if _, err := c.GetCluster(context.Background(), testCluster); !errors.Is(err, errs.ErrInvalidResponse) {
		t.Errorf("err = %v, want ErrInvalidResponse", err)
	}
}

func TestClientListClusters(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[" + clusterDTO + "]"))
	})

	got, err := c.ListClusters(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "prod" || got[0].WorkloadNames != prodWorkloadNames() {
		t.Errorf("ListClusters = %+v", got)
	}
}

func TestClientClusterCapacityIsTheNewestSample(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/clusters/"+testCluster+"/capacity" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"date":10,"size_total":100,"size_used":10,"size_prov":50},` +
			`{"date":30,"size_total":300,"size_used":30,"size_prov":150},` +
			`{"date":20,"size_total":200,"size_used":20,"size_prov":100}]`))
	})

	got, err := c.ClusterCapacity(context.Background(), testCluster)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.TotalBytes != 300 || got.UsedBytes != 30 || got.ProvisionedBytes != 150 {
		t.Errorf("ClusterCapacity = %+v, want the sample dated 30", got)
	}
}

func TestClientClusterCapacityWithNoSampleIsNone(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	})

	got, err := c.ClusterCapacity(context.Background(), testCluster)
	if err != nil || got != nil {
		t.Errorf("ClusterCapacity = %+v, %v, want none", got, err)
	}
}

// A single-node cluster is created without HA: it has no second node to place
// a secondary on, and the control plane's default 'ha' would make every
// volume ask for one. A cluster of several nodes leaves ha_type to the
// control plane's default.
func TestASingleNodeClusterIsCreatedWithoutHA(t *testing.T) {
	for _, tc := range []struct {
		single bool
		want   any
	}{{true, "single"}, {false, nil}} {
		var body map[string]any
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(clusterDTO))
		})

		if _, err := c.CreateCluster(context.Background(), CreateClusterParams{
			Name: "prod", MaxSubsys: 20, SpdkVCPUCount: 8, SingleNode: tc.single,
		}); err != nil {
			t.Fatal(err)
		}

		if body["ha_type"] != tc.want {
			t.Errorf("single=%v: ha_type = %v, want %v", tc.single, body["ha_type"], tc.want)
		}
	}
}

// A cluster whose devices are declared RAID-protected below simplyblock says so
// on the create, as raid_devices, which lowers the control plane's device floor
// for the stripe. Any other cluster sends no key and leaves the default.
func TestARaidProtectedClusterIsCreatedWithRaidDevices(t *testing.T) {
	for _, tc := range []struct {
		raid bool
		want any
	}{{true, true}, {false, nil}} {
		var body map[string]any
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(clusterDTO))
		})

		if _, err := c.CreateCluster(context.Background(), CreateClusterParams{
			Name: "prod", MaxSubsys: 20, SpdkVCPUCount: 8, RaidDevices: tc.raid,
		}); err != nil {
			t.Fatal(err)
		}

		if body["raid_devices"] != tc.want {
			t.Errorf("raid=%v: raid_devices = %v, want %v", tc.raid, body["raid_devices"], tc.want)
		}
	}
}

// The old synchronous replication is gone from the storage plane, so a create
// carries none of its keys, whatever else it asks for.
func TestACreateCarriesNoSyncReplicationKeys(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(clusterDTO))
	})

	params := CreateClusterParams{Name: "prod", MaxSubsys: 20, SpdkVCPUCount: 8, EnableFailureDomain: true}
	if _, err := c.CreateCluster(context.Background(), params); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sync_replication", "leader_site"} {
		if v, sent := body[key]; sent {
			t.Errorf("the create body carries %s = %v", key, v)
		}
	}
}

// Flex geometry gives every lvstore an 8 MiB cluster size and is fixed at
// create, so the create request is where it is asked for. A cluster that does
// not ask sends no key and gets the control plane's default, which is off.
func TestFlexGeometryIsAskedForAtCreate(t *testing.T) {
	for _, tc := range []struct {
		params CreateClusterParams
		want   any
	}{
		{CreateClusterParams{FlexGeometry: true}, true},
		{CreateClusterParams{}, nil},
	} {
		var body map[string]any
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(clusterDTO))
		})

		tc.params.Name, tc.params.MaxSubsys, tc.params.SpdkVCPUCount = "prod", 20, 8
		if _, err := c.CreateCluster(context.Background(), tc.params); err != nil {
			t.Fatal(err)
		}

		if body["flex_geometry"] != tc.want {
			t.Errorf("flex_geometry = %v, want %v", body["flex_geometry"], tc.want)
		}
	}
}

// A cluster's flex geometry is read back, so that adopting a cluster can be
// checked against what the adopting object states. A record without the field
// comes from a control plane that predates it, which created no flex cluster.
func TestAClusterReadsItsFlexGeometry(t *testing.T) {
	for _, tc := range []struct {
		name string
		dto  string
		want bool
	}{
		{"recorded on", clusterDTOOpen + `,"flex_geometry":true}`, true},
		{"recorded off", clusterDTOOpen + `,"flex_geometry":false}`, false},
		{"not recorded", clusterDTO, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.dto))
			})
			cluster, err := c.GetCluster(context.Background(), testCluster)
			if err != nil {
				t.Fatal(err)
			}
			if cluster.FlexGeometry != tc.want {
				t.Errorf("FlexGeometry = %v, want %v", cluster.FlexGeometry, tc.want)
			}
		})
	}
}

// A single-node seed is asked for on the create as single_node_seed, and
// leaves ha_type to the control plane's default, 'ha', which the seed
// requires: it is activated with one node in the HA shape and grown by
// expansion. Any other cluster sends no key.
func TestASeedClusterIsCreatedWithSingleNodeSeed(t *testing.T) {
	for _, tc := range []struct {
		seed bool
		want any
	}{{true, true}, {false, nil}} {
		var body map[string]any
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(clusterDTO))
		})

		if _, err := c.CreateCluster(context.Background(), CreateClusterParams{
			Name: "prod", MaxSubsys: 20, SpdkVCPUCount: 8, SingleNodeSeed: tc.seed,
		}); err != nil {
			t.Fatal(err)
		}

		if body["single_node_seed"] != tc.want {
			t.Errorf("seed=%v: single_node_seed = %v, want %v", tc.seed, body["single_node_seed"], tc.want)
		}
		if body["ha_type"] != nil {
			t.Errorf("seed=%v: ha_type = %v, want the control plane's default", tc.seed, body["ha_type"])
		}
	}
}
