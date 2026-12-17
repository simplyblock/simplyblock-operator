// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the rolling restart of a cluster in failure-domain mode, where the
// walk takes the nodes of one failure domain down together.
//
// The property that matters is the same one the peer gate protects, drawn
// around a failure domain instead of a node: nodes are down in one failure
// domain at a time, and only in a cluster whose stripe survives losing one.
//
// The control plane also refuses a planned shutdown that leaves fewer failure
// domains with an online node than its failure-domain floor, the data chunks
// plus one. A failure domain is therefore the unit only when there are as many
// failure domains as a stripe has chunks and the ones that remain keep that
// floor: domains - tolerance >= ndcs + 1. Everywhere else the walk takes one
// node at a time.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlascp "github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// domainFleet is a control plane whose nodes carry a failure domain. A restart
// leaves its node restarting until settle is called, which is what makes a
// second restart sent before the first one finished observable.
//
// A shutdown leaves its node shutting down until the fleet has reported it
// that way once, and the fleet refuses a shutdown while another node is
// shutting down or restarting, as the control plane does. That is what makes
// the shutdowns of a batch sent together observable: every one after the first
// is refused.
type domainFleet struct {
	order  []string
	domain map[string]int
	status map[string]string

	// refused is the shutdowns the fleet turned away because another node was
	// in transition.
	refused []string

	// mostDown is the largest number of nodes that were not online at once,
	// and domainsDown the largest number of failure domains they were in.
	mostDown    int
	domainsDown int

	// restartingTogether is the largest number of nodes that were restarting
	// at once.
	restartingTogether int

	shutdowns []string
	restarts  []string

	// worker names the Kubernetes worker of a node that shares one with
	// another. A node not listed is alone on a worker of its own.
	worker map[string]string

	// data and parity are the chunks of a stripe, and tolerance the fault
	// tolerance the control plane reports for the cluster.
	data, parity, tolerance int
}

// newDomainFleet builds a fleet of two nodes in each of domains failure
// domains, listed by the control plane with the domains interleaved, so a walk
// that restarts a failure domain together has to group them itself.
//
// The cluster is a mirror, one data chunk and one parity chunk, at a fault
// tolerance of one: three failure domains leave two for the two chunks of a
// stripe with one of them down, so a whole one may be. striped changes that.
func newDomainFleet(domains int) *domainFleet {
	f := &domainFleet{
		domain: map[string]int{}, status: map[string]string{},
		data: 1, parity: 1, tolerance: 1,
	}
	for n := range 2 {
		for d := range domains {
			id := domainNode(d, n)
			f.order = append(f.order, id)
			f.domain[id] = d
			f.status[id] = utils.NodeStatusOnline
		}
	}
	return f
}

// striped gives the fleet's cluster a stripe of data and parity chunks and the
// fault tolerance the control plane reports for it.
func (f *domainFleet) striped(data, parity, tolerance int) *domainFleet {
	f.data, f.parity, f.tolerance = data, parity, tolerance
	return f
}

// cluster is the control plane's reading of the fleet's cluster.
func (f *domainFleet) cluster() atlascp.Cluster {
	reading := activeCluster()
	reading.NDCS, reading.NPCS, reading.MaxFaultTolerance = f.data, f.parity, f.tolerance
	return reading
}

// The nodes the tests name, as domainNode spells them.
const (
	nodeA1 = "a-1"
	nodeA2 = "a-2"
	nodeB1 = "b-1"
	nodeB2 = "b-2"
	nodeC1 = "c-1"
	nodeC2 = "c-2"
)

// domainNode names the n-th node of failure domain d.
func domainNode(d, n int) string {
	return string(rune('a'+d)) + "-" + string(rune('1'+n))
}

func (f *domainFleet) nodes() []utils.NodeStatusResponse {
	out := make([]utils.NodeStatusResponse, 0, len(f.order))
	for _, id := range f.order {
		address := "worker-of-" + id
		if shared, ok := f.worker[id]; ok {
			address = shared
		}
		out = append(out, utils.NodeStatusResponse{
			UUID: id, Status: f.status[id], IP: address, FailureDomain: ptr.To(f.domain[id]),
		})
	}
	return out
}

// observe records how much of the fleet is down now.
func (f *domainFleet) observe() {
	down, restarting := 0, 0
	domains := map[int]struct{}{}
	for _, id := range f.order {
		if f.status[id] == utils.NodeStatusOnline {
			continue
		}
		down++
		domains[f.domain[id]] = struct{}{}
		if f.status[id] == utils.NodeStatusInRestart {
			restarting++
		}
	}
	f.mostDown = max(f.mostDown, down)
	f.domainsDown = max(f.domainsDown, len(domains))
	f.restartingTogether = max(f.restartingTogether, restarting)
}

// settle finishes every restart in flight.
func (f *domainFleet) settle() {
	for id, status := range f.status {
		if status == utils.NodeStatusInRestart {
			f.status[id] = utils.NodeStatusOnline
		}
	}
}

// inTransition names a node other than id that is shutting down or restarting,
// and reports whether there is one.
func (f *domainFleet) inTransition(id string) (string, bool) {
	for _, other := range f.order {
		status := f.status[other]
		if other != id && (status == utils.NodeStatusInShutdown || status == utils.NodeStatusInRestart) {
			return other, true
		}
	}
	return "", false
}

// land finishes every shutdown in flight.
func (f *domainFleet) land() {
	for id, status := range f.status {
		if status == utils.NodeStatusInShutdown {
			f.status[id] = utils.NodeStatusOffline
		}
	}
}

func domainAPI(fleet *domainFleet) *fakeControlPlane {
	return &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return fleet.cluster(), nil },
		// A node shutting down is reported that way once and is offline from
		// then on, so the pass after a shutdown still finds its node on the
		// way down.
		storageNodes: func(string) ([]utils.NodeStatusResponse, error) {
			nodes := fleet.nodes()
			fleet.land()
			return nodes, nil
		},
		shutdownNode: func(_, id string) error {
			fleet.shutdowns = append(fleet.shutdowns, id)
			if other, busy := fleet.inTransition(id); busy {
				fleet.refused = append(fleet.refused, id)
				return fmt.Errorf("409: node %s is %s", other, fleet.status[other])
			}
			fleet.status[id] = utils.NodeStatusInShutdown
			fleet.observe()
			return nil
		},
		restartNode: func(_, id string) error {
			fleet.restarts = append(fleet.restarts, id)
			fleet.status[id] = utils.NodeStatusInRestart
			fleet.observe()
			return nil
		},
	}
}

// domainCluster is a cluster in failure-domain mode.
func domainCluster() *simplyblockv1alpha2.StorageCluster {
	return newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Spec.EnableFailureDomains = ptr.To(true)
	})
}

// walkDomains reconciles until the operation is terminal, finishing the
// restarts in flight every settleEvery passes, and fails the test when the
// walk does not end.
func walkDomains(
	t *testing.T, r *StorageClusterOpsReconciler, fleet *domainFleet, settleEvery int,
) *simplyblockv1alpha2.StorageClusterOps {
	t.Helper()
	for pass := 1; pass <= 400; pass++ {
		ops, _ := reconcileOps(t, r, 1)
		if terminalOps(ops.Status.Phase) {
			return ops
		}
		if pass%settleEvery == 0 {
			fleet.settle()
		}
	}
	t.Fatal("the walk did not finish")
	return nil
}

// The stripe is one data chunk and one parity chunk, and the cluster has three
// failure domains, so each holds one chunk of a stripe at most and two are
// left for the two chunks with a whole one down. The walk takes each failure
// domain down together and restarts its nodes together.
func TestARollingRestartTakesAWholeFailureDomainDownTogether(t *testing.T) {
	fleet := newDomainFleet(3)
	api := domainAPI(fleet)
	rec := &recorder{}
	r := newOpsReconciler(t, api, rec, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (step %q, message %q)",
			ops.Status.Phase, ops.Status.Step.State, ops.Status.Message)
	}
	want := []string{nodeA1, nodeA2, nodeB1, nodeB2, nodeC1, nodeC2}
	if diff := cmp.Diff(want, ops.Status.RollingRestart.Nodes); diff != "" {
		t.Errorf("the walk did not list each failure domain's nodes together (-want +got):\n%s", diff)
	}
	if fleet.mostDown != 2 {
		t.Errorf("at most %d node(s) were down at once, want the 2 of a failure domain", fleet.mostDown)
	}
	if fleet.domainsDown != 1 {
		t.Errorf("nodes were down in %d failure domains at once, want 1", fleet.domainsDown)
	}
	if fleet.restartingTogether != 2 {
		t.Errorf("at most %d node(s) were restarting at once, want the 2 of a failure domain",
			fleet.restartingTogether)
	}
	if len(fleet.shutdowns) != 6 || len(fleet.restarts) != 6 {
		t.Errorf("shutdowns = %v, restarts = %v, want one of each per node",
			fleet.shutdowns, fleet.restarts)
	}
	if rec.count(NodeRestarted) != 6 {
		t.Errorf("NodeRestarted was emitted %d times, want once per node", rec.count(NodeRestarted))
	}
}

// The control plane takes one shutdown at a time and refuses another while a
// node is still on its way down. The walk asks for the shutdowns of a batch one
// after another, each once the node before it is down: asked for together,
// every one after the first is refused and its node cut out of the batch, so a
// failure domain would be walked a node at a time after all.
func TestTheShutdownsOfABatchAreAskedForOneAfterAnother(t *testing.T) {
	fleet := newDomainFleet(3)
	rec := &recorder{}
	r := newOpsReconciler(t, domainAPI(fleet), rec, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (step %q, message %q)",
			ops.Status.Phase, ops.Status.Step.State, ops.Status.Message)
	}
	if len(fleet.refused) != 0 {
		t.Errorf("the control plane refused the shutdown of %v: it was asked for while another "+
			"node was still shutting down", fleet.refused)
	}
	want := []string{nodeA1, nodeA2, nodeB1, nodeB2, nodeC1, nodeC2}
	if diff := cmp.Diff(want, fleet.shutdowns); diff != "" {
		t.Errorf("the shutdowns asked for were not one per node (-want +got):\n%s", diff)
	}
	if rec.has(BatchShortened) {
		t.Error("a batch was cut short with nothing in the way of its shutdowns")
	}
	if fleet.mostDown != 2 {
		t.Errorf("at most %d node(s) were down at once, want the 2 of a failure domain", fleet.mostDown)
	}
}

// Two failure domains hold three chunks between them, so one of them holds two
// and losing it loses more than the one parity chunk covers. The walk restarts
// such a cluster one node at a time.
func TestTooFewFailureDomainsAreRestartedOneNodeAtATime(t *testing.T) {
	fleet := newDomainFleet(2).striped(2, 1, 1)
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 1)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message %q)", ops.Status.Phase, ops.Status.Message)
	}
	if fleet.mostDown != 1 {
		t.Errorf("%d nodes were down at once, want 1: a failure domain here holds two chunks "+
			"of a stripe", fleet.mostDown)
	}
}

// oneNodeAtATime walks the fleet to the end and fails the test when more than
// one node was down at once, for the reason given.
func oneNodeAtATime(t *testing.T, fleet *domainFleet, why string) {
	t.Helper()
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 1)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message %q)", ops.Status.Phase, ops.Status.Message)
	}
	if fleet.mostDown != 1 {
		t.Errorf("%d nodes were down at once, want 1: %s", fleet.mostDown, why)
	}
}

// As many failure domains as a stripe has chunks are too few as well. The
// control plane refuses the shutdown of the last node of a failure domain
// while the others of the domain are down, because two failure domains with an
// online node are below the floor of a 2+1 stripe, its two data chunks plus
// one. Taken as a batch, the last node of every failure domain had its
// shutdown refused.
func TestExactlyEnoughFailureDomainsAreRestartedOneNodeAtATime(t *testing.T) {
	oneNodeAtATime(t, newDomainFleet(3).striped(2, 1, 1),
		"with one failure domain down two are left, below the floor of three")
}

// The floor is kept by the failure domains left when every unit the storage
// can afford is down, so a fault tolerance of two takes two spare failure
// domains above the floor of a 2+2 stripe, its two data chunks plus one. Four
// leave two, and the walk takes one node at a time. Five leave three, and it
// takes a failure domain.
func TestAHigherFaultToleranceTakesMoreSpareDomains(t *testing.T) {
	oneNodeAtATime(t, newDomainFleet(4).striped(2, 2, 2),
		"two failure domains down leave two, below the floor of three")

	fleet := newDomainFleet(5).striped(2, 2, 2)
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message %q)", ops.Status.Phase, ops.Status.Message)
	}
	if fleet.mostDown != 2 || fleet.domainsDown != 1 {
		t.Errorf("%d nodes down at once in %d failure domains, want the 2 of one domain: "+
			"two failure domains down leave three, the floor of a 2+2 stripe",
			fleet.mostDown, fleet.domainsDown)
	}
}

// A control plane that reports no fault tolerance is read as one that can
// afford one unit down, which is the safe reading: a mirror on two failure
// domains has one left for its two chunks, and is walked one node at a time.
func TestAnUnknownFaultToleranceIsReadAsOne(t *testing.T) {
	oneNodeAtATime(t, newDomainFleet(2).striped(1, 1, 0),
		"with one failure domain down one is left for the two chunks of a stripe")
}

// A cluster that is not in failure-domain mode places its chunks without
// regard to the index a node happens to carry, so the index groups nothing.
func TestAClusterOutsideFailureDomainModeIsRestartedOneNodeAtATime(t *testing.T) {
	fleet := newDomainFleet(3)
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, newTestCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 1)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message %q)", ops.Status.Phase, ops.Status.Message)
	}
	if fleet.mostDown != 1 {
		t.Errorf("%d nodes were down at once, want 1", fleet.mostDown)
	}
}

// The peer gate is drawn around the failure domain: a node that is not online
// in another failure domain holds the walk, and nothing is sent to the batch.
func TestANodeDownInAnotherFailureDomainHoldsTheBatch(t *testing.T) {
	fleet := newDomainFleet(3)
	fleet.status[nodeC1] = utils.NodeStatusOffline
	api := domainAPI(fleet)
	rec := &recorder{}
	r := newOpsReconciler(t, api, rec, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops, _ := reconcileOps(t, r, 8)
	if got := ops.Status.Step.State; got != string(stepCheckingPeers) {
		t.Errorf("step = %q, want the walk holding at CheckingPeers", got)
	}
	if len(fleet.shutdowns) != 0 {
		t.Errorf("the walk shut down %v while a node of another failure domain was offline",
			fleet.shutdowns)
	}
	if !rec.has(PeerNodeNotOnline) {
		t.Error("the walk held for a peer and said nothing")
	}
}

// A node of the batch that is already down does not hold the batch it belongs
// to, which is what lets a walk resumed with half a failure domain down go on.
func TestANodeOfTheBatchAlreadyDownDoesNotHoldIt(t *testing.T) {
	fleet := newDomainFleet(3)
	fleet.status[nodeA2] = utils.NodeStatusOffline
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (step %q, message %q)",
			ops.Status.Phase, ops.Status.Step.State, ops.Status.Message)
	}
	if slices.Contains(fleet.shutdowns, nodeA2) {
		t.Errorf("shutdowns = %v, want none for a-2, which was already offline", fleet.shutdowns)
	}
}

// The control plane has the last word on every shutdown. When it refuses a
// later node of a batch, the nodes already down are restarted without it, and
// the refused node is walked afterward: holding for it would leave part of a
// failure domain down for as long as the refusal lasts.
func TestARefusedShutdownEndsTheBatchAtTheNodesAlreadyDown(t *testing.T) {
	fleet := newDomainFleet(3)
	api := domainAPI(fleet)
	accept := api.shutdownNode
	refused := false
	api.shutdownNode = func(cluster, id string) error {
		if id == nodeA2 && !refused {
			refused = true
			return errors.New("409: the cluster is rebalancing")
		}
		return accept(cluster, id)
	}
	rec := &recorder{}
	r := newOpsReconciler(t, api, rec, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (step %q, message %q)",
			ops.Status.Phase, ops.Status.Step.State, ops.Status.Message)
	}
	wantRestarts := []string{nodeA1, nodeA2, nodeB1, nodeB2, nodeC1, nodeC2}
	if diff := cmp.Diff(wantRestarts, fleet.restarts); diff != "" {
		t.Errorf("the nodes were restarted in the wrong order (-want +got):\n%s", diff)
	}
	if fleet.domainsDown != 1 {
		t.Errorf("nodes were down in %d failure domains at once, want 1", fleet.domainsDown)
	}
	if !rec.has(BatchShortened) {
		t.Error("the batch was cut short and nothing said so")
	}
}

// A restart is asked for once per node. The control plane answers before the
// node's status moves, so the passes that follow still read every node of the
// batch as offline, and only the record of the call tells them it was made.
func TestEachNodeOfABatchIsAskedToRestartOnce(t *testing.T) {
	fleet := newDomainFleet(3)
	api := domainAPI(fleet)
	pending := map[string]bool{}
	api.restartNode = func(_, id string) error {
		fleet.restarts = append(fleet.restarts, id)
		pending[id] = true
		return nil
	}
	r := newOpsReconciler(t, api, &recorder{}, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	for pass := 1; pass <= 300; pass++ {
		ops, _ := reconcileOps(t, r, 1)
		if terminalOps(ops.Status.Phase) {
			break
		}
		// The restarts land ten passes after they were asked for.
		if pass%10 == 0 {
			for id := range pending {
				fleet.status[id] = utils.NodeStatusOnline
				delete(pending, id)
			}
		}
	}
	want := []string{nodeA1, nodeA2, nodeB1, nodeB2, nodeC1, nodeC2}
	if diff := cmp.Diff(want, fleet.restarts); diff != "" {
		t.Errorf("the restarts asked for were not one per node (-want +got):\n%s", diff)
	}
}

// status.message names the batch, which is what `kubectl describe scops` shows.
func TestTheWalkReportsABatchByItsRange(t *testing.T) {
	ops := newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart,
		func(o *simplyblockv1alpha2.StorageClusterOps) {
			o.Status.RollingRestart = &simplyblockv1alpha2.RollingRestartStatus{
				Nodes:     []string{nodeA1, nodeA2, nodeB1, nodeB2},
				NodeIndex: 2,
				BatchSize: 2,
			}
		})

	got := walkMessage(ops, string(stepRestartingNode))
	want := "Nodes 3-4/4: RestartingNode"
	if got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

// Regression: an object written before status.rollingRestart.batchSize existed
// carries none, and it is walked one node at a time as it was planned.
func TestAWalkPlannedBeforeBatchesIsWalkedOneNodeAtATime(t *testing.T) {
	fleet := newDomainFleet(3)
	ops := newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart,
		func(o *simplyblockv1alpha2.StorageClusterOps) {
			o.Status.RollingRestart = &simplyblockv1alpha2.RollingRestartStatus{
				Nodes: []string{nodeA1, nodeB1, nodeC1, nodeA2, nodeB2, nodeC2},
			}
		})
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, domainCluster(), ops)

	got := walkDomains(t, r, fleet, 1)
	if got.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message %q)", got.Status.Phase, got.Status.Message)
	}
	if fleet.mostDown != 1 {
		t.Errorf("%d nodes were down at once, want 1: the planned order does not list a "+
			"failure domain's nodes together", fleet.mostDown)
	}
}

// The peer gate is asked before every shutdown, not once per batch. A batch
// takes its nodes down one after another, minutes apart, and a node of another
// failure domain that fails in between is a chunk gone from stripes the next
// node of the batch holds a chunk of. The batch ends at the nodes already down.
func TestAPeerThatFailsMidBatchEndsTheBatch(t *testing.T) {
	fleet := newDomainFleet(3)
	api := domainAPI(fleet)
	accept, restart := api.shutdownNode, api.restartNode
	shutDownBesideAFailedPeer := false
	api.shutdownNode = func(cluster, id string) error {
		if id == nodeA2 && fleet.status[nodeB1] != utils.NodeStatusOnline {
			shutDownBesideAFailedPeer = true
		}
		err := accept(cluster, id)
		if id == nodeA1 {
			// b-1 fails as soon as a-1 has gone down.
			fleet.status[nodeB1] = utils.NodeStatusOffline
		}
		return err
	}
	api.restartNode = func(cluster, id string) error {
		if id == nodeA1 {
			// b-1 is back by the time the walk brings a-1 back.
			fleet.status[nodeB1] = utils.NodeStatusOnline
		}
		return restart(cluster, id)
	}
	rec := &recorder{}
	r := newOpsReconciler(t, api, rec, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (step %q, message %q)",
			ops.Status.Phase, ops.Status.Step.State, ops.Status.Message)
	}
	if shutDownBesideAFailedPeer {
		t.Error("a-2 was shut down while b-1, a node of another failure domain, was offline")
	}
	if !rec.has(BatchShortened) {
		t.Error("the batch was cut short and nothing said so")
	}
}

// The same question before the first shutdown of a batch: the gate was passed
// on the pass before, and a peer that failed since holds the walk with nothing
// of the batch down.
func TestAPeerThatFailsBeforeTheFirstShutdownHoldsTheBatch(t *testing.T) {
	fleet := newDomainFleet(3)
	rec := &recorder{}
	r := newOpsReconciler(t, domainAPI(fleet), rec, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	entered := false
	for pass := 0; pass < 20 && !entered; pass++ {
		ops, _ := reconcileOps(t, r, 1)
		entered = ops.Status.Step.State == string(stepShuttingDownNode)
	}
	if !entered || len(fleet.shutdowns) != 0 {
		t.Fatalf("the walk did not reach ShuttingDownNode with nothing down (shutdowns %v)",
			fleet.shutdowns)
	}
	fleet.status[nodeC1] = utils.NodeStatusOffline

	reconcileOps(t, r, 4)
	if len(fleet.shutdowns) != 0 {
		t.Errorf("the walk shut down %v after a node of another failure domain went offline",
			fleet.shutdowns)
	}
	if !rec.has(PeerNodeNotOnline) {
		t.Error("the walk held for a peer and said nothing")
	}
}

// A walk of one node at a time keeps no record per node. It is what a cluster
// without failure domains gets, and it has to go on working against an API
// server whose CRD predates status.rollingRestart.calls and drops the field:
// the step's own claim is enough for one call per step, as it was before
// batches.
func TestAWalkOfOneNodeAtATimeKeepsNoCallRecords(t *testing.T) {
	fleet := newDomainFleet(3)
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, newTestCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	for pass := 1; pass <= 400; pass++ {
		ops, _ := reconcileOps(t, r, 1)
		if walk := ops.Status.RollingRestart; walk != nil && len(walk.Calls) != 0 {
			t.Fatalf("pass %d recorded a call per node (%v) for a batch of one", pass, walk.Calls)
		}
		if terminalOps(ops.Status.Phase) {
			if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
				t.Fatalf("phase = %q, want Succeeded (message %q)", ops.Status.Phase, ops.Status.Message)
			}
			if len(fleet.shutdowns) != 6 || len(fleet.restarts) != 6 {
				t.Errorf("shutdowns %v, restarts %v: want each of the six nodes once",
					fleet.shutdowns, fleet.restarts)
			}
			return
		}
		fleet.settle()
	}
	t.Fatal("the walk did not finish")
}

// The budget of ShuttingDownNode is that of one shutdown. A batch makes one
// per node, one after another, and the step that had spent most of its budget
// on the first nodes failed on a later one with part of a failure domain down
// and nothing set to bring it back. Each shutdown the walk asks for starts the
// budget again.
func TestEachShutdownOfABatchStartsTheStepsBudgetAgain(t *testing.T) {
	fleet := newDomainFleet(3)
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	var ops *simplyblockv1alpha2.StorageClusterOps
	for pass := 0; pass < 20 && len(fleet.shutdowns) < 1; pass++ {
		ops, _ = reconcileOps(t, r, 1)
	}
	if len(fleet.shutdowns) != 1 {
		t.Fatalf("shutdowns = %v, want the first node of the batch down", fleet.shutdowns)
	}
	// Most of the budget has gone on the first node.
	nearly := metav1.NewTime(time.Now().Add(time.Minute))
	ops.Status.Step.Deadline = &nearly
	if err := r.Status().Update(context.Background(), ops); err != nil {
		t.Fatalf("moving the step's deadline: %v", err)
	}

	for pass := 0; pass < 20 && len(fleet.shutdowns) < 2; pass++ {
		ops, _ = reconcileOps(t, r, 1)
	}
	if len(fleet.shutdowns) != 2 {
		t.Fatalf("shutdowns = %v, want the second node of the batch asked", fleet.shutdowns)
	}
	deadline, bounded := ops.Status.Step.KubeDeadline()
	if !bounded {
		t.Fatal("the step carries no deadline")
	}
	if left := time.Until(deadline); left < nodeShutdownDeadline-time.Minute {
		t.Errorf("the second shutdown has %s of the step's budget left, want about %s",
			left.Round(time.Second), nodeShutdownDeadline)
	}
}

// stubbornFleet is a fleet whose named node answers a shutdown and stays
// online, which is what a call that did not move its node looks like.
func stubbornFleet(t *testing.T, stubborn string) (*domainFleet, *fakeControlPlane) {
	t.Helper()
	fleet := newDomainFleet(3)
	api := domainAPI(fleet)
	accept := api.shutdownNode
	api.shutdownNode = func(cluster, id string) error {
		if id == stubborn {
			fleet.shutdowns = append(fleet.shutdowns, id)
			return nil
		}
		return accept(cluster, id)
	}
	return fleet, api
}

// untilAsked reconciles until the walk has asked for count shutdowns.
func untilAsked(
	t *testing.T, r *StorageClusterOpsReconciler, fleet *domainFleet, count int,
) *simplyblockv1alpha2.StorageClusterOps {
	t.Helper()
	var ops *simplyblockv1alpha2.StorageClusterOps
	for pass := 0; pass < 20 && len(fleet.shutdowns) < count; pass++ {
		ops, _ = reconcileOps(t, r, 1)
	}
	if len(fleet.shutdowns) != count {
		t.Fatalf("shutdowns = %v, want %d asked", fleet.shutdowns, count)
	}
	return ops
}

// The budget starts again for a node's first shutdown and not for a call made
// again because the first did not move the node. A shutdown that never takes
// would otherwise push the deadline out on every lease, and the step, which
// cannot be aborted, would hold part of a failure domain down for good.
func TestAShutdownAskedAgainDoesNotStartTheBudgetAgain(t *testing.T) {
	fleet, api := stubbornFleet(t, nodeA2)
	r := newOpsReconciler(t, api, &recorder{}, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := untilAsked(t, r, fleet, 2)
	// The lease of the call for a-2 has run out, and so has most of the budget.
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	for i := range ops.Status.RollingRestart.Calls {
		ops.Status.RollingRestart.Calls[i].LeaseUntil = past
	}
	nearly := metav1.NewTime(time.Now().Add(time.Minute))
	ops.Status.Step.Deadline = &nearly
	if err := r.Status().Update(context.Background(), ops); err != nil {
		t.Fatalf("running the lease out: %v", err)
	}

	ops = untilAsked(t, r, fleet, 3)
	if fleet.shutdowns[2] != nodeA2 {
		t.Fatalf("shutdowns = %v, want a-2 asked again", fleet.shutdowns)
	}
	deadline, bounded := ops.Status.Step.KubeDeadline()
	if !bounded {
		t.Fatal("the step carries no deadline")
	}
	if left := time.Until(deadline); left > 2*time.Minute {
		t.Errorf("asking a-2 again left the step %s, want the minute it had",
			left.Round(time.Second))
	}
}

// A node the walk has already asked to shut down is on its way down, whatever
// its status still reads on the pass after the call. A peer that fails then
// does not cut it out of the batch: it would go down outside any batch, and
// nothing would restart it until the walk came round to it again.
func TestANodeAlreadyAskedIsNotCutOutOfTheBatch(t *testing.T) {
	fleet, api := stubbornFleet(t, nodeA2)
	rec := &recorder{}
	r := newOpsReconciler(t, api, rec, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	untilAsked(t, r, fleet, 2)
	fleet.status[nodeB1] = utils.NodeStatusOffline

	ops, _ := reconcileOps(t, r, 3)
	if got := ops.Status.RollingRestart.BatchSize; got != 2 {
		t.Errorf("batch size = %d, want the 2 nodes the walk asked to shut down", got)
	}
	if rec.has(BatchShortened) {
		t.Error("the batch was cut before a node that had already been asked to shut down")
	}
}

// cappedDomainCluster is a cluster in failure-domain mode whose owner lets
// that many workers restart at once.
func cappedDomainCluster(workers int32) *simplyblockv1alpha2.StorageCluster {
	return newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Spec.EnableFailureDomains = ptr.To(true)
		c.Spec.MaxConcurrentWorkerRestarts = ptr.To(workers)
	})
}

// spec.maxConcurrentWorkerRestarts is the owner's cap on workers down at once,
// and a rolling restart is one of the things that takes workers down. The walk
// took a whole failure domain whatever the cap said, so a cluster that states
// one worker at a time got that from a drain and a failure domain at a time
// from a rolling restart. A batch stops at the cap.
func TestTheWorkerCapEndsABatchInsideAFailureDomain(t *testing.T) {
	fleet := newDomainFleet(3)
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, cappedDomainCluster(1),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (step %q, message %q)",
			ops.Status.Phase, ops.Status.Step.State, ops.Status.Message)
	}
	if fleet.mostDown != 1 {
		t.Errorf("%d nodes were down at once under a cap of one worker, want 1", fleet.mostDown)
	}
	if len(fleet.restarts) != 6 {
		t.Errorf("restarts = %v, want each of the six nodes once", fleet.restarts)
	}
}

// The cap is a ceiling and not a batch size: a cap the failure domain fits
// under leaves the domain going down together.
func TestAWorkerCapTheFailureDomainFitsUnderChangesNothing(t *testing.T) {
	fleet := newDomainFleet(3)
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, cappedDomainCluster(2),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message %q)", ops.Status.Phase, ops.Status.Message)
	}
	if fleet.mostDown != 2 || fleet.domainsDown != 1 {
		t.Errorf("%d nodes down at once in %d failure domains, want the 2 of one domain",
			fleet.mostDown, fleet.domainsDown)
	}
}

// The cap counts workers, and the nodes of one worker go down with it. Two
// nodes on the two sockets of one host are one worker's worth, and a cap of
// one takes them together.
func TestTheWorkerCapCountsTwoNodesOfOneWorkerOnce(t *testing.T) {
	fleet := newDomainFleet(3)
	fleet.worker = map[string]string{nodeA1: "worker-a", nodeA2: "worker-a"}
	api := domainAPI(fleet)
	accept := api.shutdownNode
	downWithA1 := map[string]bool{}
	api.shutdownNode = func(cluster, id string) error {
		err := accept(cluster, id)
		if fleet.status[nodeA1] != utils.NodeStatusOnline {
			downWithA1[id] = true
		}
		return err
	}
	r := newOpsReconciler(t, api, &recorder{}, cappedDomainCluster(1),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (message %q)", ops.Status.Phase, ops.Status.Message)
	}
	if !downWithA1[nodeA2] {
		t.Error("the two nodes of one worker were restarted apart under a cap of one worker")
	}
	if fleet.mostDown != 2 {
		t.Errorf("%d nodes were down at once, want the 2 of the shared worker and no more",
			fleet.mostDown)
	}
}

// An OutOfDate walk checks a node again when the walk reaches it. In a batch
// that is each node of the failure domain: one that became current since the
// plan is passed over and recorded as current, and the rest of its failure
// domain is restarted without it.
func TestANodeOfABatchThatBecameCurrentIsPassedOver(t *testing.T) {
	fleet := newDomainFleet(3)
	api := domainAPI(fleet)
	rec := &recorder{}
	objects := make([]client.Object, 0, 2+len(fleet.order))
	objects = append(objects, domainCluster(),
		rollingOps(simplyblockv1alpha2.RollingRestartSelectionOutOfDate))
	for _, id := range fleet.order {
		objects = append(objects, aStorageNode("node-"+id, id, ptr.To(false)))
	}
	r := newOpsReconciler(t, api, rec, objects...)

	// The walk is planned over all six nodes before one of them moves.
	for pass := 0; ; pass++ {
		planned, _ := reconcileOps(t, r, 1)
		if planned.Status.RollingRestart != nil {
			if len(planned.Status.RollingRestart.Nodes) != 6 {
				t.Fatalf("planned %v, want all six nodes", planned.Status.RollingRestart.Nodes)
			}
			break
		}
		if pass > 20 {
			t.Fatal("the walk was not planned")
		}
	}
	markCurrent(t, r, "node-"+nodeB2)

	ops := walkDomains(t, r, fleet, 3)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (step %q, message %q)",
			ops.Status.Phase, ops.Status.Step.State, ops.Status.Message)
	}
	if diff := cmp.Diff([]string{nodeB2}, ops.Status.RollingRestart.Current); diff != "" {
		t.Errorf("the walk's record of current nodes is wrong (-want +got):\n%s", diff)
	}
	if slices.Contains(fleet.shutdowns, nodeB2) || slices.Contains(fleet.restarts, nodeB2) {
		t.Errorf("shutdowns = %v, restarts = %v, want the current node left alone",
			fleet.shutdowns, fleet.restarts)
	}
	if len(fleet.shutdowns) != 5 || len(fleet.restarts) != 5 {
		t.Errorf("shutdowns = %v, restarts = %v, want one of each for the five other nodes",
			fleet.shutdowns, fleet.restarts)
	}
	if fleet.mostDown != 2 || fleet.domainsDown != 1 {
		t.Errorf("%d node(s) in %d failure domain(s) were down at once, want 2 in 1",
			fleet.mostDown, fleet.domainsDown)
	}
	if rec.count(NodeRestarted) != 5 || rec.count(NodeCurrent) != 1 {
		t.Errorf("NodeRestarted = %d, NodeCurrent = %d, want 5 and 1",
			rec.count(NodeRestarted), rec.count(NodeCurrent))
	}
}

// An OutOfDate walk of a fleet that is all current plans no node. The plan sized
// its first batch from its first node, which an empty plan does not have, and
// in failure-domain mode every pass of the operation panicked there.
func TestAnOutOfDateWalkOfACurrentFleetWithDomainsRestartsNothing(t *testing.T) {
	fleet := newDomainFleet(3)
	api := domainAPI(fleet)
	objects := make([]client.Object, 0, 2+len(fleet.order))
	objects = append(objects, domainCluster(),
		rollingOps(simplyblockv1alpha2.RollingRestartSelectionOutOfDate))
	for _, id := range fleet.order {
		objects = append(objects, aStorageNode("node-"+id, id, ptr.To(true)))
	}
	r := newOpsReconciler(t, api, &recorder{}, objects...)

	ops, _ := reconcileOps(t, r, 10)
	if ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (step %q, message %q)",
			ops.Status.Phase, ops.Status.Step.State, ops.Status.Message)
	}
	if len(fleet.shutdowns) != 0 || len(fleet.restarts) != 0 {
		t.Errorf("shutdowns = %v, restarts = %v, want none", fleet.shutdowns, fleet.restarts)
	}
	if !strings.Contains(ops.Status.Message, "every node runs its desired images") {
		t.Errorf("message = %q, want it to say why nothing was restarted", ops.Status.Message)
	}
}

// Shortening a batch to the nodes before one that is not in it, or is its
// first, would write a size the CRD refuses on every later write.
func TestABatchIsNotShortenedToNothing(t *testing.T) {
	fleet := newDomainFleet(3)
	rec := &recorder{}
	ops := newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart)
	r := newOpsReconciler(t, domainAPI(fleet), rec, domainCluster(), ops)
	refusal := errors.New("409: refused")

	for _, nodeID := range []string{nodeB1, nodeA1} {
		err := r.shortenBatch(t.Context(), ops, []string{nodeA1, nodeA2}, nodeID, refusal)
		if !errors.Is(err, refusal) {
			t.Errorf("shortening before %s returned %v, want the refusal itself", nodeID, err)
		}
	}
	if rec.has(BatchShortened) {
		t.Error("a batch was reported shortened to no node")
	}
}

// A node of the batch whose removal starts after the batch was sized is not
// walked, and it is no longer a node the batch takes down: it is a removal
// running beside the walk, which holds it like any other. The batch's members
// were left out of the peer check whatever they had become, so the walk went
// on taking the rest of the failure domain down beside the removal.
func TestANodeOfTheBatchThatStartedLeavingIsAPeerAgain(t *testing.T) {
	batch := []string{nodeA1, nodeA2}
	fleet := func(statusOfA2 string) []utils.NodeStatusResponse {
		return []utils.NodeStatusResponse{
			{UUID: nodeA1, Status: utils.NodeStatusOnline},
			{UUID: nodeA2, Status: statusOfA2},
			{UUID: nodeB1, Status: utils.NodeStatusOnline},
		}
	}

	for _, status := range []string{
		utils.NodeStatusPendingRemoval, utils.NodeStatusMigratingDevices,
		utils.NodeStatusMigratingLvols, utils.NodeStatusInRemoval, utils.NodeStatusRemovedFailed,
	} {
		if offline := peersNotOnline(fleet(status), batch); len(offline) != 1 {
			t.Errorf("a batch member that is %s holds the walk as %v, want it named once", status, offline)
		}
	}
	for _, status := range []string{
		utils.NodeStatusOffline, utils.NodeStatusInShutdown, utils.NodeStatusInRestart, utils.NodeStatusRemoved,
	} {
		if offline := peersNotOnline(fleet(status), batch); len(offline) != 0 {
			t.Errorf("a batch member that is %s holds its own batch: %v", status, offline)
		}
	}
}

// The records of the calls made for a batch are a step's data, as its claim
// is, and they go with the step. A record of the step before, left for the
// next step to tell apart from its own, is state the state machine does not
// hold: nothing of a step outlives the transition out of it.
func TestTheRecordsOfAStepGoWithTheStep(t *testing.T) {
	fleet := newDomainFleet(3)
	r := newOpsReconciler(t, domainAPI(fleet), &recorder{}, domainCluster(),
		newTestOps(simplyblockv1alpha2.StorageClusterOpsActionRollingRestart))

	// The steps the batch was seen holding records in.
	recorded := map[string]bool{}
	for pass := 0; pass < 40 && len(recorded) < 2; pass++ {
		ops, _ := reconcileOps(t, r, 1)
		if ops.Status.RollingRestart == nil {
			continue
		}
		for _, made := range ops.Status.RollingRestart.Calls {
			recorded[ops.Status.Step.State] = true
			if string(made.Step) != ops.Status.Step.State {
				t.Fatalf("step %s holds a record of the call for node %s in step %s",
					ops.Status.Step.State, made.Node, made.Step)
			}
		}
	}
	if len(recorded) < 2 {
		t.Fatalf("the batch recorded calls in %d step(s), want two, so that one followed another",
			len(recorded))
	}
}
