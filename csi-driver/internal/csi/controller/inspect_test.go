// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestControllerGetVolumeEchoesTheRequestedID pins what the CSI spec requires
// of ControllerGetVolume: the volume it returns is identified by the volume_id
// it was asked about, which is the handle, not the lvol UUID inside it.
//
// The identifier used to change shape between the two paths, the full handle
// when the lookup failed and the bare lvol UUID when it succeeded, so a caller
// correlating the response against its own request matched on failure and not
// on success.
func TestControllerGetVolumeEchoesTheRequestedID(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	cs := newTestControllerServer(t, mock)

	created, err := cs.CreateVolume(context.Background(), basicCreateVolumeRequest("echo-id"))
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	handle := created.GetVolume().GetVolumeId()

	got, err := cs.ControllerGetVolume(context.Background(), &csi.ControllerGetVolumeRequest{VolumeId: handle})
	if err != nil {
		t.Fatalf("ControllerGetVolume: %v", err)
	}
	if id := got.GetVolume().GetVolumeId(); id != handle {
		t.Errorf("ControllerGetVolume returned volume id %q, want the handle it was asked about, %q", id, handle)
	}
}

// TestControllerGetVolumeEchoesTheRequestedIDWhenAbnormal pins the same thing
// on the path where the volume cannot be read, so that the two agree.
func TestControllerGetVolumeEchoesTheRequestedIDWhenAbnormal(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	cs := newTestControllerServer(t, mock)

	handle := fmt.Sprintf("%s:%s:%s", sanityClusterID, sanityPoolUUID, "22222222-2222-2222-2222-222222222222")

	got, err := cs.ControllerGetVolume(context.Background(), &csi.ControllerGetVolumeRequest{VolumeId: handle})
	if err != nil {
		t.Fatalf("ControllerGetVolume: %v", err)
	}
	if id := got.GetVolume().GetVolumeId(); id != handle {
		t.Errorf("ControllerGetVolume returned volume id %q, want %q", id, handle)
	}
}

// Regression: 2026-12-17-dhchap-volume-health — a volume with allowed hosts,
// which every volume of a DHCHAP pool is, was reported abnormal by the health
// monitor while it served I/O, and its capabilities could not be validated.
// Both asked for its connection details without a host NQN, which the control
// plane refuses with a 400.
func TestAVolumeWithAllowedHostsIsInspectedWithoutAHostNQN(t *testing.T) {
	ctx := context.Background()
	mock := newMockSBCLI()
	defer mock.Close()
	cs := newTestControllerServer(t, mock)
	handle := createInspectedVolume(t, cs, mock, func(v *mockVolume) { v.RestrictsHosts = true })

	got, err := cs.ControllerGetVolume(ctx, &csi.ControllerGetVolumeRequest{VolumeId: handle})
	if err != nil {
		t.Fatalf("ControllerGetVolume: %v", err)
	}
	if c := got.GetStatus().GetVolumeCondition(); c.GetAbnormal() {
		t.Errorf("a healthy volume is reported abnormal: %s", c.GetMessage())
	}

	validated, err := cs.ValidateVolumeCapabilities(ctx, singleWriterValidation(handle))
	if err != nil {
		t.Fatalf("ValidateVolumeCapabilities: %v", err)
	}
	if validated.GetConfirmed() == nil {
		t.Error("the capabilities of the volume were not confirmed")
	}
}

// TestADeletedVolumeIsGone covers a volume whose record the control plane still
// serves after deleting it: abnormal to the health monitor, NotFound to a
// capability check.
func TestADeletedVolumeIsGone(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	cs := newTestControllerServer(t, mock)
	handle := createInspectedVolume(t, cs, mock, func(v *mockVolume) { v.Status = "deleted" })

	got, err := cs.ControllerGetVolume(context.Background(), &csi.ControllerGetVolumeRequest{VolumeId: handle})
	if err != nil {
		t.Fatalf("ControllerGetVolume: %v", err)
	}
	if !got.GetStatus().GetVolumeCondition().GetAbnormal() {
		t.Error("a deleted volume is reported healthy")
	}

	_, err = cs.ValidateVolumeCapabilities(context.Background(), singleWriterValidation(handle))
	if status.Code(err) != codes.NotFound {
		t.Errorf("ValidateVolumeCapabilities of a deleted volume = %v, want NotFound", err)
	}
}

// singleWriterValidation asks whether the volume can be attached to one node.
func singleWriterValidation(handle string) *csi.ValidateVolumeCapabilitiesRequest {
	return &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId: handle,
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
	}
}

// createInspectedVolume creates a volume, applies change to the control
// plane's record of it, and returns its handle.
func createInspectedVolume(t *testing.T, cs *Server, mock *mockSBCLI, change func(*mockVolume)) string {
	t.Helper()
	created, err := cs.CreateVolume(context.Background(), basicCreateVolumeRequest("inspected"))
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	for _, v := range mock.volumes {
		change(v)
	}
	return created.GetVolume().GetVolumeId()
}
