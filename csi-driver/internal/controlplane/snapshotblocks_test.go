// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the snapshot block-range calls behind the CSI SnapshotMetadata
// service: the request each one makes, and what its answers decode to.

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	testSnapUUID = "0b7f4e6c-3d0c-4d8e-9a55-5f0b2b8a1c01"
	testBaseUUID = "6a1c0d2e-7b9f-4c41-8e22-1d4f3a9b7c02"
)

func blocksResponse(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

const blocksPage = `{"volume_size":83886080,"block_size":8388608,` +
	`"ranges":[{"offset":0,"length":16777216},{"offset":41943040,"length":8388608}],"next_offset":50331648}`

func TestSnapshotBlocksAllocated(t *testing.T) {
	var got *http.Request
	c := newTestClient(func(r *http.Request) (*http.Response, error) {
		got = r
		return blocksResponse(http.StatusOK, blocksPage), nil
	})

	page, err := c.snapshotBlocks(context.Background(), testPool1UUID, testSnapUUID, "", 4096, 16)
	if err != nil {
		t.Fatalf("snapshotBlocks: %v", err)
	}

	wantPath := "/api/v2/clusters/cluster-id/storage-pools/" + testPool1UUID +
		"/snapshots/" + testSnapUUID + "/allocated-blocks"
	if got.Method != http.MethodGet || got.URL.Path != wantPath {
		t.Errorf("request = %s %s, want GET %s", got.Method, got.URL.Path, wantPath)
	}
	q := got.URL.Query()
	if q.Get("starting_offset") != "4096" || q.Get("max_results") != "16" || q.Has("base_snapshot_id") {
		t.Errorf("query = %q", got.URL.RawQuery)
	}
	if page.VolumeSize != 80<<20 || page.BlockSize != 8<<20 || len(page.Ranges) != 2 ||
		page.Ranges[1] != (BlockRange{Offset: 40 << 20, Length: 8 << 20}) ||
		page.NextOffset == nil || *page.NextOffset != 48<<20 {
		t.Errorf("page = %+v", page)
	}
}

func TestSnapshotBlocksDelta(t *testing.T) {
	var got *http.Request
	c := newTestClient(func(r *http.Request) (*http.Response, error) {
		got = r
		return blocksResponse(http.StatusOK, `{"volume_size":1,"block_size":1,"ranges":[],"next_offset":null}`), nil
	})

	page, err := c.snapshotBlocks(context.Background(), testPool1UUID, testSnapUUID, testBaseUUID, 0, 0)
	if err != nil {
		t.Fatalf("snapshotBlocks: %v", err)
	}
	if !strings.HasSuffix(got.URL.Path, "/snapshots/"+testSnapUUID+"/changed-blocks") {
		t.Errorf("path = %s", got.URL.Path)
	}
	q := got.URL.Query()
	if q.Get("base_snapshot_id") != testBaseUUID || q.Get("starting_offset") != "0" {
		t.Errorf("query = %q", got.URL.RawQuery)
	}
	// A max_results of 0 leaves the page size to the control plane.
	if q.Has("max_results") {
		t.Errorf("max_results sent for 0: %q", got.URL.RawQuery)
	}
	if page.NextOffset != nil || len(page.Ranges) != 0 {
		t.Errorf("page = %+v", page)
	}
}

func TestSnapshotBlocksNotFound(t *testing.T) {
	c := newTestClient(func(*http.Request) (*http.Response, error) {
		return blocksResponse(http.StatusNotFound, `{"detail":"Snapshot not found"}`), nil
	})
	_, err := c.snapshotBlocks(context.Background(), testPool1UUID, testSnapUUID, "", 0, 0)
	if !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("err = %v, want ErrSnapshotNotFound", err)
	}
}

func TestSnapshotBlocksKeepsTheStatusOfOtherErrors(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable} {
		c := newTestClient(func(*http.Request) (*http.Response, error) {
			return blocksResponse(code, `{"detail":"no"}`), nil
		})
		_, err := c.snapshotBlocks(context.Background(), testPool1UUID, testSnapUUID, testBaseUUID, 0, 0)
		var he *HTTPError
		if !errors.As(err, &he) || he.StatusCode != code {
			t.Errorf("status %d: err = %v", code, err)
		}
	}
}

// A legacy two-part snapshot id has no pool: the snapshot is looked for in
// every pool, and a 404 from one pool moves on to the next.
func TestSnapshotBlocksWithoutPoolSearchesThePools(t *testing.T) {
	var asked []string
	c := newTestClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/storage-pools/") {
			body, _ := json.Marshal([]StoragePool{{UUID: testPool1UUID}, {UUID: testPool2UUID}})
			return blocksResponse(http.StatusOK, string(body)), nil
		}
		pool := poolUUIDFromPath(r.URL.Path)
		asked = append(asked, pool)
		if pool == testPool2UUID {
			return blocksResponse(http.StatusOK, blocksPage), nil
		}
		return blocksResponse(http.StatusNotFound, `{"detail":"Snapshot not found"}`), nil
	})

	page, err := c.snapshotBlocks(context.Background(), "", testSnapUUID, "", 0, 0)
	if err != nil {
		t.Fatalf("snapshotBlocks: %v", err)
	}
	if len(asked) != 2 || asked[1] != testPool2UUID || len(page.Ranges) != 2 {
		t.Errorf("asked = %v, page = %+v", asked, page)
	}
}

func TestSnapshotBlocksWithoutPoolNotFoundAnywhere(t *testing.T) {
	c := newTestClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/storage-pools/") {
			body, _ := json.Marshal([]StoragePool{{UUID: testPool1UUID}})
			return blocksResponse(http.StatusOK, string(body)), nil
		}
		return blocksResponse(http.StatusNotFound, `{"detail":"Snapshot not found"}`), nil
	})
	_, err := c.snapshotBlocks(context.Background(), "", testSnapUUID, "", 0, 0)
	if !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("err = %v, want ErrSnapshotNotFound", err)
	}
}

// A control plane older than the endpoints answers FastAPI's bare 404 for
// the route. That is not a missing snapshot: a backup tool would read
// NotFound as the snapshot having been deleted.
func TestSnapshotBlocksRouteMissingIsUnsupported(t *testing.T) {
	c := newTestClient(func(*http.Request) (*http.Response, error) {
		return blocksResponse(http.StatusNotFound, `{"detail":"Not Found"}`), nil
	})
	_, err := c.snapshotBlocks(context.Background(), testPool1UUID, testSnapUUID, testBaseUUID, 0, 0)
	if !errors.Is(err, ErrSnapshotMetadataUnsupported) {
		t.Fatalf("err = %v, want ErrSnapshotMetadataUnsupported", err)
	}
}

// Without a pool, the first pool that answers for the route settles it: an
// old control plane lacks the route in every pool.
func TestSnapshotBlocksWithoutPoolStopsOnAMissingRoute(t *testing.T) {
	var asked int
	c := newTestClient(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/storage-pools/") {
			body, _ := json.Marshal([]StoragePool{{UUID: testPool1UUID}, {UUID: testPool2UUID}})
			return blocksResponse(http.StatusOK, string(body)), nil
		}
		asked++
		return blocksResponse(http.StatusNotFound, `{"detail":"Not Found"}`), nil
	})
	_, err := c.snapshotBlocks(context.Background(), "", testSnapUUID, "", 0, 0)
	if !errors.Is(err, ErrSnapshotMetadataUnsupported) || asked != 1 {
		t.Fatalf("err = %v after %d pools, want ErrSnapshotMetadataUnsupported after 1", err, asked)
	}
}
