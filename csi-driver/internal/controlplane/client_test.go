// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// Shared test fixtures.
const (
	testPool1UUID = "7f76add2-ede2-451a-b942-3980268e444b"
	testPool1Name = "pool-one"
	testPool2UUID = "cd8cac08-dd13-46ab-853c-4495227dcdfb"
	testPool2Name = "pool-two"
	testVolUUID   = "98747845-d746-4035-9ebd-a3991c4476dd"
)

func newTestClient(transport roundTripFunc) *APIClient {
	return &APIClient{
		ClusterID:  "cluster-id",
		Credential: "cluster-secret",
		conn: &Connection{
			Endpoint: "http://api.example.com",
			HTTP:     &http.Client{Transport: transport},
		},
	}
}

// poolUUIDFromPath extracts the pool UUID from a v2 volume path of the form
// .../storage-pools/{poolUUID}/volumes/...
func poolUUIDFromPath(path string) string {
	_, after, ok := strings.Cut(path, "/storage-pools/")
	if !ok {
		return ""
	}
	uuid, _, _ := strings.Cut(after, "/")
	return uuid
}

// newFindPoolTransport returns a roundTripFunc
//
//nolint:unparam // test helper; lvolID kept for call-site readability
func newFindPoolTransport(
	pools []StoragePool,
	volumeInPool, lvolID string,
	unexpectedErrPools map[string]bool,
) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/volumes/") {
			poolUUID := poolUUIDFromPath(r.URL.Path)
			if unexpectedErrPools[poolUUID] {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Body:       io.NopCloser(strings.NewReader(`{"detail":"Internal Server Error"}`)),
					Header:     make(http.Header),
				}, nil
			}
			if poolUUID == volumeInPool {
				body, _ := json.Marshal(LvolResp{UUID: lvolID, LvolSize: 1 << 30, Status: "online"})
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(body)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader(`{"detail":"LVol ` + lvolID + ` not found"}`)),
				Header:     make(http.Header),
			}, nil
		}
		body, _ := json.Marshal(pools)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     make(http.Header),
		}, nil
	}
}

func TestDoUsesBearerAuthForAPIV2(t *testing.T) {
	var gotAuth string
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		gotAuth = r.Header.Get("Authorization")
		return jsonResponse(), nil
	})

	if _, err := client.do(context.Background(), http.MethodGet, "/api/v2/clusters/cluster-id/storage-pools/", nil); err != nil { //nolint:lll // unwrappable string/log/signature
		t.Fatalf("do: %v", err)
	}
	if gotAuth != "Bearer cluster-secret" {
		t.Fatalf("Authorization = %q, want Bearer cluster-secret", gotAuth)
	}
}

func TestDoUsesLegacyAuthOutsideAPIV2(t *testing.T) {
	var gotAuth string
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		gotAuth = r.Header.Get("Authorization")
		return jsonResponse(), nil
	})

	if _, err := client.do(context.Background(), http.MethodGet, "/lvol/lvol-id", nil); err != nil {
		t.Fatalf("do: %v", err)
	}
	if gotAuth != "cluster-id cluster-secret" {
		t.Fatalf("Authorization = %q, want cluster-id cluster-secret", gotAuth)
	}
}

func TestCloneVolumeUsesPostAndLocationHeader(t *testing.T) {
	var gotMethod string
	var gotPath string
	var gotQuery string
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		return &http.Response{
			StatusCode: http.StatusCreated,
			Body:       io.NopCloser(strings.NewReader("")),
			Header: http.Header{
				"Location": []string{"/api/v2/clusters/cluster-id/storage-pools/pool-id/volumes/clone-id/"},
			},
		}, nil
	})

	cloneID, err := client.cloneVolume(
		context.Background(),
		"pool-id",
		"source-id",
		"clone name",
		"1073741824",
		"default/my-pvc",
	)
	if err != nil {
		t.Fatalf("cloneVolume: %v", err)
	}
	if cloneID != "clone-id" {
		t.Fatalf("cloneID = %q, want clone-id", cloneID)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/api/v2/clusters/cluster-id/storage-pools/pool-id/volumes/source-id/clone" {
		t.Fatalf("path = %q", gotPath)
	}
	if !strings.Contains(gotQuery, "clone_name=clone+name") ||
		!strings.Contains(gotQuery, "new_size=1073741824") ||
		!strings.Contains(gotQuery, "pvc_name=default%2Fmy-pvc") {
		t.Fatalf("query = %q", gotQuery)
	}
}

func TestFindPoolForVolume(t *testing.T) {
	twoPools := []StoragePool{
		{Name: testPool1Name, UUID: testPool1UUID},
		{Name: testPool2Name, UUID: testPool2UUID},
	}

	tests := []struct {
		name      string
		transport roundTripFunc
		wantPool  string
		wantErr   string
	}{
		{
			name:      "found in first pool",
			transport: newFindPoolTransport(twoPools, testPool1UUID, testVolUUID, nil),
			wantPool:  testPool1UUID,
		},
		{
			name:      "found in second pool",
			transport: newFindPoolTransport(twoPools, testPool2UUID, testVolUUID, nil),
			wantPool:  testPool2UUID,
		},
		{
			name:      "not found in any pool",
			transport: newFindPoolTransport(twoPools, "", testVolUUID, nil),
			wantErr:   "not found in any pool",
		},
		{
			name: "list pools error",
			transport: func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Body:       io.NopCloser(strings.NewReader(`{"detail":"Internal Server Error"}`)),
					Header:     make(http.Header),
				}, nil
			},
			wantErr: "failed to list pools",
		},
		{
			name:      "unexpected non-404 error in pool",
			transport: newFindPoolTransport(twoPools, "", testVolUUID, map[string]bool{testPool1UUID: true}),
			wantErr:   "unexpected error searching for volume",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poolID, _, err := newTestClient(tc.transport).findPoolForVolume(context.Background(), testVolUUID)

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("findPoolForVolume() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("findPoolForVolume() unexpected error: %v", err)
			}
			if poolID != tc.wantPool {
				t.Errorf("findPoolForVolume() poolID = %q, want %q", poolID, tc.wantPool)
			}
		})
	}
}

// TestFindPoolForVolumeNotFoundIsTyped pins that a volume no pool holds is
// ErrVolumeNotFound, and that a control plane failing to answer is not: the
// node's reconnect loop searches other clusters on the first and must not on
// the second.
func TestFindPoolForVolumeNotFoundIsTyped(t *testing.T) {
	twoPools := []StoragePool{
		{Name: testPool1Name, UUID: testPool1UUID},
		{Name: testPool2Name, UUID: testPool2UUID},
	}
	_, _, err := newTestClient(newFindPoolTransport(twoPools, "", testVolUUID, nil)).
		findPoolForVolume(context.Background(), testVolUUID)
	if !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("not in any pool: error = %v, want ErrVolumeNotFound", err)
	}

	_, _, err = newTestClient(newFindPoolTransport(twoPools, "", testVolUUID, map[string]bool{testPool1UUID: true})).
		findPoolForVolume(context.Background(), testVolUUID)
	if err == nil || errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("500 from a pool: error = %v, want a non-not-found error", err)
	}

	cc := &ClusterClient{API: newTestClient(newFindPoolTransport(twoPools, "", testVolUUID, nil))}
	if _, err := cc.VolumeNodeInfo(context.Background(), testVolUUID); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("VolumeNodeInfo: error = %v, want ErrVolumeNotFound", err)
	}
	if _, err := cc.LvolConnections(context.Background(), testVolUUID, ""); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("LvolConnections: error = %v, want ErrVolumeNotFound", err)
	}
}

func TestGetPoolUUIDByName(t *testing.T) {
	pools := []StoragePool{
		{Name: testPool1Name, UUID: testPool1UUID},
		{Name: testPool2Name, UUID: testPool2UUID},
	}
	poolsJSON, _ := json.Marshal(pools)
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(poolsJSON)),
			Header:     make(http.Header),
		}, nil
	})

	tests := []struct {
		name     string
		poolName string
		wantUUID string
		wantErr  string
	}{
		{name: "found pool-one", poolName: testPool1Name, wantUUID: testPool1UUID},
		{name: "found pool-two", poolName: testPool2Name, wantUUID: testPool2UUID},
		{name: "not found", poolName: "no-such-pool", wantErr: "not found"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uuid, err := newTestClient(transport).getPoolUUIDByName(context.Background(), tc.poolName)

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("getPoolUUIDByName() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("getPoolUUIDByName() unexpected error: %v", err)
			}
			if uuid != tc.wantUUID {
				t.Errorf("getPoolUUIDByName() uuid = %q, want %q", uuid, tc.wantUUID)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		Header:     make(http.Header),
	}
}

func TestGetLvolConnectionsKeepsTheReasonOnA404(t *testing.T) {
	const reason = "Host NQN nqn.2014-08.io.simplyblock:uuid:w4 not found in allowed hosts for volume " + testVolUUID
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader(reason)),
		}, nil
	})

	_, err := client.getLvolConnections(
		context.Background(), testPool1UUID, testVolUUID, "nqn.2014-08.io.simplyblock:uuid:w4")

	if !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("err = %v, want it to satisfy ErrVolumeNotFound", err)
	}
	if !strings.Contains(err.Error(), "not found in allowed hosts") {
		t.Fatalf("err = %q, want the control plane's reason kept", err)
	}
}

// A 409 on connect is the control plane holding the volume's subsystem for a
// consistency-group move. It is its own sentinel, so the node retries it and
// never falls back to the subsystem it stashed, which the move is replacing.
func TestGetLvolConnectionsReadsA409AsASubsystemMoveHoldingTheVolume(t *testing.T) {
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusConflict,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"detail":"volume v is in subsystem nqn.src, which a consistency-group subsystem move holds"}`)),
		}, nil
	})

	_, err := client.getLvolConnections(context.Background(), testPool1UUID, testVolUUID, "w4")

	if !errors.Is(err, ErrVolumeHeldByMove) {
		t.Fatalf("err = %v, want it to satisfy ErrVolumeHeldByMove", err)
	}
	if errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("err = %v, must not read as a deleted volume", err)
	}
	if !strings.Contains(err.Error(), "subsystem move holds") {
		t.Fatalf("err = %q, want the control plane's reason kept", err)
	}
}

// A refusal that is not a 404 is never read as a deleted volume: it is passed
// through with the control plane's reason.
func TestGetLvolConnectionsPassesA403ThroughAsARefusal(t *testing.T) {
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"detail":"Host NQN w4 not found in allowed hosts for volume v"}`)),
		}, nil
	})

	_, err := client.getLvolConnections(context.Background(), testPool1UUID, testVolUUID, "w4")

	if err == nil || errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("err = %v, want a refusal that is NOT ErrVolumeNotFound", err)
	}
	if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "not found in allowed hosts") {
		t.Fatalf("err = %q, want the status and the reason", err)
	}
}

// The v2 pool list nests a DHCHAP pool's key state in dhchap_keys, null for a
// pool without DHCHAP. The key watcher reads the generation and the pending
// flag from it.
func TestListStoragePoolsReadsTheDHCHAPKeyState(t *testing.T) {
	body := `[
		{"id": "rotating", "name": "rotating", "dhchap": true,
		 "dhchap_keys": {"generation": 3, "rotation_pending": true,
		                 "rotated_at": "2023-11-14T22:13:20Z", "rotation_interval": "P30D"}},
		{"id": "settled", "name": "settled", "dhchap": true,
		 "dhchap_keys": {"generation": 1, "rotation_pending": false,
		                 "rotated_at": null, "rotation_interval": null}},
		{"id": "open", "name": "open", "dhchap": false, "dhchap_keys": null}
	]`
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     make(http.Header),
		}, nil
	})

	pools, err := newTestClient(transport).listStoragePools(context.Background())
	if err != nil {
		t.Fatalf("listStoragePools() unexpected error: %v", err)
	}
	want := map[string]*PoolDHCHAPKeys{
		"rotating": {Generation: 3, RotationPending: true},
		"settled":  {Generation: 1, RotationPending: false},
		"open":     nil,
	}
	if len(pools) != len(want) {
		t.Fatalf("listStoragePools() returned %d pools, want %d", len(pools), len(want))
	}
	for _, p := range pools {
		got, wantKeys := p.Keys(), want[p.UUID]
		switch {
		case wantKeys == nil && got != nil:
			t.Errorf("pool %s: Keys() = %+v, want nil", p.UUID, *got)
		case wantKeys != nil && got == nil:
			t.Errorf("pool %s: Keys() = nil, want %+v", p.UUID, *wantKeys)
		case wantKeys != nil && *got != *wantKeys:
			t.Errorf("pool %s: Keys() = %+v, want %+v", p.UUID, *got, *wantKeys)
		}
	}
}

// Regression: simplyblock-operator#184 — a refusal without a message field was
// returned whole, and a validation failure was re-encoded with the values it
// echoed, so a submitted secret reached the gRPC error and the PVC's events.
func TestARefusalCarriesNoSecretFromItsBody(t *testing.T) {
	for name, body := range map[string]string{
		"a validation failure": `{"detail":[{"loc":["body","secret_access_key"],"msg":"too short","input":"s3cr3t-value"}]}`,
		"no message field":     `{"secret":"s3cr3t-value","status":false}`,
		"plain text":           `refused: {'secret': 's3cr3t-value'}`,
	} {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnprocessableEntity,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})

			_, err := client.do(context.Background(), http.MethodPost, "api/v2/clusters/c/backups/", nil)

			if err == nil {
				t.Fatal("do succeeded, want the refusal")
			}
			if strings.Contains(err.Error(), "s3cr3t-value") {
				t.Errorf("the secret reached the error: %v", err)
			}
		})
	}
}

// An empty 404 still carries the status text Not Found, which the
// snapshot-blocks fallback matches on.
func TestAnEmptyRefusalReadsAsItsStatus(t *testing.T) {
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	_, err := client.do(context.Background(), http.MethodGet, "api/v2/clusters/c/", nil)

	var he *HTTPError
	if !errors.As(err, &he) || he.Message != "Not Found" {
		t.Fatalf("err = %v, want an HTTPError with the message Not Found", err)
	}
}
