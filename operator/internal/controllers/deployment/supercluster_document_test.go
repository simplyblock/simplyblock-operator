// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Validation of a document that describes a supercluster: two or more node
// sets, each becoming a member cluster (design-superclusters.md §5.1 to §5.3).
// What spans one cluster spans one node set, and each node set is held to the
// limits of a cluster.

package deployment

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// aNodeSet is one node set of one group on the given workers, on the given
// interfaces, with three block devices per worker.
func aNodeSet(name, mgmt string, workerNames ...string) simplyblockv1alpha2.NodeSet {
	return simplyblockv1alpha2.NodeSet{
		Name: name,
		Groups: []simplyblockv1alpha2.NodeGroup{{
			Name:           "group-1",
			Workers:        workerNames,
			MgmtInterface:  mgmt,
			DataInterfaces: []string{mgmt + "-data"},
			Devices: &simplyblockv1alpha2.DeviceSelection{
				Block: []string{"/dev/sdb", "/dev/sdc", "/dev/sdd"},
			},
		}},
	}
}

// aSuperclusterDocument is a draft of two node sets of one worker each, on two
// different networks, as single-node members striped 1+1 across two of their
// three block devices, the third being the journal device block devices need.
func aSuperclusterDocument(
	mutate func(*simplyblockv1alpha2.ClusterDeploymentConfig),
) *simplyblockv1alpha2.ClusterDeploymentConfig {
	return aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Approved = false
		c.Spec.Cluster.ClusterMode = simplyblockv1alpha2.ClusterModeSingle
		c.Spec.Cluster.EnableJournalDevice = ptr.To(true)
		c.Spec.Cluster.Stripe = &simplyblockv1alpha2.StripeSpec{
			DataChunks: ptr.To(int32(1)), ParityChunks: ptr.To(int32(1)),
		}
		c.Spec.NodeSets = []simplyblockv1alpha2.NodeSet{
			aNodeSet("fast", "eth1", "worker-1"),
			aNodeSet("dense", "eth3", "worker-2"),
		}
		if mutate != nil {
			mutate(c)
		}
	})
}

func TestADocumentOfTwoSingleNodeMembersOnTwoNetworksIsValid(t *testing.T) {
	if found := findingsOf(t, aSuperclusterDocument(nil), workers("worker-1", "worker-2")...); len(found) > 0 {
		t.Errorf("findings = %+v, want none", found)
	}
}

// The erasure-coding minimum is a member's, since a member stripes across its
// own nodes alone: four workers of 1+1 are enough for one cluster and not for a
// member of three and a member of one.
func TestTheStripeMinimumIsCheckedPerMember(t *testing.T) {
	config := aSuperclusterDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Cluster.ClusterMode = ""
		c.Spec.Cluster.Stripe = &simplyblockv1alpha2.StripeSpec{
			DataChunks: ptr.To(int32(1)), ParityChunks: ptr.To(int32(1)),
		}
		c.Spec.NodeSets = []simplyblockv1alpha2.NodeSet{
			aNodeSet("fast", "eth1", "worker-1", "worker-2", "worker-3"),
			aNodeSet("dense", "eth1", "worker-4"),
		}
	})

	found := only(t, findingsOf(t, config, workers("worker-1", "worker-2", "worker-3", "worker-4")...),
		StripeBelowMinimumNodes)
	if !strings.Contains(found.message, "dense") {
		t.Errorf("the finding does not name the node set that is short: %s", found.message)
	}
}

// A cluster holds at most 32 storage nodes, a member as much as any other.
func TestANodeSetOverTheStorageNodeLimitIsReported(t *testing.T) {
	names := make([]string, 0, 33)
	for i := 1; i <= 33; i++ {
		names = append(names, fmt.Sprintf("worker-%d", i))
	}
	for _, sets := range [][]simplyblockv1alpha2.NodeSet{
		{aNodeSet("large", "eth1", names...)},
		{aNodeSet("large", "eth1", names...), aNodeSet("small", "eth1", "worker-99")},
	} {
		config := aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
			c.Spec.Approved = false
			c.Spec.NodeSets = sets
		})

		var limit *finding
		for _, f := range findingsOf(t, config, workers(append(names, "worker-99")...)...) {
			if f.reason == MemberTooLarge {
				limit = &f
			}
		}
		if limit == nil || !strings.Contains(limit.message, "large") || !strings.Contains(limit.message, "33") {
			t.Errorf("%d node sets: MemberTooLarge = %+v, want it to name node set large and its 33 nodes", len(sets), limit)
		}
	}
}

// A member is named <cluster>-<nodeset>-<suffix>, which a StorageCluster name
// must hold to, so a document whose names do not fit says so before approval.
func TestAMemberNameThatCannotBeANameIsReported(t *testing.T) {
	config := aSuperclusterDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Cluster.Name = strings.Repeat("c", 50)
		c.Spec.NodeSets[1].Name = "a-long-node-set"
	})

	found := only(t, findingsOf(t, config, workers("worker-1", "worker-2")...), MemberNameInvalid)
	if !strings.Contains(found.message, "a-long-node-set") {
		t.Errorf("the finding does not name the node set: %s", found.message)
	}
}

// Every cluster records workload names of its own (§6.1) and members share
// their supercluster's (§6.2), so a namespace holding a cluster takes another.
func TestADocumentBesideAnotherClusterIsValid(t *testing.T) {
	occupant := &simplyblockv1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Name: "already-there", Namespace: theNamespace}}
	objects := append(workers("worker-1", "worker-2"), occupant, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "unused"}})

	if found := findingsOf(t, aSuperclusterDocument(nil), objects...); len(found) > 0 {
		t.Errorf("findings = %+v, want none", found)
	}
}

// expandingDocument is an approved supercluster document, as CreatingCluster
// reads it.
func expandingDocument() *simplyblockv1alpha2.ClusterDeploymentConfig {
	return aSuperclusterDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Approved = true
	})
}

func readCluster(t *testing.T, r client.Reader, name string) *simplyblockv1alpha2.StorageCluster {
	t.Helper()
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: theNamespace, Name: name}, &cluster); err != nil {
		t.Fatalf("StorageCluster %s: %v", name, err)
	}
	return &cluster
}

func readDocument(t *testing.T, r client.Reader) *simplyblockv1alpha2.ClusterDeploymentConfig {
	t.Helper()
	var config simplyblockv1alpha2.ClusterDeploymentConfig
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: theNamespace, Name: "deployment"}, &config); err != nil {
		t.Fatalf("read the document: %v", err)
	}
	return &config
}

// §5.4: the supercluster is created before its members, each member's name is
// recorded before it is created, and each member is its node set's cluster.
func TestASuperclusterDocumentCreatesTheSuperclusterAndAMemberPerNodeSet(t *testing.T) {
	config := expandingDocument()
	r := reconcilerFor(t, append(workers("worker-1", "worker-2"), config)...)

	if done, err := r.createCluster(context.Background(), config); err != nil || !done {
		t.Fatalf("createCluster: done=%v err=%v", done, err)
	}

	if supercluster := readCluster(t, r, theCluster); supercluster.Spec.Supercluster == nil {
		t.Errorf("StorageCluster %s is not a supercluster", theCluster)
	}
	recorded := readDocument(t, r)
	if recorded.Status.ClusterRef != theCluster {
		t.Errorf("status.clusterRef = %q, want the supercluster", recorded.Status.ClusterRef)
	}
	if len(recorded.Status.Members) != 2 {
		t.Fatalf("status.members = %+v, want one per node set", recorded.Status.Members)
	}
	for _, entry := range recorded.Status.Members {
		if !strings.HasPrefix(entry.Cluster, theCluster+"-"+entry.NodeSet+"-") || len(entry.Cluster) != len(theCluster+"-"+entry.NodeSet+"-xyz") {
			t.Errorf("member of node set %s is named %q, want %s-%s-<suffix>", entry.NodeSet, entry.Cluster, theCluster, entry.NodeSet)
		}
		member := readCluster(t, r, entry.Cluster)
		if member.Spec.SuperclusterRef != theCluster {
			t.Errorf("member %s names supercluster %q", member.Name, member.Spec.SuperclusterRef)
		}
		if member.Spec.ClusterMode != simplyblockv1alpha2.ClusterModeSingle ||
			member.Spec.DeviceClass != simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock {
			t.Errorf("member %s: mode %q class %q, want the template's Single and its node set's block",
				member.Name, member.Spec.ClusterMode, member.Spec.DeviceClass)
		}
	}
}

// A retry after a crash creates the members it recorded rather than drawing
// new names, so no second member of a node set is ever created.
func TestARetriedCreationCreatesTheRecordedMembers(t *testing.T) {
	config := expandingDocument()
	config.Status.Members = []simplyblockv1alpha2.ExpansionMember{
		{NodeSet: "fast", Cluster: theCluster + "-fast-kqv"},
		{NodeSet: "dense", Cluster: theCluster + "-dense-abc"},
	}
	r := reconcilerFor(t, append(workers("worker-1", "worker-2"), config)...)

	if done, err := r.createCluster(context.Background(), config); err != nil || !done {
		t.Fatalf("createCluster: done=%v err=%v", done, err)
	}

	var clusters simplyblockv1alpha2.StorageClusterList
	if err := r.List(context.Background(), &clusters); err != nil {
		t.Fatalf("list the clusters: %v", err)
	}
	names := map[string]bool{}
	for _, cluster := range clusters.Items {
		names[cluster.Name] = true
	}
	if len(names) != 3 || !names[theCluster+"-fast-kqv"] || !names[theCluster+"-dense-abc"] {
		t.Errorf("clusters = %v, want the supercluster and the two recorded members", names)
	}
}

// expandedMembers is the document after CreatingCluster, with its two members.
func expandedMembers(uuids bool) (*simplyblockv1alpha2.ClusterDeploymentConfig, []client.Object) {
	config := expandingDocument()
	config.Status.ClusterRef = theCluster
	config.Status.Members = []simplyblockv1alpha2.ExpansionMember{
		{NodeSet: "fast", Cluster: theCluster + "-fast-kqv"},
		{NodeSet: "dense", Cluster: theCluster + "-dense-abc"},
	}
	objects := workers("worker-1", "worker-2")
	for i, entry := range config.Status.Members {
		member := aCluster(func(c *simplyblockv1alpha2.StorageCluster) {
			c.Name = entry.Cluster
			c.Spec.SuperclusterRef = theCluster
			c.Status.UUID = ""
			if uuids || i == 0 {
				c.Status.UUID = "uuid-" + entry.NodeSet
			}
		})
		objects = append(objects, member)
	}
	return config, append(objects, config)
}

func TestAwaitingTheClusterWaitsForEveryMember(t *testing.T) {
	config, objects := expandedMembers(false)
	r := reconcilerFor(t, objects...)

	if done, err := r.awaitCluster(context.Background(), config); err != nil || done {
		t.Errorf("awaitCluster = %v, %v with one member uncreated, want to wait", done, err)
	}
}

// setNodePhase sets the phase of every node on the worker.
func setNodePhase(t *testing.T, r client.Client, worker string, phase simplyblockv1alpha2.StorageNodePhase) {
	t.Helper()
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(context.Background(), &nodes); err != nil {
		t.Fatalf("list the nodes: %v", err)
	}
	for i := range nodes.Items {
		if nodes.Items[i].Spec.WorkerNode == worker {
			nodes.Items[i].Status.Phase = phase
			if err := r.Update(context.Background(), &nodes.Items[i]); err != nil {
				t.Fatalf("update node: %v", err)
			}
		}
	}
}

// nodeOwners maps every worker that has a node to the cluster the node is in.
func nodeOwners(t *testing.T, r client.Reader) map[string]string {
	t.Helper()
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(context.Background(), &nodes); err != nil {
		t.Fatalf("list the nodes: %v", err)
	}
	owners := map[string]string{}
	for _, node := range nodes.Items {
		owners[node.Spec.WorkerNode] = node.Spec.ClusterRef
	}
	return owners
}

// §5.4: a member's first node adds reboot its workers on OpenShift, so the
// second member's nodes are created only once the first member's are online,
// and each member gets the nodes of its own node set.
func TestEachMemberGetsItsNodesOnceTheEarlierMembersNodesAreOnline(t *testing.T) {
	config, objects := expandedMembers(true)
	r := reconcilerFor(t, objects...)

	if done, err := r.createNodes(context.Background(), config); err != nil || done {
		t.Fatalf("createNodes = %v, %v with the first member's node not online, want to wait", done, err)
	}
	if owners := nodeOwners(t, r); len(owners) != 1 || owners["worker-1"] != theCluster+"-fast-kqv" {
		t.Fatalf("nodes by worker = %v, want worker-1 in the fast member alone", owners)
	}
	if got := readDocument(t, r).Status.NodeRefs; len(got) != 1 {
		t.Errorf("status.nodeRefs = %v, want the first member's node", got)
	}

	setNodePhase(t, r.Client, "worker-1", simplyblockv1alpha2.StorageNodePhaseOnline)
	if done, err := r.createNodes(context.Background(), readDocument(t, r)); err != nil || !done {
		t.Fatalf("createNodes = %v, %v with the first member's node online, want done", done, err)
	}
	owners := nodeOwners(t, r)
	if owners["worker-1"] != theCluster+"-fast-kqv" || owners["worker-2"] != theCluster+"-dense-abc" || len(owners) != 2 {
		t.Errorf("nodes by worker = %v, want worker-1 in the fast member and worker-2 in the dense one", owners)
	}
	if got := readDocument(t, r).Status.NodeRefs; len(got) != 2 {
		t.Errorf("status.nodeRefs = %v, want both members' nodes", got)
	}
}

// A later member whose nodes exist keeps them on record when an earlier
// member's node goes offline: the gate holds back creation, and the record
// still names every node the document built.
func TestAnEarlierMemberGoingOfflineKeepsTheLaterMembersNodesOnRecord(t *testing.T) {
	config, objects := expandedMembers(true)
	r := reconcilerFor(t, objects...)
	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	setNodePhase(t, r.Client, "worker-1", simplyblockv1alpha2.StorageNodePhaseOnline)
	if _, err := r.createNodes(context.Background(), readDocument(t, r)); err != nil {
		t.Fatalf("createNodes: %v", err)
	}

	setNodePhase(t, r.Client, "worker-1", simplyblockv1alpha2.StorageNodePhaseOffline)
	if _, err := r.createNodes(context.Background(), readDocument(t, r)); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	if got := readDocument(t, r).Status.NodeRefs; len(got) != 2 {
		t.Errorf("status.nodeRefs = %v, want both members' nodes", got)
	}
}

// CreatingNodes waits for every member before the last to come online, so its
// deadline grows by one activation's worth per such member, and a document of
// one cluster keeps the deadline it had.
func TestCreatingNodesIsGivenTimeForEveryEarlierMember(t *testing.T) {
	for _, tc := range []struct {
		members int
		want    time.Duration
	}{
		{1, creatingNodesDeadline},
		{4, creatingNodesDeadline + 3*activatingDeadline},
	} {
		onEnter := expansionGraph(tc.members).States[stepCreatingNodes].OnEnter
		got, err := onEnter(context.Background(), stepAwaitingCluster, stepCreatingNodes)
		if err != nil || got != tc.want {
			t.Errorf("%d member(s): deadline = %v, %v, want %v", tc.members, got, err, tc.want)
		}
	}
}

// A member is activated once its own nodes are online, without waiting for the
// other members, and the step finishes with the last.
func TestEachMemberIsActivatedOnceItsNodesAreOnline(t *testing.T) {
	config, objects := expandedMembers(true)
	r := reconcilerFor(t, objects...)
	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	setNodePhase(t, r.Client, "worker-1", simplyblockv1alpha2.StorageNodePhaseOnline)
	if _, err := r.createNodes(context.Background(), readDocument(t, r)); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	config = readDocument(t, r)

	activations := func() map[string]bool {
		var ops simplyblockv1alpha2.StorageClusterOpsList
		if err := r.List(context.Background(), &ops); err != nil {
			t.Fatalf("list the operations: %v", err)
		}
		out := map[string]bool{}
		for _, op := range ops.Items {
			out[op.Spec.ClusterRef] = true
		}
		return out
	}

	if done, err := r.activateCluster(context.Background(), config); err != nil || done {
		t.Fatalf("activateCluster = %v, %v with one member's node offline, want to wait", done, err)
	}
	if got := activations(); !got[theCluster+"-fast-kqv"] || got[theCluster+"-dense-abc"] {
		t.Errorf("activated %v, want the fast member alone", got)
	}

	setNodePhase(t, r.Client, "worker-2", simplyblockv1alpha2.StorageNodePhaseOnline)
	if done, err := r.activateCluster(context.Background(), config); err != nil || !done {
		t.Fatalf("activateCluster = %v, %v with every node online, want done", done, err)
	}
	if got := activations(); len(got) != 2 {
		t.Errorf("activated %v, want both members", got)
	}
}

// Holding the Activating deadline for a node that is still being provisioned
// must not hold the step itself, or a member whose nodes are online waits for
// another member's.
func TestAMemberIsActivatedWhileAnotherMembersNodeIsBeingProvisioned(t *testing.T) {
	ctx := context.Background()
	config, objects := expandedMembers(true)
	r := reconcilerFor(t, objects...)
	if _, err := r.createNodes(ctx, config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	setNodePhase(t, r.Client, "worker-1", simplyblockv1alpha2.StorageNodePhaseOnline)
	if _, err := r.createNodes(ctx, readDocument(t, r)); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	setNodePhase(t, r.Client, "worker-2", simplyblockv1alpha2.StorageNodePhaseProvisioning)
	underADeadline(t, r, time.Now().Add(30*time.Minute))
	config = withActivatingStep(t, r, readDocument(t, r), time.Now().Add(-time.Minute))

	if _, err := r.expand(ctx, config); err != nil {
		t.Fatalf("expand: %v", err)
	}

	var ops simplyblockv1alpha2.StorageClusterOpsList
	if err := r.List(ctx, &ops); err != nil {
		t.Fatalf("list the operations: %v", err)
	}
	if len(ops.Items) != 1 || ops.Items[0].Spec.ClusterRef != theCluster+"-fast-kqv" {
		t.Errorf("%d activations were asked for; want the fast member's alone, whose node is online "+
			"while the dense member's is being provisioned", len(ops.Items))
	}
	held := readDocument(t, r)
	if held.Status.Phase != simplyblockv1alpha2.ClusterDeploymentConfigPhaseExpanding {
		t.Errorf("phase = %q (%s), want Expanding while a node is on its way",
			held.Status.Phase, held.Status.Message)
	}
	if deadline, has := held.Status.Step.KubeDeadline(); !has || !deadline.After(time.Now()) {
		t.Errorf("the step's deadline was left at %v", deadline)
	}
}

// prunedMembers is a client against an apiserver whose ClusterDeploymentConfig
// schema predates status.members: it drops the field from every status write,
// as pruning does, without an error.
func prunedMembers(t *testing.T, objects ...client.Object) *ClusterDeploymentConfigReconciler {
	t.Helper()
	r := reconcilerFor(t, objects...)
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(
			ctx context.Context, c client.Client, subResource string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if config, ok := obj.(*simplyblockv1alpha2.ClusterDeploymentConfig); ok {
				config.Status.Members = nil
			}
			return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		},
	})
	return r
}

// A member's name has to be on record before the member is created, or a later
// pass draws another and creates a second member of the node set. A record the
// apiserver dropped, as one with an older schema does, stops the expansion and
// creates no member.
func TestAMemberRecordThatDoesNotStickCreatesNoMember(t *testing.T) {
	config := expandingDocument()
	r := prunedMembers(t, append(workers("worker-1", "worker-2"), config)...)

	if _, err := r.createCluster(context.Background(), config); err == nil || !strings.Contains(err.Error(), "status.members") {
		t.Errorf("createCluster = %v, want an error naming status.members", err)
	}

	var clusters simplyblockv1alpha2.StorageClusterList
	if err := r.List(context.Background(), &clusters); err != nil {
		t.Fatalf("list the clusters: %v", err)
	}
	for _, cluster := range clusters.Items {
		if cluster.Spec.SuperclusterRef != "" {
			t.Errorf("member %s was created without its name on record", cluster.Name)
		}
	}
}

// The steps after CreatingCluster read the members off the record, and one
// that holds none is not a supercluster with nothing to wait for.
func TestTheLaterStepsRefuseASuperclusterWithoutItsMemberRecord(t *testing.T) {
	config, objects := expandedMembers(true)
	config.Status.Members = config.Status.Members[:1]
	r := reconcilerFor(t, objects...)

	if _, err := r.awaitCluster(context.Background(), config); err == nil {
		t.Error("awaitCluster passed with a node set's member missing from the record")
	}
	if _, err := r.createNodes(context.Background(), config); err == nil {
		t.Error("createNodes passed with a node set's member missing from the record")
	}
	if _, err := r.activateCluster(context.Background(), config); err == nil {
		t.Error("activateCluster passed with a node set's member missing from the record")
	}
}

// A logical block-device node carries its journal in a partition carved from
// its own smallest device by default (the journal split), and the split is per
// node, so it holds with several storage nodes per worker too. A document
// without a dedicated journal device therefore draws no finding, whatever the
// node count, and neither does one with it.
func TestBlockDevicesWithoutAJournalDeviceAreAccepted(t *testing.T) {
	config := aSuperclusterDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Cluster.EnableJournalDevice = ptr.To(false)
	})
	for _, nodes := range []int32{1, 2} {
		config.Spec.Cluster.NodesPerSocket = ptr.To(nodes)
		for _, journal := range []bool{false, true} {
			config.Spec.Cluster.EnableJournalDevice = ptr.To(journal)
			for _, f := range findingsOf(t, config, workers("worker-1", "worker-2")...) {
				if strings.Contains(strings.ToLower(f.message), "journal") {
					t.Errorf("finding %+v with %d nodes per worker and enableJournalDevice=%v, want "+
						"none about the journal", f, nodes, journal)
				}
			}
		}
	}
}

// secondWorker is the second worker of the fixtures, which the dense member's
// node runs on in a members document.
const secondWorker = "worker-2"

// membersWithNodes is the members document with one node for each member, as
// CreatingNodes leaves it once the first member's node is online.
func membersWithNodes(t *testing.T) (*simplyblockv1alpha2.ClusterDeploymentConfig, *ClusterDeploymentConfigReconciler) {
	t.Helper()
	config, objects := expandedMembers(true)
	r := reconcilerFor(t, objects...)
	if _, err := r.createNodes(context.Background(), config); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	setNodePhase(t, r.Client, "worker-1", simplyblockv1alpha2.StorageNodePhaseOnline)
	if _, err := r.createNodes(context.Background(), readDocument(t, r)); err != nil {
		t.Fatalf("createNodes: %v", err)
	}
	return readDocument(t, r), r
}

// Regression: second review of simplyblock-operator#1318. The requests of a
// members document are named by member, and the late finish looked for one
// named by the supercluster. It found none, and said another document had
// asked for activations this document had raised.
func TestALateActivationOfMembersSaysItAsked(t *testing.T) {
	ctx := context.Background()
	config, r := membersWithNodes(t)
	setNodePhase(t, r.Client, "worker-2", simplyblockv1alpha2.StorageNodePhaseOnline)
	config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))
	config.Status.Phase = simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed
	config.Status.Message = outlivedActivating
	if err := r.Status().Update(ctx, config); err != nil {
		t.Fatalf("fail the document: %v", err)
	}

	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if late := lateEvent(t, r); !strings.Contains(late, "the activation was asked for") {
		t.Errorf("the document asked for its members' activations and its event says otherwise: %s", late)
	}
}

// Regression: second review of simplyblock-operator#1318. A node that cannot
// be read holds the member it belongs to, and no other. Held by any member's
// missing node, a member whose own nodes were all removed waited where it had
// finished before, and the document failed on the Activating deadline.
func TestAMemberIsNotHeldByAnotherMembersNodeThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	config, r := membersWithNodes(t)
	setNodePhase(t, r.Client, "worker-1", simplyblockv1alpha2.StorageNodePhaseRemoved)
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes); err != nil {
		t.Fatalf("list the nodes: %v", err)
	}
	for i := range nodes.Items {
		if nodes.Items[i].Spec.WorkerNode == secondWorker {
			if err := r.Delete(ctx, &nodes.Items[i]); err != nil {
				t.Fatalf("delete the dense member's node: %v", err)
			}
		}
	}
	for emitted(r, "") { // drain what the node creation emitted
	}

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		t.Fatalf("activateCluster: %v", err)
	}
	if done {
		t.Error("the step finished although the dense member's node cannot be read")
	}
	recorder := r.Recorder.(*events.FakeRecorder)
	waits := 0
	for len(recorder.Events) > 0 {
		if strings.Contains(<-recorder.Events, AwaitingNodes) {
			waits++
		}
	}
	if waits != 1 {
		t.Errorf("%d members wait for the node that cannot be read, want the dense member alone", waits)
	}
}

// A member that waits for a node to leave one of its workers is not through,
// so the next member's nodes are not created yet.
func TestAMemberWaitingForALeavingNodeHoldsBackTheNext(t *testing.T) {
	config, objects := expandedMembers(true)
	fast := config.Status.Members[0].Cluster
	leaving := aNodeBuiltOnWorker1("worker-1")
	leaving.Name, leaving.Spec.ClusterRef = nodeName(fast, "worker-1", 0), fast
	leaving.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoving
	r := reconcilerFor(t, append(objects, leaving)...)

	if done, err := r.createNodes(context.Background(), config); err != nil || done {
		t.Fatalf("createNodes = %v, %v, want to wait", done, err)
	}
	if owner := nodeOwners(t, r)[secondWorker]; owner != "" {
		t.Errorf("%s has a node of %s, want none before the first member is through", secondWorker, owner)
	}
}

// A member's node can carry a later name of its slot, where the first one is
// held by a node that moved away. It is told to its member by that name too.
//
// Regression: simplyblock-operator#1327 merged with #1318. Only the first name
// was looked for, so the missing node was nobody's, and a member whose other
// nodes were all removed would have finished without it.
func TestAMembersNodeUnderALaterNameThatCannotBeReadIsItsOwn(t *testing.T) {
	ctx := context.Background()
	config, objects := expandedMembers(true)
	dense := config.Status.Members[1].Cluster
	moved := aNodeBuiltOnWorker1("worker-9")
	moved.Name, moved.Spec.ClusterRef = nodeName(dense, secondWorker, 0), dense
	later := nodeNameAt(dense, secondWorker, 0, 1)
	config.Status.NodeRefs = []string{later}
	r := reconcilerFor(t, append(objects, moved)...)

	if done, err := r.activateCluster(ctx, config); err != nil || done {
		t.Fatalf("activateCluster = %v, %v, want to wait", done, err)
	}
	if !emitted(r, "StorageNode "+later+" cannot be read") {
		t.Errorf("no event says that member %s waits for %s", dense, later)
	}
}

// A member the document records no node for is not finished by the nodes of
// the other members, and is not activated on their account either. The check
// for "every node was removed" counted the whole record, so such a member ended
// without an activation and without a word. Nothing of the document is known
// to be in that cluster, so the member waits and says so, and the step's
// deadline ends the wait.
func TestAMemberWithNoNodeOnRecordWaitsAndSaysSo(t *testing.T) {
	ctx := context.Background()
	config, r := membersWithNodes(t)
	setNodePhase(t, r.Client, "worker-2", simplyblockv1alpha2.StorageNodePhaseOnline)
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes); err != nil {
		t.Fatalf("list the nodes: %v", err)
	}
	var kept []string
	for i := range nodes.Items {
		if nodes.Items[i].Spec.WorkerNode != secondWorker {
			kept = append(kept, nodes.Items[i].Name)
		}
	}
	config.Status.NodeRefs = kept
	for emitted(r, "") { // drain what the node creation emitted
	}

	done, err := r.activateCluster(ctx, config)
	if err != nil {
		t.Fatalf("activateCluster: %v", err)
	}
	if done {
		t.Error("the step finished although the document records no node for one member")
	}
	if n := activationsAsked(t, r); n != 1 {
		t.Errorf("%d activations asked for, want the one of the member whose node is online", n)
	}
	waits := 0
	recorder := r.Recorder.(*events.FakeRecorder)
	for len(recorder.Events) > 0 {
		if e := <-recorder.Events; strings.Contains(e, AwaitingNodes) &&
			strings.Contains(e, config.Status.Members[1].Cluster) {
			waits++
		}
	}
	if waits != 1 {
		t.Errorf("%d events say that the member has no node on record, want one", waits)
	}
}

// A members document has one activation request for each member. When another
// document holds one of them, the late finish says for how many clusters this
// document asked. It said "the activation was asked for" for all of them.
func TestALateActivationOfMembersSaysForHowManyItAsked(t *testing.T) {
	ctx := context.Background()
	config, r := membersWithNodes(t)
	setNodePhase(t, r.Client, "worker-2", simplyblockv1alpha2.StorageNodePhaseOnline)
	another := &simplyblockv1alpha2.StorageClusterOps{
		ObjectMeta: metav1.ObjectMeta{
			Name: config.Status.Members[1].Cluster + "-activate", Namespace: config.Namespace,
		},
		Spec: simplyblockv1alpha2.StorageClusterOpsSpec{
			ClusterRef: config.Status.Members[1].Cluster,
			Action:     simplyblockv1alpha2.StorageClusterOpsActionActivate,
		},
	}
	if err := r.Create(ctx, another); err != nil {
		t.Fatalf("create the other document's request: %v", err)
	}
	config = withActivatingStep(t, r, config, time.Now().Add(-time.Minute))
	config.Status.Phase = simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed
	config.Status.Message = outlivedActivating
	if err := r.Status().Update(ctx, config); err != nil {
		t.Fatalf("fail the document: %v", err)
	}

	if _, err := r.Reconcile(ctx, requestFor(config)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if late := lateEvent(t, r); !strings.Contains(late, "asked for 1 of its 2 clusters") {
		t.Errorf("the document asked for one member's activation of two and its event says: %s", late)
	}
}
