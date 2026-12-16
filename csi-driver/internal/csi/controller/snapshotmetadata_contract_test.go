// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The contract between the control plane's snapshot-block endpoints and the
// CSI spec's error codes. sbcli holds the other half: which condition answers
// which status (SNAPSHOT_METADATA_STATUS in
// tests/unit/web/api/v2/test_snapshot_endpoints.py). This side reads the
// statuses the endpoints document in shared/openapi.json, so a status sbcli
// adds fails here until it has a deliberate CSI code.

package controller

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/simplyblock/csi-driver/internal/controlplane"
)

// snapshotBlocksCodes is the CSI code each control plane status becomes. 409
// and 503 pass, so they are UNAVAILABLE: the CSI spec reserves
// FAILED_PRECONDITION for changed block tracking being off, which sends a
// backup tool to a full copy.
var snapshotBlocksCodes = map[int]codes.Code{
	http.StatusBadRequest:                   codes.InvalidArgument,
	http.StatusNotFound:                     codes.NotFound,
	http.StatusConflict:                     codes.Unavailable,
	http.StatusRequestedRangeNotSatisfiable: codes.OutOfRange,
	http.StatusUnprocessableEntity:          codes.InvalidArgument,
	http.StatusTooManyRequests:              codes.Unavailable,
	http.StatusBadGateway:                   codes.Internal,
	http.StatusServiceUnavailable:           codes.Unavailable,
}

func TestSnapshotBlocksStatusesMapToTheirCSICode(t *testing.T) {
	for code, want := range snapshotBlocksCodes {
		err := snapshotMetadataStatus(&controlplane.HTTPError{Method: http.MethodGet, StatusCode: code})
		if got := status.Code(err); got != want {
			t.Errorf("HTTP %d = %v, want %v", code, got, want)
		}
	}
}

func TestEveryDocumentedSnapshotBlocksStatusHasACSICode(t *testing.T) {
	raw, err := os.ReadFile("../../../../shared/openapi.json")
	if err != nil {
		t.Fatalf("read the control plane's OpenAPI spec: %v", err)
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Responses map[string]json.RawMessage `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse the control plane's OpenAPI spec: %v", err)
	}

	for _, route := range []string{"allocated-blocks", "changed-blocks"} {
		var found bool
		for path, ops := range spec.Paths {
			if !strings.HasSuffix(path, "/snapshots/{snapshot_id}/"+route) {
				continue
			}
			found = true
			for key := range ops["get"].Responses {
				code, err := strconv.Atoi(key)
				if err != nil || code < 400 {
					continue
				}
				if _, ok := snapshotBlocksCodes[code]; !ok {
					t.Errorf("%s documents HTTP %d, which has no deliberate CSI code", route, code)
				}
			}
		}
		if !found {
			t.Errorf("the spec has no %s endpoint", route)
		}
	}
}
