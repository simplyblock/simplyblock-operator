// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Relocating a node onto another worker.
//
// A migration moves the SPDK process and nothing else: the node keeps its backend
// UUID, its partitions, and its logical volumes, and what changes is the machine
// it runs on. The four steps are ordered the way they are because each of them
// guards the next — the target is put into the storage plane and its name made
// resolvable before the restart is aimed at it, the departure is observed before
// the promote, and the Kubernetes view is re-pointed only once the promote has
// landed.
//
// The promote is the point of no return, so the things that can be refused are
// refused before it: a target that is not a node of this cluster, one that is not
// Ready, and a node that is not back online.
//
// design-storagenode.md §9.

package node

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	atlaskube "github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// aRelocation is the operation these cases run, aimed at opsTarget.
func aRelocation() *simplyblockv1alpha2.StorageNodeOps {
	ops := anOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate)
	ops.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	return ops
}

// aReadyStoragePod is the storage-node pod on one worker, running and ready,
// which is what Preparing waits for before it asks about DNS.
func aReadyStoragePod(worker string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "storage-node-" + worker,
			Namespace: opsNamespace,
			Labels: map[string]string{
				atlaskube.LabelApp:            atlaskube.AppStorageNode,
				atlaskube.LabelStorageNodeSet: opsCluster,
			},
		},
		Spec: corev1.PodSpec{NodeName: worker},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	return pod
}

// aPublishedName is the EndpointSlice entry the control plane resolves the
// worker's node_address through.
func aPublishedName(workers ...string) *discoveryv1.EndpointSlice {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      atlaskube.StorageNodeSetAPIEndpointSliceName(opsCluster),
			Namespace: opsNamespace,
		},
		AddressType: discoveryv1.AddressTypeIPv4,
	}
	for _, worker := range workers {
		hostname := utils.NodeHostnameLabel(worker)
		slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{
			Hostname:  &hostname,
			Addresses: []string{"10.0.0.2"},
		})
	}
	return slice
}

// aPerNodeConfig is the cluster's per-node configuration, holding one entry for
// the worker the node is leaving.
func aPerNodeConfig(entry string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      PerNodeConfigMapName(opsCluster),
			Namespace: opsNamespace,
		},
		Data: map[string]string{opsWorker: entry},
	}
}

// An operation naming nowhere to go cannot be run, and no number of passes will
// give it a target.
func TestARelocationWithNoTargetEndsTheOperation(t *testing.T) {
	r, _ := anOpsWorld(t, aControlPlane())
	ops := anOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate)

	_, err := performing(t, r, ops, stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) {
		t.Errorf("err = %v, want the terminal kind for an operation with nowhere to relocate to", err)
	}
}

// A node already on the target is what a re-run of a finished migration looks
// like. Saying so beats issuing a restart that moves a node onto the host it is
// already on.
func TestARelocationToTheHostTheNodeIsOnIsAlreadyDone(t *testing.T) {
	node := anOpsNode()
	node.Spec.WorkerNode = opsTarget
	r, apiClient := anOpsWorld(t, aControlPlane())
	replaceNode(t, apiClient, node)

	done, err := performing(t, r, aRelocation(), stepPreparing)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	if !done {
		t.Error("the step did not finish against a node already on the target host")
	}
}

// A target that is not a worker of this Kubernetes cluster, or one that is not
// Ready, is refused rather than waited on: both are the operation naming
// somewhere it cannot go.
func TestATargetThatCannotHostTheNodeIsRefused(t *testing.T) {
	t.Run("not a worker of this cluster", func(t *testing.T) {
		r, _ := anOpsWorld(t, aControlPlane())

		_, err := performing(t, r, aRelocation(), stepPreparing)

		var fatal *terminalStepError
		if !errors.As(err, &fatal) {
			t.Errorf("err = %v, want the terminal kind for a target that does not exist", err)
		}
	})

	t.Run("not Ready", func(t *testing.T) {
		r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, false))

		_, err := performing(t, r, aRelocation(), stepPreparing)

		var fatal *terminalStepError
		if !errors.As(err, &fatal) {
			t.Errorf("err = %v, want the terminal kind for a target that is not Ready", err)
		}
	})
}

// Preparing writes the target's configuration and labels it into the storage
// plane, in that order: the entry has to exist by the time the pod's init
// container sources it.
func TestPreparingWritesTheTargetsConfigurationAndLabelsIt(t *testing.T) {
	config := aPerNodeConfig("MAX_SUBSYS_COUNT=10\nPCI_ALLOWED='0000:02:00.0'\n")
	r, apiClient := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), config)

	ops := aRelocation()
	ops.Spec.Migrate.NewSsdPcie = []string{"0000:04:00.0"}

	done, err := performing(t, r, ops, stepPreparing)
	if !blockedOn(err, TargetNotPrepared) {
		t.Fatalf("preparing: %v, want the step waiting on the target's pod under %s", err, TargetNotPrepared)
	}
	if done {
		t.Error("the step finished before the target's pod was ready")
	}

	var written corev1.ConfigMap
	key := client.ObjectKey{Namespace: opsNamespace, Name: PerNodeConfigMapName(opsCluster)}
	if err := apiClient.Get(context.Background(), key, &written); err != nil {
		t.Fatalf("reading the per-node configuration: %v", err)
	}
	entry, cloned := written.Data[opsTarget]
	if !cloned {
		t.Fatal("the target has no per-node configuration, so its init container would find none")
	}
	if entry != "MAX_SUBSYS_COUNT=10\nPCI_ALLOWED='0000:02:00.0,0000:04:00.0'\n" {
		t.Errorf("the cloned entry is %q, want the source's with the migration's drives merged in",
			entry)
	}

	var worker corev1.Node
	if err := apiClient.Get(context.Background(), client.ObjectKey{Name: opsTarget}, &worker); err != nil {
		t.Fatalf("reading the target worker: %v", err)
	}
	if worker.Labels[atlaskube.LabelStorageNodeSet] != opsCluster {
		t.Errorf("the target carries %v, want the cluster's storage-plane label", worker.Labels)
	}
}

// Preparing blocks on the published name rather than on pod readiness. The
// control plane resolves node_address itself, and readiness happens before the
// EndpointSlice is published, so a restart issued on readiness alone is aimed at
// a name that does not yet exist.
func TestPreparingWaitsForTheNameToResolveAndNotOnlyForThePod(t *testing.T) {
	config := aPerNodeConfig("PCI_ALLOWED=''\n")

	unpublished, _ := anOpsWorld(t, aControlPlane(),
		aWorker(opsTarget, true), config, aReadyStoragePod(opsTarget))
	done, err := performing(t, unpublished, aRelocation(), stepPreparing)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	if done {
		t.Error("the step finished against a name the control plane could not resolve")
	}

	published, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), config,
		aReadyStoragePod(opsTarget), aPublishedName(opsTarget))
	done, err = performing(t, published, aRelocation(), stepPreparing)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	if !done {
		t.Error("the step did not finish although the target's name is published")
	}
}

// The restart is aimed at the target's own name, and it is forced by default: a
// migration relocates a node that is still online, and the control plane refuses
// a non-forced restart of one that is not already offline.
func TestTheRelocationRestartIsAimedAtTheTargetAndForced(t *testing.T) {
	api := aControlPlane().onTheWorkerItWasOn()
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aRelocation(), stepRelocating)
	if err != nil {
		t.Fatalf("relocating: %v", err)
	}
	if done {
		t.Error("the step finished while the node was still reporting online")
	}
	if len(api.restarts) != 1 {
		t.Fatalf("%d restarts were issued, want one", len(api.restarts))
	}
	if api.restarts[0].NodeAddress != utils.StorageNodeSetAPIAddress(opsTarget, opsNamespace, atlaskube.ConstantWorkloadNames()) {
		t.Errorf("the restart names %q, want the target's per-pod address",
			api.restarts[0].NodeAddress)
	}
	if !api.restarts[0].Force {
		t.Error("the restart is not forced, and the control plane refuses it against an online node")
	}
}

// An operation that states the flag means it, including to turn the default off.
func TestAStatedForceOutranksTheRelocationsDefault(t *testing.T) {
	api := aControlPlane().onTheWorkerItWasOn()
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))
	ops := aRelocation()
	ops.Spec.Force = ptr.To(false)

	if _, err := performing(t, r, ops, stepRelocating); err != nil {
		t.Fatalf("relocating: %v", err)
	}
	if api.restarts[0].Force {
		t.Error("the operation asked for an unforced restart and was given a forced one")
	}
}

// A node that has left online after the restart was issued has begun it, which
// is the observation this step exists to make. There is nothing left to issue.
func TestTheRelocationIsOverWhenTheNodeHasLeftOnline(t *testing.T) {
	api := aControlPlane().onTheWorkerItWasOn()
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))
	if _, err := performing(t, r, aRelocation(), stepRelocating); err != nil {
		t.Fatalf("relocating: %v", err)
	}
	api.reporting(nodeStatusInRestart)

	done, err := performing(t, r, operationRead(t, apiClient, "a-relocation"), stepRelocating)
	if err != nil {
		t.Fatalf("relocating: %v", err)
	}
	if !done {
		t.Error("the step did not finish although the node had left online")
	}
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s), want the one that started the restart", asked)
	}
}

// The node of a host that died is offline before the relocation begins, and it
// is the node a relocation is most needed for. Read as a restart already under
// way, it was never restarted onto the target, and the operation waited for a
// node nothing was bringing back until its deadline failed it.
func TestANodeThatIsAlreadyDownIsRestartedOnTheTarget(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline)
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aRelocation(), stepRelocating)
	if err != nil {
		t.Fatalf("relocating: %v", err)
	}
	if done {
		t.Error("the step finished in the pass that issued the restart")
	}
	if len(api.restarts) != 1 {
		t.Fatalf("%d restarts were issued against a node that is offline, want one", len(api.restarts))
	}
	if api.restarts[0].NodeAddress != utils.StorageNodeSetAPIAddress(opsTarget, opsNamespace, atlaskube.ConstantWorkloadNames()) {
		t.Errorf("the restart names %q, want the target's per-pod address",
			api.restarts[0].NodeAddress)
	}

	done, err = performing(t, r, operationRead(t, apiClient, "a-relocation"), stepRelocating)
	if err != nil {
		t.Fatalf("relocating: %v", err)
	}
	if !done {
		t.Error("the step did not finish although the restart was issued and the node is not online")
	}
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s), want one", asked)
	}
}

// A restart this operation did not issue is not the relocation: it ends on the
// host the node was on. The control plane refuses a second driver without
// saying so, so the step waits for that restart to be over and issues nothing.
func TestARestartSomebodyElseIsDrivingIsNotTheRelocation(t *testing.T) {
	for _, status := range []string{nodeStatusInRestart, nodeStatusInShutdown} {
		api := aControlPlane().reporting(status)
		r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

		done, err := performing(t, r, aRelocation(), stepRelocating)
		if err != nil {
			t.Fatalf("relocating a node that is %s: %v", status, err)
		}
		if done {
			t.Errorf("the step finished on a node that is %s by a restart it did not issue", status)
		}
		if asked := api.asked("RestartNode"); asked != 0 {
			t.Errorf("RestartNode was issued %d time(s) into a node that is %s", asked, status)
		}
	}
}

// relocationHeld runs one pass of a new relocation against a cluster the
// control plane reports degraded, with the relocated node in the given status
// and the named nodes down, and reports whether the cluster gate held it.
func relocationHeld(t *testing.T, own string, down ...*simplyblockv1alpha2.StorageNode) bool {
	t.Helper()
	ops := aRelocation()
	ops.Finalizers = []string{OpsFinalizer}
	objects := make([]client.Object, 0, 4+len(down))
	objects = append(objects, ops, aWorker(opsTarget, true),
		aNodeIn("node-b", "worker-b", rackB), aNodeIn("node-c", "worker-c", rackC))
	for _, node := range down {
		node.Status.Status = nodeStatusOffline
		objects = append(objects, node)
	}
	r, apiClient := anOpsWorld(t, aControlPlane().reporting(own), objects...)
	laidOutInDomains(t, apiClient, "1x1")

	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	node.Status.Status = own
	if err := apiClient.Status().Update(context.Background(), &node); err != nil {
		t.Fatalf("reporting the node %s: %v", own, err)
	}
	r.Clusters = &deliveredCluster{synced: true, reading: subscriptions.ClusterDTO{
		ID: opsClusterID, Status: utils.ClusterStatusDegraded,
	}}

	pass(t, r, "a-relocation")
	return announcedReason(r, ClusterNotReady)
}

// The node of a host that died is what degrades its cluster, and the relocation
// is what brings it back. Held until the cluster was active, it waited on the
// very thing it was there to repair.
func TestTheRelocationOfANodeThatIsDownIsAdmittedToTheClusterItDegraded(t *testing.T) {
	if relocationHeld(t, nodeStatusOffline) {
		t.Error("the relocation was held on a cluster that only its own node degraded")
	}
}

// Every node of one failure domain moving to new hosts at once is one domain's
// worth of unavailability, so none of the relocations waits for another.
func TestTheRelocationsOfAFailureDomainThatIsDownAreAdmittedTogether(t *testing.T) {
	if relocationHeld(t, nodeStatusOffline, aNodeIn("node-a2", "worker-a2", rackA)) {
		t.Error("the relocation was held on a cluster that only its own failure domain degraded")
	}
}

// A node down in another failure domain is not something this relocation
// repairs, and the cluster is not one to restart a node into.
func TestTheRelocationOfANodeThatIsDownWaitsOnAClusterAnotherDomainDegraded(t *testing.T) {
	if !relocationHeld(t, nodeStatusOffline, aNodeIn("node-b2", "worker-b2", rackB)) {
		t.Error("the relocation was admitted although a node of another failure domain is down")
	}
}

// A relocation of a node that is still serving takes a node out of a cluster
// that is already degraded, whichever domain degraded it.
func TestTheRelocationOfANodeStillServingWaitsOnADegradedCluster(t *testing.T) {
	if !relocationHeld(t, nodeStatusOnline, aNodeIn("node-a2", "worker-a2", rackA)) {
		t.Error("the relocation of a node that is online was admitted to a degraded cluster")
	}
}

// The wait for the node is over when it is online again, and not while it is on
// its way there.
func TestTheWaitForTheRelocatedNodeEndsWhenItIsBack(t *testing.T) {
	restarting, _ := anOpsWorld(t, aControlPlane().reporting(nodeStatusInRestart),
		aWorker(opsTarget, true))
	done, err := performing(t, restarting, aRelocation(), stepAwaitingNode)
	if err != nil {
		t.Fatalf("awaiting the node: %v", err)
	}
	if done {
		t.Error("the wait finished against a node still restarting")
	}

	back, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true))
	done, err = performing(t, back, aRelocation(), stepAwaitingNode)
	if err != nil {
		t.Fatalf("awaiting the node: %v", err)
	}
	if !done {
		t.Error("the wait did not finish against a node that is online again")
	}
}

// The promote is separately guarded, which is what makes the negative predicate
// in Relocating tolerable: promoting into an in-flight restart leaves the
// relocated devices stuck.
func TestAPromoteIsRefusedWhileTheNodeIsNotBack(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusInRestart)
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aRelocation(), stepPromoting)
	if err != nil {
		t.Fatalf("promoting: %v", err)
	}
	if done {
		t.Error("the step finished against a node that has not come back")
	}
	if asked := api.asked("Promote"); asked != 0 {
		t.Errorf("Promote was issued %d time(s) into an in-flight restart", asked)
	}
}

// The promote lands and the Kubernetes view follows it, never the other way
// round: re-pointing first would leave the object describing a relocation the
// control plane had not performed.
func TestThePromoteIsFollowedByTheTopologyRepoint(t *testing.T) {
	api := aControlPlane()
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))
	listingDevices(t, apiClient, "0000:02:00.0")
	ops := aRelocation()
	ops.Spec.Migrate.NewSsdPcie = []string{"0000:04:00.0"}

	done, err := performing(t, r, ops, stepPromoting)
	if err != nil {
		t.Fatalf("promoting: %v", err)
	}
	if !done {
		t.Error("the step did not finish although the promote landed")
	}
	if asked := api.asked("Promote"); asked != 1 {
		t.Errorf("Promote was issued %d time(s), want once", asked)
	}

	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	if node.Spec.WorkerNode != opsTarget {
		t.Errorf("the node still names worker %q, so Kubernetes and the control plane disagree",
			node.Spec.WorkerNode)
	}
	if got := node.Spec.Config.Devices(); len(got) != 2 || got[1] != "0000:04:00.0" {
		t.Errorf("the device list is %v, want the drives the migration bound on the target",
			node.Spec.Config.Devices())
	}
}

// A node whose object already names the target was promoted by an earlier pass.
// The re-point is the last thing the step does, so its presence is the record
// that the promote landed, and a second one must not be issued.
func TestAPromoteThatAlreadyLandedIsNotIssuedAgain(t *testing.T) {
	node := anOpsNode()
	node.Spec.WorkerNode = opsTarget
	api := aControlPlane()
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))
	replaceNode(t, apiClient, node)

	done, err := r.migratePromote(context.Background(), aRelocation(), node,
		opsTarget, opsClusterID, opsNodeID)
	if err != nil {
		t.Fatalf("promoting: %v", err)
	}
	if !done {
		t.Error("the step did not finish against a node that has already been promoted")
	}
	if asked := api.asked("Promote"); asked != 0 {
		t.Errorf("Promote was issued %d time(s) against a node already on its target", asked)
	}
}

// The drives a migration bound are added to what the node already had, in the
// order somebody wrote them: the field is a user's, and one the operator
// rewrites should come back recognizable.
func TestTheBoundDrivesJoinTheListInTheOrderItWasWritten(t *testing.T) {
	merged := mergePCIAddresses(
		[]string{"0000:02:00.0", "0000:03:00.0"},
		[]string{"0000:03:00.0", "", "0000:04:00.0"})

	want := []string{"0000:02:00.0", "0000:03:00.0", "0000:04:00.0"}
	if len(merged) != len(want) {
		t.Fatalf("merged = %v, want %v", merged, want)
	}
	for i := range want {
		if merged[i] != want[i] {
			t.Fatalf("merged = %v, want %v", merged, want)
		}
	}
}

// Nothing to add leaves the list exactly as it was.
func TestAMigrationThatBindsNoDriveLeavesTheListAlone(t *testing.T) {
	existing := []string{"0000:02:00.0"}
	if merged := mergePCIAddresses(existing, nil); len(merged) != 1 {
		t.Errorf("merged = %v, want the list untouched", merged)
	}
}

// A worker with no Ready condition at all has not reported one, which is not the
// same as having reported that it is Ready.
func TestAWorkerThatHasNotReportedIsNotReady(t *testing.T) {
	if workerReady(&corev1.Node{}) {
		t.Error("a worker with no conditions was read as Ready")
	}
	if !workerReady(aWorker(opsWorker, true)) {
		t.Error("a Ready worker was read as not Ready")
	}
}

// replaceNode swaps the fixture's node for one a case has rewritten.
func replaceNode(t *testing.T, apiClient client.Client, node *simplyblockv1alpha2.StorageNode) {
	t.Helper()
	existing := anOpsNode()
	if err := apiClient.Delete(context.Background(), existing); err != nil {
		t.Fatalf("clearing the fixture's node: %v", err)
	}
	status := *node.Status.DeepCopy()
	node.ResourceVersion = ""
	if err := apiClient.Create(context.Background(), node); err != nil {
		t.Fatalf("seeding the case's node: %v", err)
	}
	node.Status = status
	if err := apiClient.Status().Update(context.Background(), node); err != nil {
		t.Fatalf("seeding the case's node status: %v", err)
	}
}

// The promote re-points the node and then releases the worker it left. The
// release learns where the cluster's nodes are from the informer cache, which
// may still hold the moved node as it was before the re-point of the same
// pass. Decided from that copy, the release stripped the target instead of the
// origin: the DaemonSet then deleted the target's agent pod, and the node read
// unreachable for the ~50 s the replacement's init containers took (Talos lab,
// 2026-11-12, at every promote).
func TestTheReleaseAfterThePromoteTrustsTheRepointOverTheCache(t *testing.T) {
	origin := aWorker(opsWorker, true)
	origin.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	target := aWorker(opsTarget, true)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}

	// The cache: every list of the cluster's nodes still shows the moved node on
	// the worker it left, whatever the pass has written since.
	stale := interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if nodes, ok := list.(*simplyblockv1alpha2.StorageNodeList); ok {
				for i := range nodes.Items {
					if nodes.Items[i].Name == opsNodeName {
						nodes.Items[i].Spec.WorkerNode = opsWorker
					}
				}
			}
			return nil
		},
	}
	r, apiClient := anOpsWorldWith(t, aControlPlane(), stale, origin, target)

	done, err := performing(t, r, aRelocation(), stepPromoting)
	if err != nil {
		t.Fatalf("promoting: %v", err)
	}
	if !done {
		t.Fatal("the step did not finish although the promote landed")
	}

	var worker corev1.Node
	if err := apiClient.Get(context.Background(), client.ObjectKey{Name: opsTarget}, &worker); err != nil {
		t.Fatalf("reading the target worker: %v", err)
	}
	if worker.Labels[atlaskube.LabelStorageNodeSet] != opsCluster {
		t.Errorf("the target lost the storage-plane label (%v), so the DaemonSet would take its agent pod away",
			worker.Labels)
	}
	if err := apiClient.Get(context.Background(), client.ObjectKey{Name: opsWorker}, &worker); err != nil {
		t.Fatalf("reading the origin worker: %v", err)
	}
	if _, still := worker.Labels[atlaskube.LabelStorageNodeSet]; still {
		t.Errorf("the origin still carries the storage-plane label (%v) although no node is on it",
			worker.Labels)
	}
}

// onTheWorkerItWasOn has the control plane place the node under operation on
// the worker it is being moved off: an address that is not the target's, and
// that worker's name, with the node's port after it, as the hostname.
func (c *scriptedControlPlane) onTheWorkerItWasOn() *scriptedControlPlane {
	reading := c.nodes[opsNodeID]
	reading.ManagementIP, reading.Hostname = "10.0.0.9", opsWorker+"_4420"
	c.nodes[opsNodeID] = reading
	return c
}

// blockedOn reports whether a step answered that it is waiting, for the given
// reason.
func blockedOn(err error, reason string) bool {
	var blocked *blockedStepError
	return errors.As(err, &blocked) && blocked.reason == reason
}

// A relocation restart that fails leaves the node offline, and the control
// plane's own restart of an offline node brings it back on the host it was on.
// Read as the relocation finishing, that node was promoted and re-pointed to a
// worker it was never on, and the worker it ran on lost its agent. A node
// online anywhere but on the target has not been relocated, and the restart is
// made again.
func TestANodeBackOnTheHostItWasOnHasNotBeenRelocated(t *testing.T) {
	api := aControlPlane().onTheWorkerItWasOn()
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aRelocation(), stepAwaitingNode)
	if done {
		t.Error("the wait finished against a node that is online on the host it was on")
	}
	if !blockedOn(err, RelocationNotLanded) {
		t.Errorf("err = %v, want the step waiting on %s", err, RelocationNotLanded)
	}
	if len(api.restarts) != 1 {
		t.Fatalf("%d restarts were issued, want the relocation made again", len(api.restarts))
	}
	if api.restarts[0].NodeAddress != utils.StorageNodeSetAPIAddress(opsTarget, opsNamespace, atlaskube.ConstantWorkloadNames()) {
		t.Errorf("the restart names %q, want the target's per-pod address", api.restarts[0].NodeAddress)
	}
}

// A node left offline by a relocation restart that failed is not on its way
// anywhere, and waiting for it is waiting for the control plane to bring it
// back where it was.
func TestANodeLeftOfflineIsRelocatedAgain(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusOffline).onTheWorkerItWasOn()
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aRelocation(), stepAwaitingNode)
	if done || !blockedOn(err, RelocationNotLanded) {
		t.Errorf("done = %v, err = %v, want the step waiting on %s", done, err, RelocationNotLanded)
	}
	// Within the lease of the call it has just made, a second pass makes none.
	if _, err := performing(t, r, operationRead(t, apiClient, "a-relocation"), stepAwaitingNode); !blockedOn(err, RelocationNotLanded) {
		t.Errorf("err = %v, want the step still waiting on %s", err, RelocationNotLanded)
	}
	if asked := api.asked("RestartNode"); asked != 1 {
		t.Errorf("RestartNode was issued %d time(s) within one lease, want one", asked)
	}
}

// A node on its way is waited on, and nothing is sent into its restart.
func TestANodeStillRestartingIsWaitedOnAndNotRestarted(t *testing.T) {
	api := aControlPlane().reporting(nodeStatusInRestart).onTheWorkerItWasOn()
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aRelocation(), stepAwaitingNode)
	if done || err != nil {
		t.Errorf("done = %v, err = %v, want a quiet wait", done, err)
	}
	if asked := api.asked("RestartNode"); asked != 0 {
		t.Errorf("RestartNode was issued %d time(s) into a restart under way", asked)
	}
}

// A storage plane on a network of its own reports an address Kubernetes does
// not list, and a worker whose Kubernetes name is fully qualified reports the
// short one. The worker's name in the node's hostname places it all the same.
func TestTheNodesHostnamePlacesItWhereItsAddressDoesNot(t *testing.T) {
	target := aWorker(opsTarget+".zone-a.example.internal", true)
	other := aWorker(opsWorker+".zone-a.example.internal", true)

	if !onWorker(NodeReading{ManagementIP: "192.168.50.7", Hostname: opsTarget + "_4420"}, target) {
		t.Error("a node whose hostname is the worker's short name was not placed on it")
	}
	if onWorker(NodeReading{ManagementIP: "192.168.50.7", Hostname: opsTarget + "_4420"}, other) {
		t.Error("a node was placed on a worker its hostname does not name")
	}
	if onWorker(NodeReading{}, target) {
		t.Error("a node the control plane places nowhere was placed on the target")
	}
}

// The promote retires the devices the restart did not find, and the re-point
// after it hands the worker the node is really on to the release. Neither is
// done to a node that is online somewhere else.
func TestANodeThatIsNotOnTheTargetIsNotPromoted(t *testing.T) {
	api := aControlPlane().onTheWorkerItWasOn()
	r, apiClient := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aRelocation(), stepPromoting)
	if done || !blockedOn(err, RelocationNotLanded) {
		t.Errorf("done = %v, err = %v, want the step waiting on %s", done, err, RelocationNotLanded)
	}
	if asked := api.asked("Promote"); asked != 0 {
		t.Errorf("Promote was issued %d time(s) for a node that is not on the target", asked)
	}
	var node simplyblockv1alpha2.StorageNode
	key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
	if err := apiClient.Get(context.Background(), key, &node); err != nil {
		t.Fatalf("reading the node: %v", err)
	}
	if node.Spec.WorkerNode != opsWorker {
		t.Errorf("the node was re-pointed to %s although it is not there", node.Spec.WorkerNode)
	}
}

// configuredAs is a worker as the OpenShift machine-config daemon annotates it.
func configuredAs(worker *corev1.Node, current, desired, state string) *corev1.Node {
	worker.Annotations = map[string]string{
		machineConfigCurrent: current, machineConfigDesired: desired, machineConfigState: state,
	}
	return worker
}

// On OpenShift the label moves the target into the storage workers'
// machine-config pool, which rolls its configuration onto the worker and
// reboots it. The agent pod is Ready and in DNS well before that, and a restart
// sent then found no isolated cores and failed. Preparing holds until the
// target runs what the cluster's storage workers run.
func TestPreparingWaitsForTheTargetToTakeTheStorageWorkersConfiguration(t *testing.T) {
	config := aPerNodeConfig("PCI_ALLOWED=''\n")
	origin := func() *corev1.Node {
		return configuredAs(aWorker(opsWorker, true), "rendered-storage-1", "rendered-storage-1", "Done")
	}
	prepare := func(target *corev1.Node) (bool, error) {
		r, _ := anOpsWorld(t, aControlPlane(), target, origin(), config,
			aReadyStoragePod(opsTarget), aPublishedName(opsTarget))
		return performing(t, r, aRelocation(), stepPreparing)
	}

	// Settled, on the configuration it had before the label.
	done, err := prepare(configuredAs(aWorker(opsTarget, true), "rendered-worker-1", "rendered-worker-1", "Done"))
	if done || !blockedOn(err, TargetNotPrepared) {
		t.Errorf("not yet in the pool: done = %v, err = %v, want the step waiting on %s", done, err, TargetNotPrepared)
	}
	// Taking it.
	done, err = prepare(configuredAs(aWorker(opsTarget, true), "rendered-worker-1", "rendered-storage-1", "Working"))
	if done || !blockedOn(err, TargetNotPrepared) {
		t.Errorf("rolling: done = %v, err = %v, want the step waiting on %s", done, err, TargetNotPrepared)
	}
	// Cordoned for it.
	cordoned := configuredAs(aWorker(opsTarget, true), "rendered-storage-1", "rendered-storage-1", "Done")
	cordoned.Spec.Unschedulable = true
	done, err = prepare(cordoned)
	if done || !blockedOn(err, TargetNotPrepared) {
		t.Errorf("cordoned: done = %v, err = %v, want the step waiting on %s", done, err, TargetNotPrepared)
	}
	// On it.
	done, err = prepare(configuredAs(aWorker(opsTarget, true), "rendered-storage-1", "rendered-storage-1", "Done"))
	if err != nil || !done {
		t.Errorf("configured: done = %v, err = %v, want the step finished", done, err)
	}
}

// The reboot that prepares a target makes it not Ready for a while. That is
// the preparation and not a target that cannot host the node, so it is waited
// on once the operation has put the worker into the storage plane.
func TestATargetRebootingIntoTheStoragePlaneIsWaitedOn(t *testing.T) {
	target := aWorker(opsTarget, false)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	r, _ := anOpsWorld(t, aControlPlane(), target)

	done, err := performing(t, r, aRelocation(), stepPreparing)
	if done || !blockedOn(err, TargetNotPrepared) {
		t.Errorf("done = %v, err = %v, want the step waiting on %s", done, err, TargetNotPrepared)
	}
}

// aNodeOfTheClusterOn is another node of the operation's cluster, on worker.
func aNodeOfTheClusterOn(name, worker string) *simplyblockv1alpha2.StorageNode {
	return &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: opsNamespace},
		Spec:       simplyblockv1alpha2.StorageNodeSpec{ClusterRef: opsCluster, WorkerNode: worker},
	}
}

// A worker that already hosts a node of the cluster carries the storage-plane
// label too. Not Ready, it is down rather than rebooting into the storage
// plane, and the operation ends instead of waiting out its deadline.
func TestADownTargetThatHostsANodeOfTheClusterIsRefused(t *testing.T) {
	target := aWorker(opsTarget, false)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	r, _ := anOpsWorld(t, aControlPlane(), target, aNodeOfTheClusterOn(opsPeer, opsTarget))

	_, err := performing(t, r, aRelocation(), stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) || !strings.Contains(err.Error(), opsPeer) {
		t.Errorf("err = %v, want the terminal kind naming the node the target hosts", err)
	}
}

// A target whose name begins like the name of a worker of the cluster cannot be
// told from that worker by the host name the control plane reports, so a node
// that came back on the other one would be promoted onto it. It is refused
// before anything is written to it, the worker the node leaves included.
func TestATargetSharingAHostnameWithAWorkerOfTheClusterIsRefused(t *testing.T) {
	for name, other := range map[string]string{
		"the worker the node leaves": "",
		"another worker":             "vm12.site-a",
	} {
		t.Run(name, func(t *testing.T) {
			target := "vm12.site-b"
			objects := []client.Object{aWorker(target, true)}
			if other != "" {
				objects = append(objects, aNodeOfTheClusterOn(opsPeer, other))
			}
			r, c := anOpsWorld(t, aControlPlane(), objects...)
			if other == "" {
				var node simplyblockv1alpha2.StorageNode
				key := client.ObjectKey{Namespace: opsNamespace, Name: opsNodeName}
				if err := c.Get(context.Background(), key, &node); err != nil {
					t.Fatal(err)
				}
				node.Spec.WorkerNode = "vm12.site-a"
				if err := c.Update(context.Background(), &node); err != nil {
					t.Fatal(err)
				}
			}
			ops := aRelocation()
			ops.Spec.Migrate.TargetWorkerNode = target

			_, err := performing(t, r, ops, stepPreparing)

			var fatal *terminalStepError
			if !errors.As(err, &fatal) || !strings.Contains(err.Error(), "vm12.site-a") {
				t.Fatalf("err = %v, want the terminal kind naming vm12.site-a", err)
			}
			var worker corev1.Node
			if err := c.Get(context.Background(), client.ObjectKey{Name: target}, &worker); err != nil {
				t.Fatal(err)
			}
			if worker.Labels[atlaskube.LabelStorageNodeSet] != "" {
				t.Errorf("the target was labeled into the storage plane before the refusal")
			}
		})
	}
}

// A target whose agent cannot start is waited on with the container and the
// kubelet's reason in the message: the step said "waiting on Preparing" for its
// whole fifteen minutes while the agent's init container was in a crash loop.
func TestPreparingSaysWhyTheTargetsAgentIsNotReady(t *testing.T) {
	pod := aReadyStoragePod(opsTarget)
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = nil
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name: "s-node-api-config-generator", RestartCount: 7,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
	}}
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), aWorker(opsWorker, true),
		aPerNodeConfig("PCI_ALLOWED=''\n"), pod, aPublishedName(opsTarget))

	done, err := performing(t, r, aRelocation(), stepPreparing)

	if done || !blockedOn(err, TargetNotPrepared) {
		t.Fatalf("done = %v, err = %v, want the step waiting on %s", done, err, TargetNotPrepared)
	}
	for _, want := range []string{"s-node-api-config-generator", "CrashLoopBackOff"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the wait reads %q, which does not name %s", err, want)
		}
	}
}

// A node the control plane already has online on the target, under an object
// that still names the worker it left, is not restarted to get it there.
func TestANodeAlreadyOnlineOnTheTargetIsNotRestarted(t *testing.T) {
	api := aControlPlane()
	r, _ := anOpsWorld(t, api, aWorker(opsTarget, true))

	done, err := performing(t, r, aRelocation(), stepRelocating)

	if err != nil || !done {
		t.Errorf("done = %v, err = %v, want the step finished with nothing to relocate", done, err)
	}
	if len(api.restarts) != 0 {
		t.Errorf("%d restarts were issued against a node that is where it is wanted", len(api.restarts))
	}
}

// Regression: 2026-12-25, simplyblock-operator#1320. A relocation onto a worker
// whose one slot another node of the cluster filled went through Preparing and
// was refused only by the control plane's restart call, for want of a free
// group of cores. Whether the node being moved survives that depends on the
// order the control plane checks in, so the operation asks before it asks
// anything of the control plane.
func TestATargetWhoseSlotIsFilledIsRefused(t *testing.T) {
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), aNodeOfTheClusterOn(opsPeer, opsTarget))

	_, err := performing(t, r, aRelocation(), stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) {
		t.Fatalf("err = %v, want the terminal kind naming the node that fills the target", err)
	}
	for _, want := range []string{
		"slot 0 of target worker " + opsTarget + " (cluster " + opsCluster + ") is taken by node " + opsPeer + ".",
		"migrate to a worker on which that slot is free",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
}

// Regression: review of simplyblock-operator#1322. The slot is asked about on
// every pass of Preparing, so the refusal can come after an earlier pass
// labeled the target and wrote its entry, when a node or a relocation under way
// shows up in the slot while this one waits for the pod. The refusal undoes
// neither, and it said nothing of them.
func TestTheSlotRefusalSaysWhatAnEarlierPassLeftOnTheTarget(t *testing.T) {
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), aNodeOfTheClusterOn(opsPeer, opsTarget))

	_, err := performing(t, r, aRelocation(), stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) || !strings.Contains(err.Error(), stopsBeforeTheMove(opsTarget)) {
		t.Errorf("err = %v, want the terminal kind saying what the target keeps", err)
	}
}

// A removed node keeps its object, and its worker with it. It runs nothing
// there, so the worker it was removed from is free to take a relocation.
func TestARemovedNodeDoesNotFillTheTarget(t *testing.T) {
	removed := aNodeOfTheClusterOn("a-removed-peer", opsTarget)
	removed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), removed)

	_, err := performing(t, r, aRelocation(), stepPreparing)

	var fatal *terminalStepError
	if errors.As(err, &fatal) {
		t.Errorf("err = %v, want the target taken although a removed node names it", err)
	}
}

// A migrated node keeps its slot, so it is that slot the target has to have
// free. A node in another slot of the target is no obstacle.
func TestATargetHostingANodeInAnotherSlotIsNotRefused(t *testing.T) {
	peer := aNodeOfTheClusterOn(opsPeer, opsTarget)
	peer.Spec.Slot = ptr.To(int32(1))
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), peer)

	_, err := performing(t, r, aRelocation(), stepPreparing)

	var fatal *terminalStepError
	if errors.As(err, &fatal) {
		t.Errorf("err = %v, want the target taken while the node's own slot is free on it", err)
	}
}

// A node that is being deleted runs under its finalizer until its removal has
// succeeded, and holds its cores until then.
func TestANodeBeingDeletedStillFillsItsSlot(t *testing.T) {
	leaving := aNodeOfTheClusterOn("a-leaving-peer", opsTarget)
	leaving.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	leaving.Finalizers = []string{NodeFinalizer}
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), leaving)

	_, err := performing(t, r, aRelocation(), stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) || !strings.Contains(err.Error(), "a-leaving-peer") {
		t.Errorf("err = %v, want the terminal kind naming the node still on the target", err)
	}
}

// A node is re-pointed only once it has arrived, so of two relocations aimed
// at one free slot each would find it free.
func TestASlotAnotherRunningRelocationIsFillingIsRefused(t *testing.T) {
	other := anOperation("another-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate)
	other.Spec.NodeRef = opsPeer
	other.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	other.Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseRunning
	other.Status.Step.State = string(stepRelocating)
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aNodeOfTheClusterOn(opsPeer, "worker-9"), other)

	_, err := performing(t, r, aRelocation(), stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) {
		t.Fatalf("err = %v, want the terminal kind naming the relocation that is filling the slot", err)
	}
	want := "slot 0 of target worker " + opsTarget + " (cluster " + opsCluster + ") is taken by node " +
		opsPeer + ", which operation another-relocation is moving there."
	if !strings.Contains(err.Error(), want) {
		t.Errorf("the refusal does not say %q: %v", want, err)
	}
}

// aRelocationOfAPeer is another Migrate, moving node a-peer of the cluster onto
// the same target and into the same slot, at one step and started at one time.
func aRelocationOfAPeer(name string, at step, started time.Time) *simplyblockv1alpha2.StorageNodeOps {
	other := anOperation(name, simplyblockv1alpha2.StorageNodeOpsActionMigrate)
	other.Spec.NodeRef = opsPeer
	other.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	other.Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseRunning
	other.Status.StartedAt = &metav1.Time{Time: started}
	other.Status.Step.State = string(at)
	return other
}

// aRelocationStarted is the relocation under test, started at one time.
func aRelocationStarted(started time.Time) *simplyblockv1alpha2.StorageNodeOps {
	ops := aRelocation()
	ops.Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseRunning
	ops.Status.StartedAt = &metav1.Time{Time: started}
	return ops
}

// Regression: review of simplyblock-operator#1322. Preparing is re-entered until
// the target's pod is ready, and the slot is asked about on every pass. A
// relocation that had labeled its target and was waiting there was failed by
// one created after it for the same slot, which had only just entered
// Preparing, and that one was then refused in turn when it still read the
// first as running.
func TestARelocationIsNotRefusedByOneThatStartedAfterIt(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aNodeOfTheClusterOn(opsPeer, "worker-9"),
		aRelocationOfAPeer("a-newcomer", stepPreparing, began.Add(time.Minute)))

	_, err := performing(t, r, aRelocationStarted(began), stepPreparing)

	var fatal *terminalStepError
	if heldFor(err) || errors.As(err, &fatal) {
		t.Errorf("err = %v, want the relocation that started first to keep the slot", err)
	}
}

// heldFor reports whether err is a step held for its slot, and not a failure.
func heldFor(err error) bool {
	var blocked *blockedStepError
	return errors.As(err, &blocked) && blocked.reason == TargetSlotHeld
}

// The other half of the pair: of two relocations preparing for one slot, the
// one that started later waits for the first. It is not failed, because the
// first may yet end without taking the slot (review of simplyblock-operator#1322).
func TestARelocationThatStartedAfterAnotherForItsSlotWaits(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	r, c := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aNodeOfTheClusterOn(opsPeer, "worker-9"),
		aRelocationOfAPeer("an-incumbent", stepPreparing, began.Add(-time.Minute)))

	_, err := performing(t, r, aRelocationStarted(began), stepPreparing)

	if !heldFor(err) {
		t.Fatalf("err = %v, want the step held for the slot", err)
	}
	for _, want := range []string{
		"slot 0 of target worker " + opsTarget + " (cluster " + opsCluster + ")",
		"node " + opsPeer, "operation an-incumbent", "this migration waits for it",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the wait does not say %q: %v", want, err)
		}
	}
	// One sentence, so that it reads in a column of kubectl get: the limits of
	// the wait are the design's to describe (design-storagenode.md §9).
	if strings.Contains(err.Error(), ". ") {
		t.Errorf("the wait says more than who holds the slot and that it waits: %v", err)
	}
	// Waiting, it has asked nothing of the target: the label is what starts the
	// agent pod there, and the slot may never be this relocation's.
	var worker corev1.Node
	if err := c.Get(context.Background(), client.ObjectKey{Name: opsTarget}, &worker); err != nil {
		t.Fatalf("read the target: %v", err)
	}
	if worker.Labels[atlaskube.LabelStorageNodeSet] != "" {
		t.Errorf("the target was labeled by a relocation that is waiting for its slot")
	}
}

// endedAt writes the phase and the step of a stored operation, as that
// operation's own controller would.
func endedAt(
	t *testing.T, c client.Client, name string, phase simplyblockv1alpha2.StorageNodeOpsPhase, at step,
) {
	t.Helper()
	var other simplyblockv1alpha2.StorageNodeOps
	key := client.ObjectKey{Namespace: opsNamespace, Name: name}
	if err := c.Get(context.Background(), key, &other); err != nil {
		t.Fatalf("read operation %s: %v", name, err)
	}
	other.Status.Phase = phase
	other.Status.Step.State = string(at)
	if err := c.Status().Update(context.Background(), &other); err != nil {
		t.Fatalf("write operation %s: %v", name, err)
	}
}

// The slot the waiting relocation was held for is free again when the first
// ends in Preparing, whichever way it ends, and the one that waited goes on.
func TestAWaitingRelocationGoesOnWhenTheFirstEndsWithoutTheSlot(t *testing.T) {
	for _, ended := range []simplyblockv1alpha2.StorageNodeOpsPhase{
		simplyblockv1alpha2.StorageNodeOpsPhaseFailed,
		simplyblockv1alpha2.StorageNodeOpsPhaseAborted,
	} {
		t.Run(string(ended), func(t *testing.T) {
			began := time.Now().Add(-time.Hour).Truncate(time.Second)
			r, c := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
				aNodeOfTheClusterOn(opsPeer, "worker-9"),
				aRelocationOfAPeer("an-incumbent", stepPreparing, began.Add(-time.Minute)))
			ops := aRelocationStarted(began)

			if _, err := performing(t, r, ops, stepPreparing); !heldFor(err) {
				t.Fatalf("err = %v, want the step held while the first prepares", err)
			}
			endedAt(t, c, "an-incumbent", ended, stepPreparing)
			_, err := performing(t, r, ops, stepPreparing)

			var fatal *terminalStepError
			if heldFor(err) || errors.As(err, &fatal) {
				t.Errorf("err = %v, want the relocation to go on once the first is %s", err, ended)
			}
		})
	}
}

// The wait ends the other way when the first has its restart asked of the
// control plane: the slot is that node's from then on, and the relocation that
// waited fails as one that found the slot taken.
func TestAWaitingRelocationFailsWhenTheFirstMovesItsNode(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	r, c := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aNodeOfTheClusterOn(opsPeer, "worker-9"),
		aRelocationOfAPeer("an-incumbent", stepPreparing, began.Add(-time.Minute)))
	ops := aRelocationStarted(began)

	if _, err := performing(t, r, ops, stepPreparing); !heldFor(err) {
		t.Fatalf("err = %v, want the step held while the first prepares", err)
	}
	endedAt(t, c, "an-incumbent", simplyblockv1alpha2.StorageNodeOpsPhaseRunning, stepRelocating)
	_, err := performing(t, r, ops, stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) || !strings.Contains(err.Error(), "an-incumbent") {
		t.Errorf("err = %v, want the terminal kind naming the relocation that took the slot", err)
	}
}

// Regression: review of simplyblock-operator#1322. An operation is started when
// it takes its node's lock, and its first step is written by a later status
// write. Read in between, the first of two relocations for one slot had no
// step and was passed over by the second, which the first then passed over for
// having started later: both went through Preparing, and the control plane
// refused the second (simplyblock-operator#1320). It is the start that says an
// operation is under way, and one with no step yet is preparing.
func TestARelocationThatHoldsItsNodeAndHasNoStepYetIsWaitedFor(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aNodeOfTheClusterOn(opsPeer, "worker-9"),
		aRelocationOfAPeer("an-incumbent", "", began.Add(-time.Second)))

	_, err := performing(t, r, aRelocationStarted(began), stepPreparing)

	if !heldFor(err) || !strings.Contains(err.Error(), "an-incumbent") {
		t.Errorf("err = %v, want the step held for the relocation that started first", err)
	}
}

// One that has not started holds no lock and may never run: it is queued
// behind its node's operation, and it asks for the slot itself when it starts.
func TestARelocationThatHasNotStartedIsNotWaitedFor(t *testing.T) {
	queued := aRelocationOfAPeer("a-queued-relocation", "", time.Time{})
	queued.Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhasePending
	queued.Status.StartedAt = nil
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aNodeOfTheClusterOn(opsPeer, "worker-9"), queued)

	_, err := performing(t, r, aRelocationStarted(time.Now().Truncate(time.Second)), stepPreparing)

	var fatal *terminalStepError
	if heldFor(err) || errors.As(err, &fatal) {
		t.Errorf("err = %v, want the slot free while the other relocation is only queued", err)
	}
}

// Regression: review of simplyblock-operator#1322. The start is recorded to the
// second, so two relocations created together carry the same one, and each
// refused the other. The names decide then: exactly one waits, and the other
// goes on.
func TestRelocationsThatStartedTogetherAreToldApartByName(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	cases := map[string]struct {
		other string
		waits bool
	}{
		"the one whose name sorts first keeps the slot": {other: "b-relocation"},
		"the one whose name sorts second waits":         {other: "a-first-relocation", waits: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
				aNodeOfTheClusterOn(opsPeer, "worker-9"),
				aRelocationOfAPeer(tc.other, stepPreparing, began))

			_, err := performing(t, r, aRelocationStarted(began), stepPreparing)

			var fatal *terminalStepError
			if errors.As(err, &fatal) {
				t.Fatalf("err = %v, want neither of the two failed", err)
			}
			if waits := heldFor(err); waits != tc.waits {
				t.Errorf("err = %v, waits = %t, want %t", err, waits, tc.waits)
			}
		})
	}
}

// A relocation past Preparing has asked the control plane to move its node, so
// its slot is spoken for whenever it started. It can only have passed a
// relocation that started first on a read that did not show that one yet.
func TestARelocationPastPreparingFillsTheSlotWheneverItStarted(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aNodeOfTheClusterOn(opsPeer, "worker-9"),
		aRelocationOfAPeer("a-newcomer", stepRelocating, began.Add(time.Minute)))

	_, err := performing(t, r, aRelocationStarted(began), stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) || !strings.Contains(err.Error(), "a-newcomer") {
		t.Errorf("err = %v, want the terminal kind naming the relocation already under way", err)
	}
}

// anOperationOnThePeer is an operation under way on node a-peer, at one step.
func anOperationOnThePeer(
	name string, action simplyblockv1alpha2.StorageNodeOpsAction, at step,
) *simplyblockv1alpha2.StorageNodeOps {
	other := anOperation(name, action)
	other.Spec.NodeRef = opsPeer
	other.Status.Phase = simplyblockv1alpha2.StorageNodeOpsPhaseRunning
	other.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	other.Status.Step.State = string(at)
	return other
}

// A node on the target that is on its way off it holds the slot until it has
// left: one another relocation is taking away is re-pointed only once it has
// arrived, and one being removed runs until its removal has succeeded. The
// relocation is refused and does not wait, and the refusal says what is taking
// the node off and that the slot is free once it has left, so that the reader
// knows to create the migration again then and not to look for another worker.
func TestTheSlotRefusalSaysTheNodeInTheSlotIsLeaving(t *testing.T) {
	away := anOperationOnThePeer("a-departure", simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepAwaitingNode)
	away.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: "worker-9"}
	removing := aNodeOfTheClusterOn(opsPeer, opsTarget)
	removing.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoving
	beingDeleted := aNodeOfTheClusterOn(opsPeer, opsTarget)
	beingDeleted.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	beingDeleted.Finalizers = []string{NodeFinalizer}

	for _, tc := range []struct {
		name      string
		holder    *simplyblockv1alpha2.StorageNode
		operation *simplyblockv1alpha2.StorageNodeOps
		says      string
	}{
		{"moved away", aNodeOfTheClusterOn(opsPeer, opsTarget), away,
			", which operation a-departure is moving to worker worker-9 and which holds the slot until it has arrived there."},
		{"removed by an operation", aNodeOfTheClusterOn(opsPeer, opsTarget),
			anOperationOnThePeer("a-removal", simplyblockv1alpha2.StorageNodeOpsActionRemove, stepMigratingVolumes),
			", which operation a-removal is removing and which holds the slot until it is removed."},
		{"in phase Removing", removing, nil, ", which is being removed and which holds the slot until it is removed."},
		{"being deleted", beingDeleted, nil, ", which is being removed and which holds the slot until it is removed."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{aWorker(opsTarget, true), tc.holder}
			if tc.operation != nil {
				objects = append(objects, tc.operation)
			}
			r, _ := anOpsWorld(t, aControlPlane(), objects...)

			_, err := performing(t, r, aRelocation(), stepPreparing)

			var fatal *terminalStepError
			if !errors.As(err, &fatal) {
				t.Fatalf("err = %v, want the terminal kind: the node holds the slot until it has left", err)
			}
			for _, want := range []string{
				"is taken by node " + opsPeer + tc.says,
				"or create the migration again once that node has left",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not say %q: %v", want, err)
				}
			}
		})
	}
}

// An operation that does not take the node off its worker says nothing of the
// slot coming free: a restarted node comes back where it was.
func TestANodeUnderAnOperationThatKeepsItOnTheWorkerIsNotSaidToLeave(t *testing.T) {
	r, _ := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true), aNodeOfTheClusterOn(opsPeer, opsTarget),
		anOperationOnThePeer("a-restart", simplyblockv1alpha2.StorageNodeOpsActionRestart, stepAwaiting))

	_, err := performing(t, r, aRelocation(), stepPreparing)

	var fatal *terminalStepError
	if !errors.As(err, &fatal) || !strings.Contains(err.Error(), "is taken by node "+opsPeer+".") ||
		strings.Contains(err.Error(), "once that node has left") {
		t.Errorf("err = %v, want the terminal kind naming the node that is there, and no word of it leaving", err)
	}
}

// A relocation that had labeled its target on an earlier pass waits like one
// that had not, when it then finds an earlier relocation in its way, on a read
// that did not show that one before. The wait is inside the step's deadline
// either way, and what the relocation put on the target stays while it waits.
func TestARelocationThatHadLabeledItsTargetStillWaits(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	target := aWorker(opsTarget, true)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	r, c := anOpsWorld(t, aControlPlane(), target,
		aNodeOfTheClusterOn(opsPeer, "worker-9"),
		aRelocationOfAPeer("an-incumbent", stepPreparing, began.Add(-time.Minute)))
	ops := aRelocationStarted(began)
	ops.Status.Message = "the storage node API pod on target worker " + opsTarget + " is not Ready: no pod yet"

	_, err := performing(t, r, ops, stepPreparing)

	if !heldFor(err) {
		t.Fatalf("err = %v, want the step held, whatever an earlier pass did", err)
	}
	var worker corev1.Node
	if err := c.Get(context.Background(), client.ObjectKey{Name: opsTarget}, &worker); err != nil {
		t.Fatalf("read the target: %v", err)
	}
	if worker.Labels[atlaskube.LabelStorageNodeSet] != opsCluster {
		t.Errorf("the target carries %v, want the label the earlier pass gave it kept while the relocation waits",
			worker.Labels)
	}
}

// The wait runs inside the deadline of the waiting relocation's own Preparing,
// which is not moved for it. A relocation whose first uses up its whole step
// fails on its own deadline, with the wait as what it was last held on, and so
// does one that had labeled its target before it began to wait.
func TestAWaitForTheSlotThatOutlivedItsDeadlineFails(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	waiting := anAdvancingOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
	waiting.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	waiting.Status.StartedAt = &metav1.Time{Time: began}
	expired := metav1.NewTime(time.Now().Add(-time.Minute))
	waiting.Status.Step.Deadline = &expired
	waiting.Status.Message = "slot 0 of target worker " + opsTarget + " is being prepared for node " + opsPeer
	target := aWorker(opsTarget, true)
	target.Labels = map[string]string{atlaskube.LabelStorageNodeSet: opsCluster}
	r, c := anOpsWorld(t, aControlPlane(), target,
		aNodeOfTheClusterOn(opsPeer, "worker-9"),
		aRelocationOfAPeer("an-incumbent", stepPreparing, began.Add(-time.Second)), waiting)
	lockedBy(t, c, "a-relocation")

	pass(t, r, "a-relocation")

	got := operationRead(t, c, "a-relocation")
	if got.Status.Phase != simplyblockv1alpha2.StorageNodeOpsPhaseFailed ||
		!strings.Contains(got.Status.Message, "is being prepared for node "+opsPeer) {
		t.Errorf("phase = %q, message = %q, want Failed with the wait as its last message",
			got.Status.Phase, got.Status.Message)
	}
}

// A held pass leaves the deadline of the step where it was.
func TestAWaitForTheSlotDoesNotMoveTheDeadline(t *testing.T) {
	began := time.Now().Add(-time.Hour).Truncate(time.Second)
	waiting := anAdvancingOperation("a-relocation", simplyblockv1alpha2.StorageNodeOpsActionMigrate, stepPreparing)
	waiting.Spec.Migrate = &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: opsTarget}
	waiting.Status.StartedAt = &metav1.Time{Time: began}
	soon := metav1.NewTime(time.Now().Add(time.Minute).Truncate(time.Second))
	waiting.Status.Step.Deadline = &soon
	r, c := anOpsWorld(t, aControlPlane(), aWorker(opsTarget, true),
		aNodeOfTheClusterOn(opsPeer, "worker-9"),
		aRelocationOfAPeer("an-incumbent", stepPreparing, began.Add(-time.Second)), waiting)
	lockedBy(t, c, "a-relocation")

	pass(t, r, "a-relocation")

	got := operationRead(t, c, "a-relocation")
	if !strings.Contains(got.Status.Message, "an-incumbent") {
		t.Fatalf("message = %q, want the relocation waiting for the first", got.Status.Message)
	}
	if got.Status.Step.Deadline == nil || !got.Status.Step.Deadline.Time.Equal(soon.Time) {
		t.Errorf("deadline = %v, want %v, the one the step had", got.Status.Step.Deadline, soon)
	}
}
