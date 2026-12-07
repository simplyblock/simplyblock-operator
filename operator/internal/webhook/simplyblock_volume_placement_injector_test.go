// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	jsonpatchapply "github.com/evanphx/json-patch/v5"
	"github.com/simplyblock/atlas/ptr"
	"github.com/simplyblock/simplyblock-operator/internal/autoplacement"
	jsonpatch "gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/simplyblock/atlas/kube"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

const placementStorageClassName = "sb-sc"

func pvcAdmissionRequest(t *testing.T, pvc *corev1.PersistentVolumeClaim) admission.Request {
	t.Helper()
	raw, err := json.Marshal(pvc)
	if err != nil {
		t.Fatalf("marshal pvc: %v", err)
	}
	return admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Object: runtime.RawExtension{Raw: raw},
		},
	}
}

func makePlacementPVC(storageClassName *string, annotations map[string]string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc1", Namespace: "default", Annotations: annotations},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: storageClassName},
	}
}

func makePlacementStorageClass(provisioner string, params map[string]string) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: placementStorageClassName},
		Provisioner: provisioner,
		Parameters:  params,
	}
}

func makePlacementCluster(autoRebalancing *simplyblockv1alpha2.VolumeAutoPlacementSettings) *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "default"},
		Spec:       simplyblockv1alpha2.StorageClusterSpec{VolumeAutoPlacement: autoRebalancing},
	}
}

// applyPVCPatches applies the RFC6902 patch set produced by Handle to the original PVC
// via a real JSON-patch library, mirroring what the K8s apiserver does — avoids having to
// guess the exact path granularity the diff library chose for the annotations map.
func applyPVCPatches(t *testing.T, pvc *corev1.PersistentVolumeClaim, patches []jsonpatch.JsonPatchOperation) *corev1.PersistentVolumeClaim {
	t.Helper()
	original, err := json.Marshal(pvc)
	if err != nil {
		t.Fatalf("marshal original pvc: %v", err)
	}
	patchBytes, err := json.Marshal(patches)
	if err != nil {
		t.Fatalf("marshal patches: %v", err)
	}
	decoded, err := jsonpatchapply.DecodePatch(patchBytes)
	if err != nil {
		t.Fatalf("decode patch: %v", err)
	}
	resultRaw, err := decoded.Apply(original)
	if err != nil {
		t.Fatalf("apply patch: %v", err)
	}
	var result corev1.PersistentVolumeClaim
	if err := json.Unmarshal(resultRaw, &result); err != nil {
		t.Fatalf("unmarshal patched pvc: %v", err)
	}
	return &result
}

// fakeWebapiServer serves a canned []webapi.StorageNodeInfo for any GET request,
// mirroring GetStorageNodes' expected response shape.
func fakeWebapiServer(t *testing.T, nodes []webapi.StorageNodeInfo) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(nodes); err != nil {
			t.Errorf("encode fake storage nodes response: %v", err)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

type promSample struct {
	ClusterUUID string
	NodeUUID    string
	ValueNS     int64
}

// fakePrometheusServer serves a canned instant-query vector result for any GET request to
// /api/v1/query, in the exact envelope prometheus/client_golang's API client expects:
// The body is a Prometheus vector response: a success status carrying a data
// object whose resultType is vector and whose result list is the samples.
func fakePrometheusServer(t *testing.T, samples []promSample) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		type metric struct {
			Cluster string `json:"cluster"`
			Node    string `json:"node"`
		}
		type result struct {
			Metric metric `json:"metric"`
			// Value is [<float unix timestamp>, "<string sample value>"] per the
			// Prometheus HTTP API instant-query format — the timestamp is a bare
			// JSON number, only the sample value itself is a quoted string.
			Value [2]any `json:"value"`
		}
		results := make([]result, 0, len(samples))
		for _, s := range samples {
			results = append(results, result{
				Metric: metric{Cluster: s.ClusterUUID, Node: s.NodeUUID},
				Value:  [2]any{1700000000, strconv.FormatInt(s.ValueNS, 10)},
			})
		}
		resp := map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "vector",
				"result":     results,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			t.Errorf("encode fake prometheus response: %v", err)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// ── Handle: skip conditions (all resolvable without any network call) ───────────

func TestSimplyblockVolumePlacementInjector_Handle_SkipConditions(t *testing.T) {
	// Auto-placement is gated on LatencyBenchmarkEnabled (its real dependency),
	// independent of the rebalancing Enabled flag.
	enabledRebalancing := &simplyblockv1alpha2.VolumeAutoPlacementSettings{
		EnableLatencyBenchmark: ptr.To(true),
		PrometheusURL:          ptr.To("http://unused:9090"),
	}

	cases := []struct {
		name    string
		pvc     *corev1.PersistentVolumeClaim
		sc      *storagev1.StorageClass
		cluster *simplyblockv1alpha2.StorageCluster
	}{
		{
			name: "selected-storage-node already set — skipped",
			pvc: makePlacementPVC(ptr.To(placementStorageClassName),
				map[string]string{kube.AnnoSelectedStorageNode: "some-node"}),
			sc:      makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": testClusterUUID}),
			cluster: makePlacementCluster(enabledRebalancing),
		},
		{
			name:    "no StorageClassName set — skipped",
			pvc:     makePlacementPVC(nil, nil),
			sc:      makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": testClusterUUID}),
			cluster: makePlacementCluster(enabledRebalancing),
		},
		{
			name:    "StorageClass not found — skipped",
			pvc:     makePlacementPVC(ptr.To("does-not-exist"), nil),
			sc:      makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": testClusterUUID}),
			cluster: makePlacementCluster(enabledRebalancing),
		},
		{
			name:    "StorageClass not simplyblock-provisioned — skipped",
			pvc:     makePlacementPVC(ptr.To(placementStorageClassName), nil),
			sc:      makePlacementStorageClass("some-other-provisioner", map[string]string{"cluster_id": testClusterUUID}),
			cluster: makePlacementCluster(enabledRebalancing),
		},
		{
			name:    "StorageClass missing cluster_id param — skipped",
			pvc:     makePlacementPVC(ptr.To(placementStorageClassName), nil),
			sc:      makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"pool_name": "pool1"}),
			cluster: makePlacementCluster(enabledRebalancing),
		},
		{
			name:    "no matching StorageCluster — skipped",
			pvc:     makePlacementPVC(ptr.To(placementStorageClassName), nil),
			sc:      makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": "00000000-0000-0000-0000-000000000000"}),
			cluster: makePlacementCluster(enabledRebalancing),
		},
		{
			name:    "VolumeMigrationSettings not configured — skipped",
			pvc:     makePlacementPVC(ptr.To(placementStorageClassName), nil),
			sc:      makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": testClusterUUID}),
			cluster: makePlacementCluster(nil),
		},
		{
			// Latency benchmarking off means auto-placement is skipped, which
			// proves placement is gated on latency measurement rather than on
			// the cluster's spec.enableVolumeAutoPlacement switch.
			name: "latency benchmarking disabled — skipped",
			pvc:  makePlacementPVC(ptr.To(placementStorageClassName), nil),
			sc:   makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": testClusterUUID}),
			cluster: makePlacementCluster(&simplyblockv1alpha2.VolumeAutoPlacementSettings{
				EnableLatencyBenchmark: ptr.To(false),
			}),
		},
		{
			name: "invalid config (missing prometheusURL) — skipped",
			pvc:  makePlacementPVC(ptr.To(placementStorageClassName), nil),
			sc:   makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": testClusterUUID}),
			cluster: makePlacementCluster(&simplyblockv1alpha2.VolumeAutoPlacementSettings{
				EnableLatencyBenchmark: ptr.To(true),
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newScheme(t)
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tc.sc, tc.cluster).
				WithStatusSubresource(tc.cluster).
				Build()

			tc.cluster.Status.UUID = testClusterUUID
			if err := c.Status().Update(context.Background(), tc.cluster); err != nil {
				t.Fatalf("set cluster status: %v", err)
			}

			h := &SimplyblockVolumePlacementInjector{Client: c}
			resp := h.Handle(context.Background(), pvcAdmissionRequest(t, tc.pvc))

			if !resp.Allowed {
				t.Errorf("Allowed = false, want true")
			}
			if len(resp.Patches) > 0 {
				t.Errorf("expected no patch, got %v", resp.Patches)
			}
		})
	}
}

// ── Handle: legacy host-id is exchanged for selected-storage-node ──

func TestSimplyblockVolumePlacementInjector_Handle_ExchangesHostID(t *testing.T) {
	for _, tc := range []struct {
		name string
		anno string
	}{
		{"host-id", kube.AnnoHostID},
		{"deprecated host-id", kube.DeprecatedAnnoHostID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The exchange short-circuits before any cluster/StorageClass lookup, so
			// no client is needed.
			pvc := makePlacementPVC(nil, map[string]string{tc.anno: "pinned-node"})
			h := &SimplyblockVolumePlacementInjector{}

			resp := h.Handle(context.Background(), pvcAdmissionRequest(t, pvc))
			if !resp.Allowed {
				t.Fatalf("Allowed = false, want true")
			}
			if len(resp.Patches) == 0 {
				t.Fatalf("expected an exchange patch, got none")
			}

			patched := applyPVCPatches(t, pvc, resp.Patches)
			if got := patched.Annotations[kube.AnnoSelectedStorageNode]; got != "pinned-node" {
				t.Errorf("selected-storage-node = %q, want pinned-node", got)
			}
			if _, ok := patched.Annotations[kube.AnnoHostID]; ok {
				t.Error("host-id should have been removed")
			}
			if _, ok := patched.Annotations[kube.DeprecatedAnnoHostID]; ok {
				t.Error("deprecated host-id should have been removed")
			}
		})
	}
}

// An existing selected-storage-node pin is not overwritten by a stray host-id;
// the host-id is still dropped.
func TestSimplyblockVolumePlacementInjector_Handle_ExchangeKeepsExistingPin(t *testing.T) {
	pvc := makePlacementPVC(nil, map[string]string{
		kube.AnnoHostID:              "from-host-id",
		kube.AnnoSelectedStorageNode: "already-pinned",
	})
	h := &SimplyblockVolumePlacementInjector{}

	resp := h.Handle(context.Background(), pvcAdmissionRequest(t, pvc))
	if !resp.Allowed {
		t.Fatalf("Allowed = false, want true")
	}
	patched := applyPVCPatches(t, pvc, resp.Patches)
	if got := patched.Annotations[kube.AnnoSelectedStorageNode]; got != "already-pinned" {
		t.Errorf("selected-storage-node = %q, want already-pinned (must not be clobbered)", got)
	}
	if _, ok := patched.Annotations[kube.AnnoHostID]; ok {
		t.Error("host-id should have been removed")
	}
}

// ── Handle: full selection path — eligibility filtering + coolest-node ranking ──

func TestSimplyblockVolumePlacementInjector_Handle_SelectsCoolestEligibleNode(t *testing.T) {
	const (
		namespace  = "default"
		baselineNS = int64(1_000_000)
	)

	promSrv := fakePrometheusServer(t, []promSample{
		{ClusterUUID: testClusterUUID, NodeUUID: "hot", ValueNS: 3_000_000},      // dev = 200%
		{ClusterUUID: testClusterUUID, NodeUUID: "cool", ValueNS: 1_100_000},     // dev = 10% — winner
		{ClusterUUID: testClusterUUID, NodeUUID: "offline", ValueNS: 500_000},    // excluded: offline
		{ClusterUUID: testClusterUUID, NodeUUID: "atcapacity", ValueNS: 500_000}, // excluded: at capacity
	})
	webSrv := fakeWebapiServer(t, []webapi.StorageNodeInfo{
		{UUID: "hot", Status: "online", Healthy: true, Lvols: 1, LvolsMax: 10},
		{UUID: "cool", Status: "online", Healthy: true, Lvols: 1, LvolsMax: 10},
		{UUID: "offline", Status: "offline", Healthy: true, Lvols: 1, LvolsMax: 10},
		{UUID: "atcapacity", Status: "online", Healthy: true, Lvols: 10, LvolsMax: 10},
	})

	cluster := makePlacementCluster(&simplyblockv1alpha2.VolumeAutoPlacementSettings{
		EnableLatencyBenchmark: ptr.To(true),
		PrometheusURL:          ptr.To(promSrv.URL),
		// This case seeds fixed per-node baselines on the CR status and varies only the
		// current (instant) Prometheus reading to produce known deviations — that is the
		// "Benchmark" baseline model, so pin the strategy to it.
		BaselineStrategy: ptr.To(simplyblockv1alpha2.BaselineStrategyBenchmark),
	})
	sc := makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": testClusterUUID})
	pvc := makePlacementPVC(ptr.To(placementStorageClassName), nil)

	scheme := newScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(sc, cluster).
		WithStatusSubresource(cluster, &simplyblockv1alpha2.StorageNode{}).
		Build()

	cluster.Status.UUID = testClusterUUID
	if err := c.Status().Update(context.Background(), cluster); err != nil {
		t.Fatalf("set cluster status: %v", err)
	}
	for _, uuid := range []string{"hot", "cool", "offline", "atcapacity"} {
		n := &simplyblockv1alpha2.StorageNode{
			ObjectMeta: metav1.ObjectMeta{Name: "node-" + uuid, Namespace: namespace},
			Status: simplyblockv1alpha2.StorageNodeStatus{
				LatencyMetrics: &simplyblockv1alpha2.NodeLatencyMetrics{NodeUUID: uuid, BaselineP50NS: baselineNS},
			},
		}
		if err := c.Create(context.Background(), n); err != nil {
			t.Fatalf("create node: %v", err)
		}
		if err := c.Status().Update(context.Background(), n); err != nil {
			t.Fatalf("set node status: %v", err)
		}
	}

	h := &SimplyblockVolumePlacementInjector{
		Client:       c,
		APIClient:    webapi.NewClient(webSrv.URL),
		NodeSelector: autoplacement.NewStorageNodeSelector(c),
	}

	resp := h.Handle(context.Background(), pvcAdmissionRequest(t, pvc))
	if !resp.Allowed {
		t.Fatalf("Allowed = false, want true")
	}
	if len(resp.Patches) == 0 {
		t.Fatalf("expected a patch, got none")
	}

	patched := applyPVCPatches(t, pvc, resp.Patches)
	if got := patched.Annotations[kube.AnnoPlacementHint]; got != "cool" {
		t.Errorf("placement-hint = %q, want %q", got, "cool")
	}
}

// ── Handle: no eligible node — allowed unmodified, real network stack exercised ──

func TestSimplyblockVolumePlacementInjector_Handle_NoEligibleNode(t *testing.T) {
	promSrv := fakePrometheusServer(t, nil)
	webSrv := fakeWebapiServer(t, []webapi.StorageNodeInfo{
		{UUID: "offline", Status: "offline", Healthy: true, Lvols: 1, LvolsMax: 10},
		{UUID: "unhealthy", Status: "online", Healthy: false, Lvols: 1, LvolsMax: 10},
	})

	cluster := makePlacementCluster(&simplyblockv1alpha2.VolumeAutoPlacementSettings{
		EnableLatencyBenchmark: ptr.To(true),
		PrometheusURL:          ptr.To(promSrv.URL),
	})
	sc := makePlacementStorageClass(utils.CSIProvisioner, map[string]string{"cluster_id": testClusterUUID})
	pvc := makePlacementPVC(ptr.To(placementStorageClassName), nil)

	scheme := newScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(sc, cluster).
		WithStatusSubresource(cluster).
		Build()

	cluster.Status.UUID = testClusterUUID
	if err := c.Status().Update(context.Background(), cluster); err != nil {
		t.Fatalf("set cluster status: %v", err)
	}

	h := &SimplyblockVolumePlacementInjector{
		Client:       c,
		APIClient:    webapi.NewClient(webSrv.URL),
		NodeSelector: autoplacement.NewStorageNodeSelector(c),
	}

	resp := h.Handle(context.Background(), pvcAdmissionRequest(t, pvc))
	if !resp.Allowed {
		t.Fatalf("Allowed = false, want true")
	}
	if len(resp.Patches) > 0 {
		t.Errorf("expected no patch, got %v", resp.Patches)
	}
}
