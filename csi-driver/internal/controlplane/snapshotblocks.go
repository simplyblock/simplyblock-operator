// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The snapshot block-range calls: which byte ranges of a snapshot hold data,
// and which changed since an earlier snapshot of the same volume. They back
// the CSI SnapshotMetadata service, and live apart from client.go because they
// are paged reads with a shape of their own.

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// BlockRange is one byte range of a snapshot.
type BlockRange struct {
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

// SnapshotBlocks is one page of a snapshot's allocated or changed ranges.
type SnapshotBlocks struct {
	VolumeSize int64 `json:"volume_size"`
	// BlockSize is the granularity of the ranges: the lvstore's cluster size.
	BlockSize int64        `json:"block_size"`
	Ranges    []BlockRange `json:"ranges"`
	// NextOffset is where the next page starts, and nil on the last page.
	NextOffset *int64 `json:"next_offset"`
}

// SnapshotBlocks returns one page of the byte ranges of a snapshot that hold
// data or, with a baseSnapshotID, that changed since that earlier snapshot.
// A maxResults of 0 leaves the page size to the control plane.
func (c *ClusterClient) SnapshotBlocks(
	ctx context.Context,
	snapshotID, baseSnapshotID string,
	startingOffset int64,
	maxResults int32,
) (*SnapshotBlocks, error) {
	return c.API.snapshotBlocks(ctx, c.poolID, snapshotID, baseSnapshotID, startingOffset, maxResults)
}

// snapshotBlocks asks for one page. Without a poolID (a legacy two-part
// snapshot id) the snapshot is looked for in every pool.
func (client APIClient) snapshotBlocks(
	ctx context.Context,
	poolID, snapshotID, baseSnapshotID string,
	startingOffset int64,
	maxResults int32,
) (*SnapshotBlocks, error) {
	if poolID != "" {
		return client.snapshotBlocksInPool(ctx, poolID, snapshotID, baseSnapshotID, startingOffset, maxResults)
	}

	pools, err := client.listStoragePools(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list pools while looking for snapshot %s: %w", snapshotID, err)
	}
	for _, pool := range pools {
		page, err := client.snapshotBlocksInPool(ctx, pool.UUID, snapshotID, baseSnapshotID, startingOffset, maxResults)
		if errors.Is(err, ErrSnapshotNotFound) {
			continue
		}
		// ErrSnapshotMetadataUnsupported included: the other pools are
		// served by the same control plane.
		return page, err
	}
	return nil, ErrSnapshotNotFound
}

func (client APIClient) snapshotBlocksInPool(
	ctx context.Context,
	poolID, snapshotID, baseSnapshotID string,
	startingOffset int64,
	maxResults int32,
) (*SnapshotBlocks, error) {
	query := url.Values{}
	query.Set("starting_offset", strconv.FormatInt(startingOffset, 10))
	if maxResults > 0 {
		query.Set("max_results", strconv.FormatInt(int64(maxResults), 10))
	}
	endpoint := "allocated-blocks"
	if baseSnapshotID != "" {
		endpoint = "changed-blocks"
		query.Set("base_snapshot_id", baseSnapshotID)
	}

	raw, err := client.do(ctx, http.MethodGet,
		client.v2snapshot(poolID, snapshotID)+endpoint+"?"+query.Encode(), nil)
	if err != nil {
		if routeMissing(err) {
			return nil, ErrSnapshotMetadataUnsupported
		}
		if isHTTPStatus(err, http.StatusNotFound) {
			return nil, ErrSnapshotNotFound
		}
		return nil, err
	}
	var page SnapshotBlocks
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, fmt.Errorf("failed to unmarshal snapshot %s response: %w", endpoint, err)
	}
	return &page, nil
}

// routeMissing reports the 404 FastAPI answers for a path it has no route
// for, whose detail is only the words Not Found. The control plane's own
// 404s name what is missing, for example: Snapshot <id> not found
func routeMissing(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.StatusCode == http.StatusNotFound && he.Message == "Not Found"
}
