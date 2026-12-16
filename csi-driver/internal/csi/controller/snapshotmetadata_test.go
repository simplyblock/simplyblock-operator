// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the SnapshotMetadata service: how a request becomes control-plane
// pages, how pages become stream messages, and which gRPC code each failure is.

package controller

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/simplyblock/csi-driver/internal/controlplane"
)

const (
	smCluster = "c0a8e3f2-0000-4000-8000-000000000001"
	smPool    = "c0a8e3f2-0000-4000-8000-000000000002"
	smSnap    = "c0a8e3f2-0000-4000-8000-000000000003"
	smBase    = "c0a8e3f2-0000-4000-8000-000000000004"
)

func smID(cluster, pool, snap string) string { return cluster + ":" + pool + ":" + snap }

type blocksCall struct {
	clusterID, poolID, snapshotID, baseID string
	offset                                int64
	max                                   int32
}

// fakeBlocks answers SnapshotBlocks from pages keyed by starting offset.
type fakeBlocks struct {
	clusterID, poolID string
	pages             map[int64]*controlplane.SnapshotBlocks
	err               error
	calls             *[]blocksCall
}

func (f fakeBlocks) SnapshotBlocks(
	_ context.Context, snapshotID, baseSnapshotID string, startingOffset int64, maxResults int32,
) (*controlplane.SnapshotBlocks, error) {
	*f.calls = append(*f.calls, blocksCall{f.clusterID, f.poolID, snapshotID, baseSnapshotID, startingOffset, maxResults})
	if f.err != nil {
		return nil, f.err
	}
	page, ok := f.pages[startingOffset]
	if !ok {
		return nil, errors.New("unexpected offset")
	}
	return page, nil
}

func newTestSnapshotMetadataServer(
	pages map[int64]*controlplane.SnapshotBlocks, apiErr, clientErr error,
) (*SnapshotMetadataServer, *[]blocksCall) {
	calls := &[]blocksCall{}
	s := &SnapshotMetadataServer{
		client: func(_ context.Context, clusterID, poolID string) (snapshotBlocksAPI, error) {
			if clientErr != nil {
				return nil, clientErr
			}
			return fakeBlocks{clusterID: clusterID, poolID: poolID, pages: pages, err: apiErr, calls: calls}, nil
		},
	}
	return s, calls
}

func next(n int64) *int64 { return &n }

// Two pages: the first ends at 48 MiB, the second is the last.
func twoPages(start int64) map[int64]*controlplane.SnapshotBlocks {
	return map[int64]*controlplane.SnapshotBlocks{
		start: {VolumeSize: 80 << 20, BlockSize: 8 << 20, NextOffset: next(48 << 20),
			Ranges: []controlplane.BlockRange{{Offset: 0, Length: 16 << 20}}},
		48 << 20: {VolumeSize: 80 << 20, BlockSize: 8 << 20,
			Ranges: []controlplane.BlockRange{{Offset: 56 << 20, Length: 8 << 20}}},
	}
}

type allocatedStream struct {
	grpc.ServerStream
	sent    []*csi.GetMetadataAllocatedResponse
	sendErr error
}

func (s *allocatedStream) Context() context.Context { return context.Background() }
func (s *allocatedStream) Send(r *csi.GetMetadataAllocatedResponse) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, r)
	return nil
}

type deltaStream struct {
	grpc.ServerStream
	sent []*csi.GetMetadataDeltaResponse
}

func (s *deltaStream) Context() context.Context { return context.Background() }
func (s *deltaStream) Send(r *csi.GetMetadataDeltaResponse) error {
	s.sent = append(s.sent, r)
	return nil
}

func TestGetMetadataAllocatedStreamsEveryPage(t *testing.T) {
	s, calls := newTestSnapshotMetadataServer(twoPages(0), nil, nil)
	stream := &allocatedStream{}

	err := s.GetMetadataAllocated(&csi.GetMetadataAllocatedRequest{
		SnapshotId: smID(smCluster, smPool, smSnap), MaxResults: 16,
	}, stream)
	if err != nil {
		t.Fatalf("GetMetadataAllocated: %v", err)
	}

	if len(*calls) != 2 || (*calls)[0] != (blocksCall{smCluster, smPool, smSnap, "", 0, 16}) ||
		(*calls)[1].offset != 48<<20 {
		t.Fatalf("calls = %+v", *calls)
	}
	if len(stream.sent) != 2 {
		t.Fatalf("sent %d messages, want one per page", len(stream.sent))
	}
	for _, m := range stream.sent {
		if m.GetBlockMetadataType() != csi.BlockMetadataType_VARIABLE_LENGTH || m.GetVolumeCapacityBytes() != 80<<20 {
			t.Errorf("message = %+v", m)
		}
	}
	b := stream.sent[1].GetBlockMetadata()
	if len(b) != 1 || b[0].GetByteOffset() != 56<<20 || b[0].GetSizeBytes() != 8<<20 {
		t.Errorf("second page = %+v", b)
	}
}

func TestGetMetadataAllocatedResumesFromTheStartingOffset(t *testing.T) {
	s, calls := newTestSnapshotMetadataServer(twoPages(12<<20), nil, nil)
	err := s.GetMetadataAllocated(&csi.GetMetadataAllocatedRequest{
		SnapshotId: smID(smCluster, smPool, smSnap), StartingOffset: 12 << 20,
	}, &allocatedStream{})
	if err != nil || (*calls)[0].offset != 12<<20 {
		t.Fatalf("err = %v, calls = %+v", err, *calls)
	}
}

func TestGetMetadataAllocatedClampsMaxResults(t *testing.T) {
	s, calls := newTestSnapshotMetadataServer(twoPages(0), nil, nil)
	_ = s.GetMetadataAllocated(&csi.GetMetadataAllocatedRequest{
		SnapshotId: smID(smCluster, smPool, smSnap), MaxResults: 1 << 30,
	}, &allocatedStream{})
	if (*calls)[0].max != maxSnapshotMetadataResults {
		t.Fatalf("max = %d, want %d", (*calls)[0].max, maxSnapshotMetadataResults)
	}
}

func TestGetMetadataAllocatedNothingAllocatedSendsNothing(t *testing.T) {
	s, _ := newTestSnapshotMetadataServer(map[int64]*controlplane.SnapshotBlocks{
		0: {VolumeSize: 80 << 20, BlockSize: 8 << 20},
	}, nil, nil)
	stream := &allocatedStream{}
	if err := s.GetMetadataAllocated(&csi.GetMetadataAllocatedRequest{
		SnapshotId: smID(smCluster, smPool, smSnap),
	}, stream); err != nil || len(stream.sent) != 0 {
		t.Fatalf("err = %v, sent = %+v", err, stream.sent)
	}
}

func TestGetMetadataAllocatedSendFailureEndsTheStream(t *testing.T) {
	s, calls := newTestSnapshotMetadataServer(twoPages(0), nil, nil)
	err := s.GetMetadataAllocated(&csi.GetMetadataAllocatedRequest{
		SnapshotId: smID(smCluster, smPool, smSnap),
	}, &allocatedStream{sendErr: errors.New("gone")})
	if err == nil || len(*calls) != 1 {
		t.Fatalf("err = %v, calls = %d", err, len(*calls))
	}
}

func TestGetMetadataDeltaNamesTheBase(t *testing.T) {
	s, calls := newTestSnapshotMetadataServer(twoPages(0), nil, nil)
	stream := &deltaStream{}

	err := s.GetMetadataDelta(&csi.GetMetadataDeltaRequest{
		BaseSnapshotId:   smID(smCluster, smPool, smBase),
		TargetSnapshotId: smID(smCluster, smPool, smSnap),
		MaxResults:       16,
	}, stream)
	if err != nil {
		t.Fatalf("GetMetadataDelta: %v", err)
	}
	if (*calls)[0] != (blocksCall{smCluster, smPool, smSnap, smBase, 0, 16}) {
		t.Fatalf("call = %+v", (*calls)[0])
	}
	if len(stream.sent) != 2 || stream.sent[0].GetBlockMetadataType() != csi.BlockMetadataType_VARIABLE_LENGTH {
		t.Fatalf("sent = %+v", stream.sent)
	}
}

// A legacy two-part target takes its pool from a three-part base.
func TestGetMetadataDeltaLegacyTargetUsesTheBasePool(t *testing.T) {
	s, calls := newTestSnapshotMetadataServer(twoPages(0), nil, nil)
	err := s.GetMetadataDelta(&csi.GetMetadataDeltaRequest{
		BaseSnapshotId:   smID(smCluster, smPool, smBase),
		TargetSnapshotId: smCluster + ":" + smSnap,
	}, &deltaStream{})
	if err != nil || (*calls)[0].poolID != smPool {
		t.Fatalf("err = %v, calls = %+v", err, *calls)
	}
}

func TestSnapshotMetadataErrors(t *testing.T) {
	good := smID(smCluster, smPool, smSnap)
	cases := []struct {
		name      string
		req       *csi.GetMetadataDeltaRequest
		apiErr    error
		clientErr error
		want      codes.Code
	}{
		{"no target", &csi.GetMetadataDeltaRequest{BaseSnapshotId: good}, nil, nil, codes.InvalidArgument},
		{"no base", &csi.GetMetadataDeltaRequest{TargetSnapshotId: good}, nil, nil, codes.InvalidArgument},
		{"malformed target", &csi.GetMetadataDeltaRequest{BaseSnapshotId: good, TargetSnapshotId: "x"}, nil, nil, codes.InvalidArgument},
		{"negative offset", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good, StartingOffset: -1}, nil, nil, codes.InvalidArgument},
		{"other cluster", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smPool, smPool, smBase), TargetSnapshotId: good}, nil, nil, codes.InvalidArgument},
		{"other pool", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smCluster, smBase), TargetSnapshotId: good}, nil, nil, codes.InvalidArgument},
		{"base is target", &csi.GetMetadataDeltaRequest{BaseSnapshotId: good, TargetSnapshotId: good}, nil, nil, codes.InvalidArgument},
		{"striped", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good + ":s3"}, nil, nil, codes.Unimplemented},
		{"not found", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good}, controlplane.ErrSnapshotNotFound, nil, codes.NotFound},
		{"not an ancestor", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good}, &controlplane.HTTPError{Method: "GET", StatusCode: http.StatusBadRequest}, nil, codes.InvalidArgument},
		{"being created", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good}, &controlplane.HTTPError{Method: "GET", StatusCode: http.StatusConflict}, nil, codes.FailedPrecondition},
		{"no leader", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good}, &controlplane.HTTPError{Method: "GET", StatusCode: http.StatusServiceUnavailable}, nil, codes.Unavailable},
		{"server error", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good}, &controlplane.HTTPError{Method: "GET", StatusCode: http.StatusInternalServerError}, nil, codes.Internal},
		{"unreachable", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good}, errors.New("GET: dial tcp: refused"), nil, codes.Unavailable},
		{"cluster gone", &csi.GetMetadataDeltaRequest{BaseSnapshotId: smID(smCluster, smPool, smBase), TargetSnapshotId: good}, nil, controlplane.ErrClusterNotFound, codes.NotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestSnapshotMetadataServer(twoPages(0), tc.apiErr, tc.clientErr)
			err := s.GetMetadataDelta(tc.req, &deltaStream{})
			if status.Code(err) != tc.want {
				t.Fatalf("code = %v (%v), want %v", status.Code(err), err, tc.want)
			}
		})
	}
}

func TestGetMetadataAllocatedRequiresASnapshot(t *testing.T) {
	s, _ := newTestSnapshotMetadataServer(nil, nil, nil)
	err := s.GetMetadataAllocated(&csi.GetMetadataAllocatedRequest{}, &allocatedStream{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
	}
}
