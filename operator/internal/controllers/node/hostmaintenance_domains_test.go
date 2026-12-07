// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Maintenance of a whole failure domain at once.
//
// A cluster in failure-domain mode keeps one chunk of a stripe in a domain at
// most, so every worker of one domain being down costs a stripe what one worker
// being down costs it. The control plane also refuses a planned shutdown that
// leaves fewer failure domains with an online node than a stripe has chunks.
// A failure domain is therefore the unit only when the failure domains that
// remain keep that floor: domains - tolerance >= ndcs + npcs. The gate counts
// failure domains on such a cluster, exactly as it counts two sockets of one
// host as one worker, and the cluster gate admits a window to a cluster that
// only the window's own domain has degraded. Everywhere else it counts workers.
//
// design-storagenode.md §10.

package node

import (
	"context"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	rackA = "rack-a"
	rackB = "rack-b"
	rackC = "rack-c"
	rackD = "rack-d"
	rackE = "rack-e"
	rackF = "rack-f"
)

// aNodeIn is one more node of the fixture's cluster, on a worker of its own in
// the given failure domain.
func aNodeIn(name, worker, domain string) *simplyblockv1alpha2.StorageNode {
	node := anOpsNode()
	node.Name = name
	node.Spec.WorkerNode = worker
	node.Spec.Config.FailureDomain = domain
	node.Status.UUID = "uuid-of-" + name
	node.Status.Status = nodeStatusOnline
	return node
}

// aWindowIn is somebody else's window, past Holding, on a node of the given
// failure domain.
func aWindowIn(
	name, nodeName, worker, domain string,
) (*simplyblockv1alpha2.StorageNodeOps, *simplyblockv1alpha2.StorageNode) {
	ops, node := aRunningWindow(name, nodeName, worker)
	node.Spec.Config.FailureDomain = domain
	node.Status.UUID = "uuid-of-" + nodeName
	node.Status.Status = nodeStatusOffline
	ops.Status.Step = kubeStep(stepAwaitingHost)
	return ops, node
}

// laidOutInDomains puts the fixture's cluster in failure-domain mode with the
// given layout, and the fixture's own node in rack-a.
func laidOutInDomains(t *testing.T, apiClient client.Client, scheme string) {
	t.Helper()
	ctx := context.Background()

	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsCluster}
	if err := apiClient.Get(ctx, key, &cluster); err != nil {
		t.Fatalf("reading the cluster: %v", err)
	}
	cluster.Spec.EnableFailureDomains = ptr.To(true)
	if err := apiClient.Update(ctx, &cluster); err != nil {
		t.Fatalf("putting the cluster in failure-domain mode: %v", err)
	}
	cluster.Status.ErasureCodingScheme = scheme
	if err := apiClient.Status().Update(ctx, &cluster); err != nil {
		t.Fatalf("stating the cluster's layout: %v", err)
	}

	var node simplyblockv1alpha2.StorageNode
	key = client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(ctx, key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	node.Spec.Config.FailureDomain = rackA
	if err := apiClient.Update(ctx, &node); err != nil {
		t.Fatalf("placing the node in %s: %v", rackA, err)
	}
	node.Status.Status = nodeStatusOnline
	if err := apiClient.Status().Update(ctx, &node); err != nil {
		t.Fatalf("reporting the node online: %v", err)
	}
}

// Every worker of one failure domain is one domain's worth of unavailability,
// so a second worker of the domain already in maintenance does not wait. The
// stripe has three chunks and the cluster four racks, so three stay up.
func TestWorkersOfOneFailureDomainEnterMaintenanceTogether(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
		aNodeIn("node-d", "worker-d", rackD))
	laidOutInDomains(t, apiClient, "2x1")

	if held(t, r, aWindow("a-window")) {
		t.Error("a worker waited for another worker of its own failure domain")
	}
}

// A worker of another failure domain is a second domain's worth, and waits.
func TestAWorkerOfAnotherFailureDomainWaitsItsTurn(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackB)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("two failure domains entered maintenance at once at a fault tolerance of one")
	}
}

// What the cluster can afford is counted in failure domains, so a fault
// tolerance of two admits a second domain and not a third. Four chunks and two
// domains down take six racks.
func TestTheLimitCountsFailureDomains(t *testing.T) {
	first, firstNode := aWindowIn("window-b", "node-b", "worker-b", rackB)
	sibling, siblingNode := aWindowIn("window-b2", "node-b2", "worker-b2", rackB)
	r, apiClient := anOpsWorld(t, aControlPlane(), first, firstNode, sibling, siblingNode,
		aNodeIn("node-c", "worker-c", rackC), aNodeIn("node-d", "worker-d", rackD),
		aNodeIn("node-e", "worker-e", rackE), aNodeIn("node-f", "worker-f", rackF))
	laidOutInDomains(t, apiClient, "2x2")
	allowing(t, apiClient, 2)

	if held(t, r, aWindow("a-window")) {
		t.Error("two workers of one failure domain were counted as two of the two slots")
	}

	third, thirdNode := aWindowIn("window-c", "node-c2", "worker-c2", rackC)
	for _, object := range []client.Object{thirdNode, third} {
		if err := apiClient.Create(context.Background(), object); err != nil {
			t.Fatalf("raising a window in a third domain: %v", err)
		}
	}
	if !held(t, r, aWindow("a-window")) {
		t.Error("a third failure domain entered maintenance at a fault tolerance of two")
	}
}

// With fewer failure domains than a stripe has chunks, a domain holds more
// than one chunk of a stripe, and two of its workers down are two chunks lost.
func TestTooFewFailureDomainsAreCountedByWorker(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB))
	laidOutInDomains(t, apiClient, "2x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("two workers of one domain went down together although " +
			"two domains hold the three chunks of a stripe")
	}
}

// As many failure domains as a stripe has chunks are too few as well. The
// control plane refuses the shutdown of the last node of a rack while its rack
// peers are down, because two racks with an online node are fewer than the
// three chunks of a stripe. Admitted by domain, the last window of the rack
// had its shutdown refused until it failed.
func TestExactlyEnoughFailureDomainsAreCountedByWorker(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "2x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("two workers of one domain went down together although the two " +
			"domains left are fewer than the three chunks of a stripe")
	}
}

// The floor is kept by the domains left when every unit the storage can afford
// is down, so a fault tolerance of two takes two spare domains. Five racks
// leave three for the four chunks of a 2+2 stripe, and the count is by worker:
// two workers of one rack are both slots. A sixth rack makes them one.
func TestAHigherFaultToleranceTakesMoreSpareDomains(t *testing.T) {
	first, firstNode := aWindowIn("window-a2", "node-a2", "worker-a2", rackA)
	second, secondNode := aWindowIn("window-a3", "node-a3", "worker-a3", rackA)
	r, apiClient := anOpsWorld(t, aControlPlane(), first, firstNode, second, secondNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
		aNodeIn("node-d", "worker-d", rackD), aNodeIn("node-e", "worker-e", rackE))
	laidOutInDomains(t, apiClient, "2x2")
	allowing(t, apiClient, 2)

	if !held(t, r, aWindow("a-window")) {
		t.Error("three workers of one domain went down together at a fault tolerance of two " +
			"although two domains down leave three for the four chunks of a stripe")
	}

	if err := apiClient.Create(context.Background(), aNodeIn("node-f", "worker-f", rackF)); err != nil {
		t.Fatalf("adding a sixth domain: %v", err)
	}
	if held(t, r, aWindow("a-window")) {
		t.Error("a worker waited for workers of its own failure domain although " +
			"two domains down leave four for the four chunks of a stripe")
	}
}

// A label on a node means nothing to a cluster that is not in failure-domain
// mode: the control plane placed its chunks without it.
func TestAClusterOutsideFailureDomainModeIsCountedByWorker(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")

	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsCluster}
	if err := apiClient.Get(context.Background(), key, &cluster); err != nil {
		t.Fatalf("reading the cluster: %v", err)
	}
	cluster.Spec.EnableFailureDomains = nil
	if err := apiClient.Update(context.Background(), &cluster); err != nil {
		t.Fatalf("taking the cluster out of failure-domain mode: %v", err)
	}

	if !held(t, r, aWindow("a-window")) {
		t.Error("two workers went down together on a cluster that is not in failure-domain mode")
	}
}

// A node that declares no failure domain is one whose chunks cannot be placed
// by domain, so the count goes back to workers.
func TestANodeWithNoFailureDomainMakesTheCountByWorker(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
		aNodeIn("node-nowhere", "worker-n", ""))
	laidOutInDomains(t, apiClient, "1x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("two workers went down together although a node of the cluster is in no domain")
	}
}

// The nodes of a failure domain go down one after another, because the
// control plane refuses a shutdown while another is in flight. Waiting for the
// slot is where that wait belongs: a window that waits in ShuttingDown spends
// the budget of a step that is meant to be short.
func TestAWindowWaitsWhileAWorkerOfItsDomainIsStillGoingDown(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	other.Status.Step = kubeStep(stepShuttingDown)
	itsNode.Status.Status = nodeStatusInShutdown
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("a window was admitted while a worker of its domain was still shutting down")
	}
}

// A shutdown is not sent into another node's shutdown or restart: the control
// plane refuses it, and the step would read the refusal as its own failure.
func TestAShutdownIsNotSentWhileAnotherNodeIsInTransition(t *testing.T) {
	for _, status := range []string{nodeStatusInShutdown, nodeStatusInRestart} {
		t.Run(status, func(t *testing.T) {
			api := aControlPlane()
			peer := aNodeIn("node-b", "worker-b", rackA)
			peer.Status.Status = status
			r, _ := anOpsWorld(t, api, aReadyStoragePod(opsWorker), peer)

			done, err := performing(t, r, aWindow("a-window"), stepShuttingDown)
			if err != nil {
				t.Fatalf("shutting down: %v", err)
			}
			if done {
				t.Error("the step finished while the node was still online")
			}
			if asked := api.asked("ShutdownNode"); asked != 0 {
				t.Errorf("ShutdownNode was issued %d time(s) while node-b was %s", asked, status)
			}
		})
	}
}

// degradedBy runs one pass of a new window against a cluster the control plane
// reports degraded, with the named node down, and reports whether the cluster
// gate held the window.
func degradedBy(t *testing.T, scheme string, down *simplyblockv1alpha2.StorageNode) bool {
	t.Helper()
	down.Status.Status = nodeStatusOffline
	ops := aWindow("a-window")
	ops.Finalizers = []string{OpsFinalizer}
	r, apiClient := anOpsWorld(t, aControlPlane(), ops, down,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, scheme)
	r.Clusters = &deliveredCluster{synced: true, reading: subscriptions.ClusterDTO{
		ID: opsClusterID, Status: utils.ClusterStatusDegraded,
	}}

	pass(t, r, "a-window")
	return announcedReason(r, ClusterNotReady)
}

// A cluster degraded only by nodes of the window's own failure domain can take
// one more of them down, and holding the window would make a whole-domain
// maintenance one worker at a time again.
func TestAWindowIsAdmittedToAClusterItsOwnDomainDegraded(t *testing.T) {
	if degradedBy(t, "1x1", aNodeIn("node-a2", "worker-a2", rackA)) {
		t.Error("the window was held on a cluster that only its own failure domain degraded")
	}
}

// A node down in another failure domain is a chunk already missing from the
// stripes this window's node holds a chunk of.
func TestAWindowWaitsOnAClusterAnotherDomainDegraded(t *testing.T) {
	if !degradedBy(t, "1x1", aNodeIn("node-b2", "worker-b2", rackB)) {
		t.Error("the window was admitted although a node of another failure domain is down")
	}
}

// With too few failure domains a degraded cluster holds the window, whichever
// domain the node that is down belongs to.
func TestAWindowWaitsOnADegradedClusterWithTooFewDomains(t *testing.T) {
	if !degradedBy(t, "4x2", aNodeIn("node-a2", "worker-a2", rackA)) {
		t.Error("the window was admitted to a degraded cluster whose three domains " +
			"hold the six chunks of a stripe")
	}
}

// With no spare domain a degraded cluster holds the window as well: the unit
// is the worker, and the control plane would refuse the last shutdown of the
// window's rack.
func TestAWindowWaitsOnADegradedClusterWithNoSpareDomain(t *testing.T) {
	if !degradedBy(t, "2x1", aNodeIn("node-a2", "worker-a2", rackA)) {
		t.Error("the window was admitted to a degraded cluster whose two domains left " +
			"are fewer than the three chunks of a stripe")
	}
}

// Only a maintenance window is admitted this way. A relocation moves data
// into the cluster, and a degraded cluster cannot take it.
func TestOnlyAMaintenanceWindowIsAdmittedToADegradedCluster(t *testing.T) {
	down := aNodeIn("node-a2", "worker-a2", rackA)
	down.Status.Status = nodeStatusOffline
	ops := anOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate)
	ops.Finalizers = []string{OpsFinalizer}
	r, apiClient := anOpsWorld(t, aControlPlane(), ops, down,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")
	r.Clusters = &deliveredCluster{synced: true, reading: subscriptions.ClusterDTO{
		ID: opsClusterID, Status: utils.ClusterStatusDegraded,
	}}

	pass(t, r, "a-relocation")

	if !announcedReason(r, ClusterNotReady) {
		t.Error("a relocation was admitted to a degraded cluster")
	}
}

// aDeviceOf is a StorageDevice of the named node reporting a control-plane
// status.
func aDeviceOf(nodeName, name, status string) *simplyblockv1alpha2.StorageDevice {
	device := aNodeDevice(name, status)
	device.Labels[simplyblockv1alpha2.DeviceLabelNode] = nodeName
	device.Spec.NodeRef = nodeName
	return device
}

// degradedWith runs one pass of a new window against a 1+1 cluster the control
// plane reports degraded, beside the given nodes and devices, and reports
// whether the cluster gate held the window.
func degradedWith(t *testing.T, objects ...client.Object) bool {
	t.Helper()
	return degradedLaidOutWith(t, "1x1", objects...)
}

// degradedLaidOutWith is degradedWith on a cluster of the given layout.
func degradedLaidOutWith(t *testing.T, scheme string, objects ...client.Object) bool {
	t.Helper()
	ops := aWindow("a-window")
	ops.Finalizers = []string{OpsFinalizer}
	r, apiClient := anOpsWorld(t, aControlPlane(), append([]client.Object{ops}, objects...)...)
	laidOutInDomains(t, apiClient, scheme)
	r.Clusters = &deliveredCluster{synced: true, reading: subscriptions.ClusterDTO{
		ID: opsClusterID, Status: utils.ClusterStatusDegraded,
	}}

	pass(t, r, "a-window")
	return announcedReason(r, ClusterNotReady)
}

// A cluster is degraded by more than nodes being down: a device out on a host
// that is online degrades it too. With every node online, nothing says the
// window's own failure domain is what degraded the cluster, so the window
// waits as it does on any degraded cluster.
func TestAWindowWaitsOnADegradedClusterWithEveryNodeOnline(t *testing.T) {
	if !degradedWith(t, aNodeIn("node-a2", "worker-a2", rackA),
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC)) {
		t.Error("the window was admitted to a degraded cluster that no node of its " +
			"own failure domain being down accounts for")
	}
}

// A node down in the window's own failure domain accounts for the cluster
// being degraded and does not account for a device out in another: that device
// is a chunk already missing from stripes the window's node holds a chunk of.
func TestAWindowWaitsWhileADeviceOfAnotherDomainIsOut(t *testing.T) {
	down := aNodeIn("node-a2", "worker-a2", rackA)
	down.Status.Status = nodeStatusOffline

	for _, status := range []string{
		cpDeviceUnavailable, cpDeviceFailed, cpDeviceRemoved, "",
	} {
		t.Run("device "+status, func(t *testing.T) {
			if !degradedWith(t, down.DeepCopy(),
				aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
				aDeviceOf("node-b", "device-b1", status)) {
				t.Errorf("the window was admitted although a device of another "+
					"failure domain is %q", status)
			}
		})
	}
}

// The devices of the window's own failure domain are out with their nodes,
// and a device whose data the cluster has moved away or that it has not taken
// in yet holds no chunk. Neither holds the window.
func TestAWindowIsNotHeldByDevicesThatCostNothingMore(t *testing.T) {
	down := aNodeIn("node-a2", "worker-a2", rackA)
	down.Status.Status = nodeStatusOffline

	if degradedWith(t, down,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
		aDeviceOf("node-a2", "device-a2", cpDeviceUnavailable),
		aDeviceOf("node-b", "device-b1", cpDeviceOnline),
		aDeviceOf("node-b", "device-b-journal", cpDeviceJournal),
		aDeviceOf("node-b", "device-b-gone", cpDeviceFailedAndMigrated),
		aDeviceOf("node-c", "device-c-new", cpDeviceNew)) {
		t.Error("the window was held by devices that are down with its own domain, " +
			"migrated away, or not in the cluster yet")
	}
}

// A StorageNode the control plane has not registered holds no chunk, and its
// failure domain is not one the stripes are spread over. Two domains with
// nodes in the cluster and a third whose node is still provisioning are two
// domains: with one of them down a 1+1 stripe has one domain left for its two
// chunks, and the unit stays the worker.
func TestANodeThatNeverJoinedIsNoFailureDomain(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	provisioning := aNodeIn("node-c", "worker-c", rackC)
	provisioning.Status.UUID = ""
	provisioning.Status.Status = ""
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), provisioning)
	laidOutInDomains(t, apiClient, "1x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("two workers of one failure domain entered maintenance together although " +
			"the cluster's nodes are in two domains and a stripe has two chunks")
	}
}

// A node that has not joined does not make the cluster's layout unreadable
// either: it has no domain to declare yet, and the nodes that hold the data
// all have one.
func TestANodeThatNeverJoinedDoesNotHideTheDomains(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	provisioning := aNodeIn("node-d", "worker-d", "")
	provisioning.Status.UUID = ""
	provisioning.Status.Status = ""
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC), provisioning)
	laidOutInDomains(t, apiClient, "1x1")

	if held(t, r, aWindow("a-window")) {
		t.Error("a worker waited for another worker of its own failure domain because " +
			"a node that has not joined declares no domain")
	}
}

// The control plane takes one node down or up at a time. A window that left
// Holding while a peer was restarting spent the budget of its own shutdown
// waiting for it, and at the end of that budget the drain got its worker with
// the node still up. The wait is taken in Holding, where a window has hours.
func TestAWindowWaitsInHoldingForAPeerOnItsWayBack(t *testing.T) {
	for _, status := range []string{nodeStatusInRestart, nodeStatusInShutdown} {
		t.Run(status, func(t *testing.T) {
			peer := aNodeIn("node-a2", "worker-a2", rackA)
			peer.Status.Status = status
			r, apiClient := anOpsWorld(t, aControlPlane(), peer,
				aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
			laidOutInDomains(t, apiClient, "1x1")

			if !held(t, r, aWindow("a-window")) {
				t.Errorf("the window left Holding while a node of the cluster is %s", status)
			}
		})
	}
}

// A peer that is down and staying down is not on its way anywhere, and the
// workers of one failure domain still go into maintenance together.
func TestAWindowDoesNotWaitForAPeerThatIsDown(t *testing.T) {
	peer := aNodeIn("node-a2", "worker-a2", rackA)
	peer.Status.Status = nodeStatusOffline
	r, apiClient := anOpsWorld(t, aControlPlane(), peer,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")

	if held(t, r, aWindow("a-window")) {
		t.Error("the window waited in Holding for a node that is offline")
	}
}

// A node the control plane has not registered is not online, and it is not
// down either: it never held a chunk. Beside the window's own domain it does
// not account for a degraded cluster, so the window waits, and in another
// domain it does not hold a window its own domain accounts for.
func TestANodeThatNeverJoinedIsNotANodeThatIsDown(t *testing.T) {
	unregistered := func(name, worker, domain string) *simplyblockv1alpha2.StorageNode {
		node := aNodeIn(name, worker, domain)
		node.Status.UUID = ""
		node.Status.Status = ""
		return node
	}

	if !degradedWith(t, unregistered("node-a2", "worker-a2", rackA),
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC)) {
		t.Error("the window was admitted to a degraded cluster on the strength of a node of " +
			"its own failure domain that has not joined")
	}

	down := aNodeIn("node-a2", "worker-a2", rackA)
	down.Status.Status = nodeStatusOffline
	if degradedWith(t, down, unregistered("node-b2", "worker-b2", rackB),
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC)) {
		t.Error("the window was held by a node of another failure domain that has not joined")
	}
}

// A node being removed is not online and is still serving until its removal
// takes it down. In the window's own domain it does not account for a degraded
// cluster. In another domain it holds the window like any node this cannot
// vouch for.
func TestANodeBeingRemovedDoesNotAccountForADegradedCluster(t *testing.T) {
	leaving := aNodeIn("node-a2", "worker-a2", rackA)
	leaving.Status.Status = utils.NodeStatusPendingRemoval
	if !degradedWith(t, leaving,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC)) {
		t.Error("the window was admitted to a degraded cluster on the strength of a node of " +
			"its own failure domain that is being removed")
	}

	down := aNodeIn("node-a2", "worker-a2", rackA)
	down.Status.Status = nodeStatusOffline
	elsewhere := aNodeIn("node-b2", "worker-b2", rackB)
	elsewhere.Status.Status = utils.NodeStatusPendingRemoval
	if !degradedWith(t, down, elsewhere,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC)) {
		t.Error("the window was admitted beside a node of another failure domain that is being removed")
	}
}

// spec.maxConcurrentWorkerRestarts is the owner's cap for the sake of whatever
// else runs on the workers, and that is counted in workers whatever the storage
// can afford: a second worker of the domain already in maintenance waits.
func TestTheWorkerCapHoldsASecondWorkerOfTheSameFailureDomain(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")
	cappedAt(t, apiClient, 1)

	if !held(t, r, aWindow("a-window")) {
		t.Error("two workers went down together on a cluster capped at one worker")
	}
}

// The cap counts workers, so a cap of two admits a second worker of the domain
// and holds a third.
func TestTheWorkerCapCountsWorkersInsideAFailureDomain(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")
	cappedAt(t, apiClient, 2)

	if held(t, r, aWindow("a-window")) {
		t.Error("the second worker waited on a cluster capped at two workers")
	}

	third, thirdNode := aWindowIn("window-a3", "node-a3", "worker-a3", rackA)
	for _, object := range []client.Object{thirdNode, third} {
		if err := apiClient.Create(context.Background(), object); err != nil {
			t.Fatalf("raising a third window in the domain: %v", err)
		}
	}
	if !held(t, r, aWindow("a-window")) {
		t.Error("a third worker went down on a cluster capped at two workers")
	}
}

// The cap narrows and never widens: a cap above what the storage can afford
// does not let a second failure domain in.
func TestTheWorkerCapDoesNotWidenWhatTheStorageCanAfford(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackB)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")
	cappedAt(t, apiClient, 5)

	if !held(t, r, aWindow("a-window")) {
		t.Error("a cap of five workers let two failure domains down at a fault tolerance of one")
	}
}

// A cluster that states no cap is limited by its storage alone. What the
// storage can afford is its fault tolerance, and it is not the smaller of that
// and a cap nobody stated.
func TestAnUnstatedCapLeavesTheFaultToleranceAsTheOnlyLimit(t *testing.T) {
	other, itsNode := aRunningWindow("another-window", "another-node", opsElsewhere)
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode)
	allowing(t, apiClient, 2)

	var cluster simplyblockv1alpha2.StorageCluster
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsCluster}
	if err := apiClient.Get(context.Background(), key, &cluster); err != nil {
		t.Fatalf("reading the cluster: %v", err)
	}
	cluster.Status.MaxConcurrentWorkerRestarts = ptr.To(int32(1))
	if err := apiClient.Status().Update(context.Background(), &cluster); err != nil {
		t.Fatalf("publishing the old effective limit: %v", err)
	}

	if held(t, r, aWindow("a-window")) {
		t.Error("a second worker waited at a fault tolerance of two with no cap stated")
	}
}

// The cluster gate asks once, when the window is admitted, whether anything
// outside the window's own failure domain is down. A window then waits in
// Holding, for hours if it has to, and a node of another domain that fails
// during that wait is a chunk already missing from the stripes the window's
// node holds a chunk of. The slots are counted again where the wait ends.
func TestAWindowWaitsInHoldingBesideANodeDownInAnotherDomain(t *testing.T) {
	failed := aNodeIn("node-b", "worker-b", rackB)
	failed.Status.Status = nodeStatusOffline
	r, apiClient := anOpsWorld(t, aControlPlane(), failed,
		aNodeIn("node-a2", "worker-a2", rackA), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("the window left Holding beside a node of another failure domain that is offline")
	}
}

// A device out on an online host of another domain is the same missing chunk.
func TestAWindowWaitsInHoldingBesideADeviceOutInAnotherDomain(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(),
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
		aDeviceOf("node-b", "device-b1", cpDeviceUnavailable),
		aDeviceOf(opsNodeName, "device-a1", cpDeviceUnavailable),
		aDeviceOf("node-c", "device-c1", cpDeviceFailedAndMigrated))
	laidOutInDomains(t, apiClient, "1x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("the window left Holding beside a device of another failure domain that is out")
	}
}

// What is down by itself takes a slot like what is down for maintenance, and
// one domain is one slot however it came to be down.
func TestADomainThatIsDownTakesASlotHoweverItCameDown(t *testing.T) {
	inWindow, itsNode := aWindowIn("window-b", "node-b", "worker-b", rackB)
	alsoDown := aNodeIn("node-b2", "worker-b2", rackB)
	alsoDown.Status.Status = nodeStatusOffline
	r, apiClient := anOpsWorld(t, aControlPlane(), inWindow, itsNode, alsoDown,
		aNodeIn("node-c", "worker-c", rackC), aNodeIn("node-d", "worker-d", rackD),
		aNodeIn("node-e", "worker-e", rackE), aNodeIn("node-f", "worker-f", rackF))
	laidOutInDomains(t, apiClient, "2x2")
	allowing(t, apiClient, 2)

	if held(t, r, aWindow("a-window")) {
		t.Error("one failure domain, down and in maintenance, was counted as two of the two slots")
	}

	failed := aNodeIn("node-c2", "worker-c2", rackC)
	failed.Status.Status = nodeStatusOffline
	if err := apiClient.Create(context.Background(), failed); err != nil {
		t.Fatalf("failing a node of a third domain: %v", err)
	}
	if !held(t, r, aWindow("a-window")) {
		t.Error("the window left Holding with one failure domain in maintenance and another down")
	}
}

// Without failure domains the unit is the worker, and the same holds for it.
func TestAWindowWaitsInHoldingBesideAnotherWorkerThatIsDown(t *testing.T) {
	failed := aNodeIn("node-b", "worker-b", "")
	failed.Status.Status = nodeStatusOffline
	r, _ := anOpsWorld(t, aControlPlane(), failed)

	if !held(t, r, aWindow("a-window")) {
		t.Error("the window left Holding beside a node of another worker that is offline")
	}
}

// A node that is already down loses nothing more by its window going on, and
// the window is how its host gets the maintenance that brings it back.
func TestAWindowOfANodeThatIsDownDoesNotWaitForAnotherDomain(t *testing.T) {
	failed := aNodeIn("node-b", "worker-b", rackB)
	failed.Status.Status = nodeStatusOffline
	r, apiClient := anOpsWorld(t, aControlPlane(), failed, aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")

	var own simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &own); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	own.Status.Status = nodeStatusOffline
	if err := apiClient.Status().Update(context.Background(), &own); err != nil {
		t.Fatalf("reporting the node offline: %v", err)
	}

	if held(t, r, aWindow("a-window")) {
		t.Error("the window of a node that is already offline waited for another failure domain")
	}
}

// The control plane takes one node down at a time whatever unit it is in. Two
// windows a fault tolerance above one admits together still follow each other
// into the shutdown, and the wait is taken in Holding for them as well.
func TestAWindowWaitsWhileAWorkerOfAnotherUnitIsStillGoingDown(t *testing.T) {
	other, itsNode := aRunningWindow("another-window", "another-node", opsElsewhere)
	other.Status.Step = kubeStep(stepShuttingDown)
	itsNode.Status.Status = nodeStatusInShutdown
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode)
	allowing(t, apiClient, 3)

	if !held(t, r, aWindow("a-window")) {
		t.Error("the window left Holding while the window of another worker was shutting its node down")
	}
}

// twoWindowsWaiting is a cluster with every node online and a window in Holding
// on a worker other than the fixture's own, which it returns. The fixture's
// window (a-window) is the second one.
func twoWindowsWaiting(
	t *testing.T,
) (*StorageNodeOpsReconciler, client.Client, *simplyblockv1alpha2.StorageNodeOps) {
	t.Helper()
	first, itsNode := aRunningWindow("another-window", "another-node", opsElsewhere)
	first.Status.Step = kubeStep(stepHolding)
	itsNode.Status.UUID = "uuid-of-another-node"
	itsNode.Status.Status = nodeStatusOnline
	r, apiClient := anOpsWorld(t, aControlPlane(), first, itsNode)

	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	node.Status.Status = nodeStatusOnline
	if err := apiClient.Status().Update(context.Background(), &node); err != nil {
		t.Fatalf("reporting the node online: %v", err)
	}
	return r, apiClient, first
}

// Two windows of different units wait in Holding. The first is admitted, and
// the pass for the second reads the operations from a cache that has not seen
// the first one's step move yet: it found nobody in maintenance and admitted
// the second too. The control plane then refused the second node's shutdown,
// the window failed on its budget, and the drain took a serving node.
func TestAWindowJustAdmittedHoldsTheNextBeforeItsStepIsSeen(t *testing.T) {
	r, _, first := twoWindowsWaiting(t)

	if held(t, r, first) {
		t.Fatal("the first window was not admitted")
	}
	// The stored window still reads Holding, as a cache that lags does.
	if !held(t, r, aWindow("a-window")) {
		t.Error("a second unit was admitted on the pass after the first, before its step was seen")
	}
}

// The window that was admitted is not held by its own admission when its pass
// runs again, which it does when the write of its step failed.
func TestAWindowIsNotHeldByItsOwnAdmission(t *testing.T) {
	r, _, first := twoWindowsWaiting(t)

	for pass := 1; pass <= 2; pass++ {
		if held(t, r, first) {
			t.Errorf("pass %d: a window waited for its own admission", pass)
		}
	}
}

// An admission is trusted for a bounded time. A window that was admitted and is
// still read in Holding after it never left: its step was not written and its
// own pass has not come again, or it was aborted there.
func TestAnAdmissionThatNeverShowedIsForgotten(t *testing.T) {
	r, _, first := twoWindowsWaiting(t)

	if held(t, r, first) {
		t.Fatal("the first window was not admitted")
	}
	r.admitted.backdate(first, admissionTrust+time.Second)
	if held(t, r, aWindow("a-window")) {
		t.Error("a window waited for an admission that never showed in the other window's step")
	}
}

// Once the admitted window is read past Holding, its step is what counts, and
// the admission is dropped: a window that finished holds nobody.
func TestAnAdmissionIsDroppedOnceTheStepIsSeen(t *testing.T) {
	r, apiClient, first := twoWindowsWaiting(t)

	if held(t, r, first) {
		t.Fatal("the first window was not admitted")
	}
	var stored simplyblockv1alpha2.StorageNodeOps
	key := client.ObjectKeyFromObject(first)
	if err := apiClient.Get(context.Background(), key, &stored); err != nil {
		t.Fatalf("reading the first window: %v", err)
	}
	stored.Status.Step = kubeStep(stepCleanup)
	stored.Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseSucceeded
	if err := apiClient.Status().Update(context.Background(), &stored); err != nil {
		t.Fatalf("finishing the first window: %v", err)
	}
	if held(t, r, aWindow("a-window")) {
		t.Error("a window waited for one that had finished")
	}
	if r.admitted.pending(first) {
		t.Error("the admission of a finished window was kept")
	}
}

// The wait for a shutdown in flight does not rest on the node's status: the
// other window is at ShuttingDown and its node still reads online, which is the
// time between the step being entered and the control plane acting on it.
func TestAWindowWaitsForAShutdownThatHasNotShownOnTheNodeYet(t *testing.T) {
	other, itsNode := aWindowIn("another-window", "another-node", opsElsewhere, rackA)
	other.Status.Step = kubeStep(stepShuttingDown)
	itsNode.Status.Status = nodeStatusOnline
	r, apiClient := anOpsWorld(t, aControlPlane(), other, itsNode,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	laidOutInDomains(t, apiClient, "1x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("a window was admitted while another window was at ShuttingDown with its node still online")
	}
}

// A failure domain whose only nodes are leaving the cluster is not one that
// stays, and the rolling restart does not count it either. Counted, 2+1 on four
// racks with one rack leaving read as having a spare domain: whole racks were
// admitted, and once the fourth was gone the control plane refused the last
// shutdown of a rack.
func TestAFailureDomainThatIsLeavingIsNotCounted(t *testing.T) {
	nodes := []simplyblockv1alpha2.StorageNode{
		*aNodeIn("node-a", "worker-a", rackA), *aNodeIn("node-b", "worker-b", rackB),
		*aNodeIn("node-c", "worker-c", rackC), *aNodeIn("node-d", "worker-d", rackD),
	}
	if !domainIsTheUnit(3, 1, 1, nodes) {
		t.Fatal("2+1 on four racks is not counted by failure domain")
	}
	nodes[3].Status.Status = utils.NodeStatusPendingRemoval
	if domainIsTheUnit(3, 1, 1, nodes) {
		t.Error("a rack whose only node is being removed was counted as a spare failure domain")
	}
}

// A device out on the window's own host degrades the cluster, and that host is
// the one that has to be drained for the device to be replaced. Its node holds
// one chunk of a stripe at most, the chunk the device already cost, so taking
// the node down costs no stripe a second one. Found on a nine-node cluster: the
// window of a host with a device pulled waited on the degraded cluster that
// device made, for as long as the device was out.
func TestAWindowIsAdmittedWhenADeviceOfItsOwnUnitIsOut(t *testing.T) {
	for _, scheme := range []string{"1x1", "2x1"} {
		for _, status := range []string{cpDeviceRemoved, cpDeviceUnavailable, cpDeviceFailed} {
			t.Run(scheme+" device "+status, func(t *testing.T) {
				if degradedLaidOutWith(t, scheme,
					aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
					aDeviceOf(opsNodeName, "device-a1", status),
					aDeviceOf("node-b", "device-b1", cpDeviceOnline)) {
					t.Errorf("the window was held on a cluster that only a %s device of "+
						"its own host degraded", status)
				}
			})
		}
	}
}

// Where a failure domain is the unit, a device out on another host of the
// window's own domain is the same chunk. Where the worker is the unit, it is a
// chunk of another unit and the window waits.
func TestADeviceOutOnAnotherHostOfTheDomainCountsByTheUnit(t *testing.T) {
	world := func() []client.Object {
		return []client.Object{
			aNodeIn("node-a2", "worker-a2", rackA),
			aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
			aDeviceOf("node-a2", "device-a2", cpDeviceRemoved),
		}
	}
	if degradedLaidOutWith(t, "1x1", world()...) {
		t.Error("the window was held although the device that is out is in its own failure domain")
	}
	if !degradedLaidOutWith(t, "2x1", world()...) {
		t.Error("the window was admitted beside a device out on another worker, " +
			"on a cluster counted by worker")
	}
}

// A device out on the window's own host accounts for nothing that is out
// anywhere else: a second device or a node down in another unit is a second
// chunk missing.
func TestADeviceOutOnTheOwnHostDoesNotAccountForAnotherUnit(t *testing.T) {
	down := aNodeIn("node-b", "worker-b", rackB)
	down.Status.Status = nodeStatusOffline

	if !degradedWith(t, down, aNodeIn("node-c", "worker-c", rackC),
		aDeviceOf(opsNodeName, "device-a1", cpDeviceRemoved)) {
		t.Error("the window was admitted although a node of another failure domain is down")
	}
	if !degradedWith(t, aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
		aDeviceOf(opsNodeName, "device-a1", cpDeviceRemoved),
		aDeviceOf("node-c", "device-c1", cpDeviceUnavailable)) {
		t.Error("the window was admitted although a device of another failure domain is out")
	}
}

// A removed device is one the host lost, not one the cluster has moved the
// data away from: its chunks are missing until it is failed and migrated, and
// the control plane counts the cluster degraded for it. Beside one in another
// failure domain a window does not leave Holding.
func TestAWindowHoldsBesideARemovedDeviceInAnotherDomain(t *testing.T) {
	r, apiClient := anOpsWorld(t, aControlPlane(),
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
		aDeviceOf("node-c", "device-c1", cpDeviceRemoved))
	laidOutInDomains(t, apiClient, "1x1")

	if !held(t, r, aWindow("a-window")) {
		t.Error("the window left Holding beside a removed device of another failure domain")
	}
}

// degradedAround runs one pass of a new window against a cluster the control
// plane reports degraded, after the given change to the world, and reports
// whether the cluster gate held the window.
func degradedAround(
	t *testing.T, scheme string, reading subscriptions.ClusterDTO,
	change func(apiClient client.Client), objects ...client.Object,
) bool {
	t.Helper()
	ops := aWindow("a-window")
	ops.Finalizers = []string{OpsFinalizer}
	r, apiClient := anOpsWorld(t, aControlPlane(), append([]client.Object{ops}, objects...)...)
	laidOutInDomains(t, apiClient, scheme)
	if change != nil {
		change(apiClient)
	}
	reading.ID, reading.Status = opsClusterID, utils.ClusterStatusDegraded
	r.Clusters = &deliveredCluster{synced: true, reading: reading}

	pass(t, r, "a-window")
	return announcedReason(r, ClusterNotReady)
}

// theWindowsNodeIs writes a status onto the node the window is for.
func theWindowsNodeIs(t *testing.T, status string) func(client.Client) {
	t.Helper()
	return func(apiClient client.Client) {
		var node simplyblockv1alpha2.StorageNode
		key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
		if err := apiClient.Get(context.Background(), key, &node); err != nil {
			t.Fatalf("reading the node: %v", err)
		}
		node.Status.Status = status
		if err := apiClient.Status().Update(context.Background(), &node); err != nil {
			t.Fatalf("writing the node's status: %v", err)
		}
	}
}

// A node that failed degrades the cluster, and its host is the one to drain
// for the repair. The window's own node was left out of what accounts for a
// degraded cluster, so the window of the host that failed waited on the
// cluster its own failure degraded, for as long as the node was down.
func TestAWindowOfANodeThatIsDownIsAdmitted(t *testing.T) {
	for _, scheme := range []string{"1x1", "2x1"} {
		t.Run(scheme, func(t *testing.T) {
			if degradedAround(t, scheme, subscriptions.ClusterDTO{}, theWindowsNodeIs(t, nodeStatusOffline),
				aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC)) {
				t.Error("the window was held on a cluster that only its own node being down degraded")
			}
		})
	}

	down := aNodeIn("node-b", "worker-b", rackB)
	down.Status.Status = nodeStatusOffline
	if !degradedAround(t, "1x1", subscriptions.ClusterDTO{}, theWindowsNodeIs(t, nodeStatusOffline),
		down, aNodeIn("node-c", "worker-c", rackC)) {
		t.Error("the window was admitted although a node of another failure domain is down as well")
	}
}

// A node still being added has a record in the control plane and holds no
// chunk yet. Not being online, it read as a node of the window's own domain
// that is down, and accounted for a cluster something else degraded.
func TestANodeBeingAddedDoesNotAccountForADegradedCluster(t *testing.T) {
	adding := aNodeIn("node-a2", "worker-a2", rackA)
	adding.Status.Status = nodeStatusInCreation
	if !degradedWith(t, adding,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC)) {
		t.Error("the window was admitted to a degraded cluster on the strength of a node of " +
			"its own failure domain that is still being added")
	}
}

// A removal the control plane gave up on leaves its node removed_failed for
// good. What it still costs the cluster is in its devices: with every one of
// them failed and migrated it costs nothing, and its status held every window
// of the other failure domains for as long as the record stayed.
func TestANodeWhoseRemovalFailedIsJudgedByItsDevices(t *testing.T) {
	world := func(device string) []client.Object {
		down := aNodeIn("node-a2", "worker-a2", rackA)
		down.Status.Status = nodeStatusOffline
		stranded := aNodeIn("node-b2", "worker-b2", rackB)
		stranded.Status.Status = utils.NodeStatusRemovedFailed
		return []client.Object{down, stranded,
			aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
			aDeviceOf("node-b2", "device-b2", device)}
	}
	if degradedWith(t, world(cpDeviceFailedAndMigrated)...) {
		t.Error("the window was held by a node whose removal failed after its devices were migrated")
	}
	if !degradedWith(t, world(cpDeviceUnavailable)...) {
		t.Error("the window was admitted beside a node whose removal failed with a device still out")
	}
}

// The same node beside a window that waits in Holding on an active cluster.
func TestAWindowLeavesHoldingBesideANodeWhoseRemovalFailed(t *testing.T) {
	stranded := aNodeIn("node-b2", "worker-b2", rackB)
	stranded.Status.Status = utils.NodeStatusRemovedFailed
	r, apiClient := anOpsWorld(t, aControlPlane(), stranded,
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
		aDeviceOf("node-b2", "device-b2", cpDeviceFailedAndMigrated))
	laidOutInDomains(t, apiClient, "1x1")

	if held(t, r, aWindow("a-window")) {
		t.Error("the window stayed in Holding beside a node whose removal failed and that holds no data")
	}
}

// The rolling restart reads the stripe and the fault tolerance from the
// control plane's own reading of the cluster. Host maintenance read them from
// the StorageCluster's status, which is written from that reading and can be
// behind it or empty. Where the control plane's reading states a layout it is
// the one that counts, so the two walk a cluster by the same unit.
func TestTheLayoutIsTheControlPlanesWhereItStatesOne(t *testing.T) {
	down := func() *simplyblockv1alpha2.StorageNode {
		node := aNodeIn("node-a2", "worker-a2", rackA)
		node.Status.Status = nodeStatusOffline
		return node
	}
	others := func() []client.Object {
		return []client.Object{down(),
			aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC)}
	}

	// The status says 1+1, which three racks spare a domain for. The control
	// plane says 2+1, which they do not.
	if !degradedAround(t, "1x1", subscriptions.ClusterDTO{NDCS: 2, NPCS: 1, MaxFaultTolerance: 1}, nil, others()...) {
		t.Error("the window was admitted by domain on the status's layout, against the control plane's")
	}
	// And the other way round.
	if degradedAround(t, "2x1", subscriptions.ClusterDTO{NDCS: 1, NPCS: 1, MaxFaultTolerance: 1}, nil, others()...) {
		t.Error("the window was held by worker on the status's layout, against the control plane's")
	}
	// A fault tolerance of two takes two spare domains.
	if !degradedAround(t, "1x1", subscriptions.ClusterDTO{NDCS: 1, NPCS: 1, MaxFaultTolerance: 2}, nil, others()...) {
		t.Error("the window was admitted by domain although the control plane's fault tolerance " +
			"of two leaves one domain for a stripe of two chunks")
	}
	// A reading that states no layout leaves the status's.
	if degradedAround(t, "1x1", subscriptions.ClusterDTO{}, nil, others()...) {
		t.Error("the window was held although the status's layout spares a domain and the " +
			"control plane's reading states none")
	}
}

// A device that is read_only or cannot_allocate takes no new writes and still
// serves the chunks it holds. The control plane counts both as online when it
// decides whether a cluster is degraded, and a full device stays that way for
// as long as it is full: read as out, it held every window of the other units
// on a cluster the control plane calls active.
func TestADeviceThatStillServesItsChunksHoldsNoWindow(t *testing.T) {
	for _, status := range []string{cpDeviceReadOnly, cpDeviceCannotAllocate} {
		t.Run("gate "+status, func(t *testing.T) {
			down := aNodeIn("node-a2", "worker-a2", rackA)
			down.Status.Status = nodeStatusOffline
			if degradedWith(t, down,
				aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
				aDeviceOf("node-b", "device-b1", status)) {
				t.Errorf("the window was held by a %s device of another failure domain", status)
			}
		})
		t.Run("holding "+status, func(t *testing.T) {
			r, apiClient := anOpsWorld(t, aControlPlane(),
				aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
				aDeviceOf("node-b", "device-b1", status))
			laidOutInDomains(t, apiClient, "1x1")
			if held(t, r, aWindow("a-window")) {
				t.Errorf("the window stayed in Holding beside a %s device of another failure domain", status)
			}
		})
		t.Run("own "+status, func(t *testing.T) {
			if !degradedWith(t,
				aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC),
				aDeviceOf(opsNodeName, "device-a1", status)) {
				t.Errorf("a %s device of the window's own host accounted for a degraded cluster", status)
			}
		})
	}
}
