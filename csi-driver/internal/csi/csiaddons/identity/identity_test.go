// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"context"
	"testing"

	"github.com/csi-addons/spec/lib/go/identity"
)

func TestGetIdentity(t *testing.T) {
	s := New("test.csi.simplyblock.io", "v1.2.3")
	resp, err := s.GetIdentity(context.Background(), &identity.GetIdentityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Name != "test.csi.simplyblock.io" || resp.VendorVersion != "v1.2.3" {
		t.Errorf("GetIdentity = %+v", resp)
	}
}

func TestGetCapabilitiesAdvertisesVolumeReplication(t *testing.T) {
	s := New("test.csi.simplyblock.io", "v1.2.3")
	resp, err := s.GetCapabilities(context.Background(), &identity.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var sawVolumeReplication, sawControllerService bool
	for _, c := range resp.Capabilities {
		if vr := c.GetVolumeReplication(); vr != nil && vr.Type == identity.Capability_VolumeReplication_VOLUME_REPLICATION {
			sawVolumeReplication = true
		}
		if svc := c.GetService(); svc != nil && svc.Type == identity.Capability_Service_CONTROLLER_SERVICE {
			sawControllerService = true
		}
	}
	if !sawVolumeReplication {
		t.Error("capabilities do not advertise VOLUME_REPLICATION")
	}
	if !sawControllerService {
		t.Error("capabilities do not advertise CONTROLLER_SERVICE")
	}
}

func TestGetCapabilitiesAdvertisesVolumeGroup(t *testing.T) {
	s := New("test.csi.simplyblock.io", "v1.2.3")
	resp, err := s.GetCapabilities(context.Background(), &identity.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var sawVolumeGroup, sawDoNotDeleteVolumes bool
	for _, c := range resp.Capabilities {
		vg := c.GetVolumeGroup()
		if vg == nil {
			continue
		}
		switch vg.Type {
		case identity.Capability_VolumeGroup_VOLUME_GROUP:
			sawVolumeGroup = true
		case identity.Capability_VolumeGroup_DO_NOT_ALLOW_VG_TO_DELETE_VOLUMES:
			sawDoNotDeleteVolumes = true
		}
	}
	if !sawVolumeGroup {
		t.Error("capabilities do not advertise VOLUME_GROUP")
	}
	// DeleteVolumeGroup dissolves the group but keeps its member volumes
	// (design §14.3), which is exactly what this capability promises.
	if !sawDoNotDeleteVolumes {
		t.Error("capabilities do not advertise DO_NOT_ALLOW_VG_TO_DELETE_VOLUMES")
	}
}

func TestProbeReportsReady(t *testing.T) {
	s := New("test.csi.simplyblock.io", "v1.2.3")
	resp, err := s.Probe(context.Background(), &identity.ProbeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// Ready left nil means "assume ready" per the spec; asserting nil pins
	// that choice rather than a stray true/false creeping in later.
	if resp.Ready != nil {
		t.Errorf("Ready = %v, want nil (assume ready)", resp.Ready)
	}
}

// Without GET_REPLICATION_DESTINATION_INFO the csi-addons v0.15 controller never
// asks for destinations, a group's VolumeGroupReplicationContent keeps empty
// destination handles, and Ramen cannot restore the group on the target
// (2026-10-03).
func TestGetCapabilitiesAdvertisesReplicationDestinationInfo(t *testing.T) {
	s := New("test.csi.simplyblock.io", "v1.2.3")
	resp, err := s.GetCapabilities(context.Background(), &identity.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range resp.Capabilities {
		if vr := c.GetVolumeReplication(); vr != nil &&
			vr.Type == identity.Capability_VolumeReplication_GET_REPLICATION_DESTINATION_INFO {
			return
		}
	}
	t.Error("capabilities do not advertise GET_REPLICATION_DESTINATION_INFO")
}

// Without NETWORK_FENCE the csi-addons controller-manager never routes a
// NetworkFence to this driver, so a Ramen failover off a lost site of a
// stretched cluster waits on a fence nothing serves (design-stretched-sync-
// replication-ramen.md §10.2).
func TestGetCapabilitiesAdvertisesNetworkFence(t *testing.T) {
	s := New("test.csi.simplyblock.io", "v1.2.3")
	resp, err := s.GetCapabilities(context.Background(), &identity.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range resp.Capabilities {
		if nf := c.GetNetworkFence(); nf != nil && nf.Type == identity.Capability_NetworkFence_NETWORK_FENCE {
			return
		}
	}
	t.Error("capabilities do not advertise NETWORK_FENCE")
}
