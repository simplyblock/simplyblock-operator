// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// SFAM-2845: a pNFS claim that can never be served must leave nothing behind.
//
// A claim that never binds never gets a PV, so DeleteVolume is never called
// for it. Whatever CreateVolume allocates for such a claim has to be refused
// before it exists, or rolled back before a final error is returned.

package controller

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/simplyblock/atlas/kube"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

func pnfsCreateVolumeRequest(name string) *csi.CreateVolumeRequest {
	req := basicCreateVolumeRequest(name)
	req.VolumeCapabilities = []*csi.VolumeCapability{
		mountCapMode(pnfsFSType, csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
	}
	req.Parameters[csicommon.CSIStorageNamespaceKey] = "team-a"
	req.Parameters[csicommon.CSIStorageNameKey] = "shared"
	return req
}

// newPNFSTestServer wires the claim's PVC too: CreateVolume reads it when the
// provisioner passes the claim's name and namespace.
func newPNFSTestServer(t *testing.T, mock *mockSBCLI, registry ExportRegistry) *Server {
	t.Helper()
	cs := newTestControllerServer(t, mock)
	cs.kubeClient = fake.NewSimpleClientset(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "team-a"},
	})
	cs.exports = registry
	return cs
}

func mockVolumeCount(mock *mockSBCLI) int {
	mock.mu.Lock()
	defer mock.mu.Unlock()
	return len(mock.volumes)
}

// With no metadata server the claim is refused before anything is allocated:
// no lvol, no export.
func TestPNFSWithoutMetadataServerAllocatesNothing(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	registry := &fakeRegistry{noMDS: true}
	cs := newPNFSTestServer(t, mock, registry)

	_, err := cs.CreateVolume(context.Background(), pnfsCreateVolumeRequest("pvc-no-mds"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("code = %s (%v), want FailedPrecondition", status.Code(err), err)
	}
	if got := mockVolumeCount(mock); got != 0 {
		t.Errorf("%d volumes allocated for a claim that cannot be served, want 0", got)
	}
	if len(registry.ensured) != 0 {
		t.Errorf("exports created for a claim that cannot be served: %v", registry.ensured)
	}
}

// A degraded export is a final refusal, so the volume behind it is rolled back
// first. While the operator still finalizes the export the answer stays
// Unavailable, and the volume stays until the export is gone.
func TestDegradedPNFSExportRollsBackItsVolume(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	registry := &fakeRegistry{record: ExportRecord{Phase: "Degraded", Message: "assembly failed"}}
	cs := newPNFSTestServer(t, mock, registry)
	req := pnfsCreateVolumeRequest("pvc-degraded")

	// The export is still being torn down on its host.
	_, err := cs.CreateVolume(context.Background(), req)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("mid-rollback code = %s (%v), want Unavailable", status.Code(err), err)
	}
	if len(registry.deleted) != 1 {
		t.Fatalf("export deletions = %v, want one", registry.deleted)
	}
	if got := mockVolumeCount(mock); got != 1 {
		t.Fatalf("volume deleted before its export was gone: %d volumes, want 1", got)
	}

	// The export is gone: the retry finishes the rollback and refuses for good.
	registry.stillGone = true
	_, err = cs.CreateVolume(context.Background(), req)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("final code = %s (%v), want FailedPrecondition", status.Code(err), err)
	}
	if got := mockVolumeCount(mock); got != 0 {
		t.Errorf("%d volumes left behind a degraded export, want 0", got)
	}
}

// An export already being deleted will never become Ready; the same rollback
// applies.
func TestDeletingPNFSExportRollsBackItsVolume(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	cs := newPNFSTestServer(t, mock, &fakeRegistry{
		record: ExportRecord{Phase: "Pending", Deleting: true}, stillGone: true,
	})

	_, err := cs.CreateVolume(context.Background(), pnfsCreateVolumeRequest("pvc-deleting"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("code = %s (%v), want FailedPrecondition", status.Code(err), err)
	}
	if got := mockVolumeCount(mock); got != 0 {
		t.Errorf("%d volumes left behind a deleted export, want 0", got)
	}
}

// A pending export with a metadata server configured is still in progress:
// nothing is rolled back.
func TestPendingPNFSExportKeepsItsVolume(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	registry := &fakeRegistry{record: ExportRecord{Phase: "Pending"}}
	cs := newPNFSTestServer(t, mock, registry)

	_, err := cs.CreateVolume(context.Background(), pnfsCreateVolumeRequest("pvc-pending"))
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %s (%v), want Unavailable", status.Code(err), err)
	}
	if len(registry.deleted) != 0 || mockVolumeCount(mock) != 1 {
		t.Errorf("a pending export was rolled back: deleted=%v volumes=%d",
			registry.deleted, mockVolumeCount(mock))
	}
}

// Regression: 2026-11-18-pnfs-rhel95-no-nvme-eui (lab cluster 111). A pod on a
// node whose NFS client cannot open the layout's device sends every byte
// through the metadata server, so a pNFS volume is pinned to the nodes that
// can, as a VDO volume is to the nodes that can run VDO.
func TestAPNFSVolumeIsPinnedToNodesWhoseClientCanOpenItsDevice(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	cs := newPNFSTestServer(t, mock, &fakeRegistry{
		record: ExportRecord{Phase: "Ready", ServiceAddress: "10.0.0.9"},
	})

	resp, err := cs.CreateVolume(context.Background(), pnfsCreateVolumeRequest("pvc-pinned"))
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	topology := resp.GetVolume().GetAccessibleTopology()
	if len(topology) == 0 {
		t.Fatal("no accessible topology, want the pnfs-client-capable segment")
	}
	for _, segment := range topology {
		if got := segment.GetSegments()[kube.LabelPNFSClientCapable]; got != vdoCapableTrue {
			t.Errorf("segment %v has %s=%q, want true", segment.GetSegments(), kube.LabelPNFSClientCapable, got)
		}
	}
}

// The pin joins the backing volume's topology rather than replacing it: every
// segment keeps what it required, such as a zone, and also requires the label.
// The backing topology is not modified, because the backing volume's own
// response still carries it.
func TestThePNFSPinJoinsEveryBackingSegment(t *testing.T) {
	backing := []*csi.Topology{
		{Segments: map[string]string{"topology.kubernetes.io/zone": "zone-a"}},
		{Segments: map[string]string{"topology.kubernetes.io/zone": "zone-b", kube.LabelVDOCapable: vdoCapableTrue}},
	}
	got := pnfsClientTopology(backing)
	if len(got) != len(backing) {
		t.Fatalf("got %d segments, want %d", len(got), len(backing))
	}
	for i, segment := range got {
		for key, value := range backing[i].GetSegments() {
			if segment.GetSegments()[key] != value {
				t.Errorf("segment %d lost %s=%s: %v", i, key, value, segment.GetSegments())
			}
		}
		if segment.GetSegments()[kube.LabelPNFSClientCapable] != vdoCapableTrue {
			t.Errorf("segment %d does not require %s=true: %v", i, kube.LabelPNFSClientCapable, segment.GetSegments())
		}
	}
	for i, segment := range backing {
		if _, added := segment.GetSegments()[kube.LabelPNFSClientCapable]; added {
			t.Errorf("backing segment %d was modified: %v", i, segment.GetSegments())
		}
	}
}
