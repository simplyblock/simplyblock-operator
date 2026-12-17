// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a node claims beyond its deviceNames, and what an empty list means.
//
// A node claims the devices of its deprecated pcieAllowList until the
// controller folds them into deviceNames, because they reach the same filter. A
// node that lists no device takes every eligible device of its worker, so it
// claims all of them: a device of another cluster's list is one of its own, and
// any device another cluster's node lists is one of its. A node stating an
// empty list names no device and claims nothing, and it is admitted only where
// a node uses no local device. Elsewhere an empty list is one stored before the
// field told empty from unset, when it meant every device, and it still does.

package webhook

import (
	"context"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// anotherNodeAllowing is a node of another cluster on worker whose devices are
// still in the deprecated allow list.
func anotherNodeAllowing(name, worker string, addresses ...string) *simplyblockv1alpha2.StorageNode {
	node := anotherNode(name, worker)
	node.Spec.Config.PcieAllowList = addresses //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	return node
}

// anotherNodeListingNone is a node of another cluster on worker that states an
// empty device list.
func anotherNodeListingNone(name, worker string) *simplyblockv1alpha2.StorageNode {
	node := anotherNode(name, worker)
	node.Spec.Config.SetDevices(nil)
	return node
}

// listing is a node of the test cluster on worker-2 listing devices.
func listing(devices ...string) *simplyblockv1alpha2.StorageNode {
	return testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices(devices)
	})
}

func TestADeviceInAnotherNodesAllowListIsClaimed(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil), anotherNodeAllowing("sn-0", "worker-2", "0000:5E:00.0"))

	response := validator.Handle(context.Background(), createReq(t, listing("0000:5e:00.0"), someoneElse))
	if response.Allowed {
		t.Fatal("a device in another cluster's node's allow list was admitted")
	}
	if !strings.Contains(response.Result.Message, "sn-0") {
		t.Errorf("the refusal does not name sn-0: %s", response.Result.Message)
	}
}

func TestANodeListingNoDeviceClaimsEveryDeviceOfItsWorker(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil), anotherNode("sn-0", "worker-2"))

	response := validator.Handle(context.Background(), createReq(t, listing("0000:5f:00.0"), someoneElse))
	if response.Allowed {
		t.Fatal("a device was admitted on a worker where another cluster's node takes every device")
	}
	for _, want := range []string{"sn-0", "0000:5f:00.0", "every eligible"} {
		if !strings.Contains(response.Result.Message, want) {
			t.Errorf("the refusal does not name %q: %s", want, response.Result.Message)
		}
	}
}

// arrayJournalCluster is a cluster of another name whose journals are LUNs on
// the array, the one kind of cluster an empty device list names no device on.
func arrayJournalCluster(name string) *simplyblockv1alpha2.StorageCluster {
	return nodeTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Name = name
		c.Spec.MultiAttach = &simplyblockv1alpha2.MultiAttachSpec{Array: &simplyblockv1alpha2.StorageArraySpec{}}
	})
}

func TestANodeStatingAnEmptyListClaimsNothing(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil), arrayJournalCluster(otherCluster),
		anotherNodeListingNone("sn-0", "worker-2"))

	response := validator.Handle(context.Background(), createReq(t, listing("0000:5e:00.0"), someoneElse))
	if !response.Allowed {
		t.Errorf("a node that names no device was taken for an owner: %s", response.Result.Message)
	}
}

// An empty list stored before the field told empty from unset was admitted on
// any cluster, and it meant every device. Outside an array-journal cluster it
// still does, and so does a node whose cluster is gone, whose meaning nothing
// can narrow.
func TestAStoredEmptyListOutsideAnArrayJournalClusterClaimsEveryDevice(t *testing.T) {
	for name, objects := range map[string][]client.Object{
		"its cluster uses local devices": {nodeTestCluster(nil), nodeTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
			c.Name = otherCluster
		})},
		"its cluster is gone": {nodeTestCluster(nil)},
	} {
		t.Run(name, func(t *testing.T) {
			validator := validatorFor(t, append(objects, anotherNodeListingNone("sn-0", "worker-2"))...)

			response := validator.Handle(context.Background(), createReq(t, listing("0000:5e:00.0"), someoneElse))
			if response.Allowed {
				t.Fatal("a device was admitted next to a stored empty list, which takes every device")
			}
			for _, want := range []string{"sn-0", "every eligible"} {
				if !strings.Contains(response.Result.Message, want) {
					t.Errorf("the refusal does not name %q: %s", want, response.Result.Message)
				}
			}
		})
	}
}

// A node of the cluster stored with an empty list takes every device wherever
// it runs, so moving it next to another cluster's list is refused.
func TestAMigrationOfAStoredEmptyListOntoAnotherClustersWorkerIsRefused(t *testing.T) {
	stored := testNode(func(n *simplyblockv1alpha2.StorageNode) { n.Spec.Config.SetDevices(nil) })
	validator := opsValidatorFor(t, nodeTestCluster(nil), stored,
		anotherNode("sn-7", migrationTarget, "0000:5e:00.0"))

	response := validator.Handle(context.Background(), migrationOf(t))
	if response.Allowed {
		t.Fatal("a node taking every device was moved next to sn-7's list")
	}
	if !strings.Contains(response.Result.Message, "sn-7") {
		t.Errorf("the refusal does not name sn-7: %s", response.Result.Message)
	}
}

// The node being created that lists no device takes every device of its
// worker, so another cluster's node there listing any is a double claim.
func TestANewNodeListingNoDeviceIsRefusedWhereAnotherClusterListsDevices(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil), anotherNode("sn-0", "worker-2", "0000:5e:00.0"))

	for _, user := range []string{someoneElse, operatorUser} {
		response := validator.Handle(context.Background(), createReq(t, testNode(nil), user))
		if response.Allowed {
			t.Fatalf("a node taking every device was admitted from %s next to sn-0's list", user)
		}
		for _, want := range []string{"sn-0", "0000:5e:00.0", "unset"} {
			if !strings.Contains(response.Result.Message, want) {
				t.Errorf("the refusal does not name %q: %s", want, response.Result.Message)
			}
		}
	}
}

// The nodes of one cluster on a worker share its devices, listed or not.
func TestNodesOfOneClusterListingNoDeviceShareTheWorker(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil), aSlotNode("sn-0", "worker-2"))

	response := validator.Handle(context.Background(), createReq(t, testNode(nil), operatorUser))
	if !response.Allowed {
		t.Errorf("a second slot node of the cluster was refused: %s", response.Result.Message)
	}
}

func TestAnEmptyDeviceListIsRefusedWhereANodeNeedsADevice(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil))

	response := validator.Handle(context.Background(), createReq(t, listing(), someoneElse))
	if response.Allowed {
		t.Fatal("a node naming no device was admitted on a cluster whose nodes use local devices")
	}
	if !strings.Contains(response.Result.Message, "spec.config.deviceNames is an empty list") {
		t.Errorf("the refusal does not say why: %s", response.Result.Message)
	}
}

func TestAnEmptyDeviceListIsAdmittedWhereTheJournalIsOnTheArray(t *testing.T) {
	cluster := nodeTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Spec.MultiAttach = &simplyblockv1alpha2.MultiAttachSpec{Array: &simplyblockv1alpha2.StorageArraySpec{}}
	})
	validator := validatorFor(t, cluster)

	response := validator.Handle(context.Background(), createReq(t, listing(), someoneElse))
	if !response.Allowed && strings.Contains(response.Result.Message, "deviceNames") {
		t.Errorf("a node of an array-journal cluster naming no device was refused: %s", response.Result.Message)
	}
}

func TestARestartAddingADeviceWhereAnotherClusterTakesEveryDeviceIsRefused(t *testing.T) {
	validator := opsValidatorFor(t, nodeTestCluster(nil), listing("0000:02:00.0"), anotherNode("sn-0", "worker-2"))

	response := validator.Handle(context.Background(), restartOf(t, "0000:5e:00.0"))
	if response.Allowed {
		t.Fatal("the restart was admitted although sn-0 on the worker takes every device")
	}
	if !strings.Contains(response.Result.Message, "sn-0") {
		t.Errorf("the refusal does not name sn-0: %s", response.Result.Message)
	}
}

// A node that lists no device takes every device wherever it runs, so it brings
// all of the target's devices there.
func TestAMigrationOfANodeListingNoDeviceOntoAnotherClustersWorkerIsRefused(t *testing.T) {
	validator := opsValidatorFor(t, nodeTestCluster(nil), testNode(nil),
		anotherNode("sn-7", migrationTarget, "0000:5e:00.0"))

	response := validator.Handle(context.Background(), migrationOf(t))
	if response.Allowed {
		t.Fatal("a node taking every device was moved next to sn-7's list")
	}
	if !strings.Contains(response.Result.Message, "sn-7") {
		t.Errorf("the refusal does not name sn-7: %s", response.Result.Message)
	}
}
