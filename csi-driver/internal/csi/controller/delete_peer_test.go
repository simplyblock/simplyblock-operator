// Tests for DeleteVolume on a split control plane, for a PV whose handle names
// a volume on the other site's control plane. Ramen restores the PV on this
// site with that handle, and a fail-over here serves it from a clone on this
// site. Deleting the PV deletes the clone. Nothing on the other site's control
// plane is deleted from here: the handle's volume, or a later one in its chain,
// may be what a PV there runs on.

package controller

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/simplyblock/csi-driver/internal/clusters"
)

// splitSiteWithPeer is splitSite with the other site's control plane up and
// served by peer.
func splitSiteWithPeer(t *testing.T, local, peer *mockSBCLI) *Server {
	t.Helper()
	cs := newTestControllerServer(t, local)
	writeSecret(t,
		clusters.Config{ClusterID: siteBClusterID, ClusterEndpoint: local.URL(), ClusterSecret: sanitySecret, Local: true},
		clusters.Config{ClusterID: sanityClusterID, ClusterEndpoint: peer.URL(), ClusterSecret: sanitySecret, Peer: true},
	)
	return cs
}

func deletePeerHandle(t *testing.T, cs *Server) {
	t.Helper()
	if _, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: movedHandle}); err != nil {
		t.Fatalf("DeleteVolume: %v", err)
	}
}

// KI-34 (run 20261204-1314-ebs-splitdr, F3 then F4): WordPress moved a → b →
// a. Site-b's DeleteVolume sent the delete to site-a's control plane, which
// answered 404, and reported success. Site-b's clone stayed, and the next
// fail-over to site-b collided with its name and NVMe subsystem.
func TestDeleteVolumeOfAPeerVolumeFailedOverHereDeletesTheClone(t *testing.T) {
	local, peer := newMockSBCLI(), newMockSBCLI()
	defer local.Close()
	defer peer.Close()
	cs := splitSiteWithPeer(t, local, peer)
	failedOverVolume(local)

	deletePeerHandle(t, cs)

	if _, ok := local.volumes[movedTargetID]; ok {
		t.Error("the clone on this site was left behind")
	}
}

// The handle's own volume on the other site is never deleted from here. A
// relocate to this site that fails before the promote has no clone here, and
// the volume on the other site is the one its workload runs on.
func TestDeleteVolumeNeverDeletesTheVolumeOnThePeerControlPlane(t *testing.T) {
	local, peer := newMockSBCLI(), newMockSBCLI()
	defer local.Close()
	defer peer.Close()
	cs := splitSiteWithPeer(t, local, peer)
	peer.volumes[movedSourceID] = &mockVolume{UUID: movedSourceID, Name: "source", Size: 1 << 30}

	deletePeerHandle(t, cs)

	if _, ok := peer.volumes[movedSourceID]; !ok {
		t.Error("the volume on the other site's control plane was deleted")
	}
}

// A chain recorded here that ends on the other site's cluster ends at a volume
// this site does not own, and it is not deleted.
func TestDeleteVolumeNeverDeletesAChainEndOnThePeerControlPlane(t *testing.T) {
	local, peer := newMockSBCLI(), newMockSBCLI()
	defer local.Close()
	defer peer.Close()
	cs := splitSiteWithPeer(t, local, peer)
	local.replicationRelationship[movedSourceID] = moved(movedSourceID, movedTargetID, movedTargetID)
	peer.volumes[movedTargetID] = &mockVolume{UUID: movedTargetID, Name: "active", Size: 1 << 30}

	deletePeerHandle(t, cs)

	if _, ok := peer.volumes[movedTargetID]; !ok {
		t.Error("the active volume on the other site's control plane was deleted")
	}
}
