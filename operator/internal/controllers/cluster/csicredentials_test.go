// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"testing"

	atlascp "github.com/simplyblock/atlas/controlplane"
)

func entryIDs(c CSICredentials) map[string]CSIClusterEntry {
	out := map[string]CSIClusterEntry{}
	for _, e := range c.Clusters {
		out[e.ClusterID] = e
	}
	return out
}

func TestMergeCSICredentialsRegistersEveryClusterOfTheControlPlane(t *testing.T) {
	// Site A's operator manages cluster A; the control plane also runs
	// cluster B (site B). A volume failed over from B to A arrives under a
	// PV whose handle names B: the driver on A must reach B's cluster too.
	creds := CSICredentials{}
	own := CSIClusterEntry{ClusterID: "A", ClusterEndpoint: "http://cp:5000", ClusterSecret: "sa", Local: true}
	peers := []atlascp.Cluster{{ID: "A", Secret: "sa"}, {ID: "B", Secret: "sb"}}
	mergeCSICredentials(&creds, own, peers, true, nil)
	got := entryIDs(creds)
	if len(got) != 2 || !got["A"].Local || got["B"].Local || got["B"].ClusterSecret != "sb" || got["B"].ClusterEndpoint != "http://cp:5000" {
		t.Fatalf("entries %+v", creds.Clusters)
	}
}

func TestMergeCSICredentialsKeepsAnotherLocalEntryAndPrunesStaleForeignOnes(t *testing.T) {
	creds := CSICredentials{Clusters: []CSIClusterEntry{
		{ClusterID: "A2", ClusterEndpoint: "http://cp:5000", ClusterSecret: "sa2", Local: true}, // another operator here
		{ClusterID: "OLD", ClusterEndpoint: "http://cp:5000", ClusterSecret: "x"},               // a cluster since removed
		{ClusterID: "B", ClusterEndpoint: "http://cp:5000", ClusterSecret: "kept"},
	}}
	own := CSIClusterEntry{ClusterID: "A", ClusterEndpoint: "http://cp:5000", ClusterSecret: "sa", Local: true}
	// The list withholds B's secret: the recorded one stays.
	peers := []atlascp.Cluster{{ID: "A"}, {ID: "A2"}, {ID: "B"}}
	mergeCSICredentials(&creds, own, peers, true, nil)
	got := entryIDs(creds)
	if _, stale := got["OLD"]; stale {
		t.Fatal("a cluster the control plane no longer lists stays registered")
	}
	if !got["A2"].Local || got["A2"].ClusterSecret != "sa2" {
		t.Fatalf("the other operator's local entry changed: %+v", got["A2"])
	}
	if got["B"].Local || got["B"].ClusterSecret != "kept" {
		t.Fatalf("B: %+v", got["B"])
	}
	if !got["A"].Local {
		t.Fatalf("own: %+v", got["A"])
	}
}

func TestMergeCSICredentialsWithoutTheListOnlyWritesTheOwnEntry(t *testing.T) {
	creds := CSICredentials{Clusters: []CSIClusterEntry{{ClusterID: "B", ClusterSecret: "sb"}}}
	own := CSIClusterEntry{ClusterID: "A", ClusterSecret: "sa", Local: true}
	mergeCSICredentials(&creds, own, nil, false, nil)
	got := entryIDs(creds)
	if len(got) != 2 || got["B"].ClusterSecret != "sb" || !got["A"].Local {
		t.Fatalf("entries %+v", creds.Clusters)
	}
}

func TestMergeCSICredentialsKeepsAPeerEntryItsControlPlaneDoesNotList(t *testing.T) {
	// Control-plane split: site A's control plane lists only cluster A; a
	// ReplicationPair registered B through B's own control plane.
	creds := CSICredentials{Clusters: []CSIClusterEntry{
		{ClusterID: "B", ClusterEndpoint: "http://10.70.3.21:15000", ClusterSecret: "sb", Peer: true},
	}}
	own := CSIClusterEntry{ClusterID: "A", ClusterEndpoint: "http://cp:5000", ClusterSecret: "sa", Local: true}
	mergeCSICredentials(&creds, own, []atlascp.Cluster{{ID: "A", Secret: "sa"}}, true, nil)
	got := entryIDs(creds)
	if b, ok := got["B"]; !ok || !b.Peer || b.ClusterEndpoint != "http://10.70.3.21:15000" || b.ClusterSecret != "sb" {
		t.Fatalf("the peer entry was pruned or changed: %+v", creds.Clusters)
	}
}

// A peer prune leaves an entry whose cluster a SimplyblockDriver declares in
// spec.remoteClusters, although the local control plane does not list it.
func TestMergeKeepsTheEntriesOfRemoteClusters(t *testing.T) {
	const remoteID = "7c1e5b0a-2f4d-4c8e-9a61-0d3b5e7f1a22"
	creds := CSICredentials{Clusters: []CSIClusterEntry{
		{ClusterID: remoteID, ClusterEndpoint: "https://eu.example.com", ClusterSecret: "remote-secret"},
	}}
	own := CSIClusterEntry{ClusterID: "own", ClusterEndpoint: "http://local", ClusterSecret: "s", Local: true}

	mergeCSICredentials(&creds, own, nil, true, map[string]bool{remoteID: true})

	for _, e := range creds.Clusters {
		if e.ClusterID == remoteID {
			if e.ClusterEndpoint != "https://eu.example.com" || e.ClusterSecret != "remote-secret" {
				t.Errorf("remote entry rewritten: %+v", e)
			}
			return
		}
	}
	t.Errorf("remote entry pruned: %+v", creds.Clusters)
}
