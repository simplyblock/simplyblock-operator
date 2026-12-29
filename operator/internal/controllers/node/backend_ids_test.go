// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The control plane's ids of the nodes and devices, beside their object names.
//
// The operator's gauges name a node and a device by their objects, the
// management API's by the control plane's ids. The two info gauges say which
// id is which object, so a rule over the API's metrics can carry the object
// names, and an alert of the control plane's can be matched with the
// operator's alert on the same node or device.

package node

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func infoNode(name, uuid string) *simplyblockv1alpha2.StorageNode {
	return &simplyblockv1alpha2.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Namespace: "sb", Name: name},
		Spec:       simplyblockv1alpha2.StorageNodeSpec{ClusterRef: "c-info"},
		Status:     simplyblockv1alpha2.StorageNodeStatus{UUID: uuid, Phase: simplyblockv1alpha2.StorageNodePhaseOnline},
	}
}

func TestANodeSaysWhichBackendNodeItIs(t *testing.T) {
	r := &StorageNodeReconciler{}
	r.observePhase(infoNode("n-info", "11111111-aaaa"))

	if got := testutil.ToFloat64(nodeInfo.WithLabelValues("c-info", "n-info", "11111111-aaaa")); got != 1 {
		t.Errorf("simplyblock_storagenode_info{cluster=c-info,node=n-info,snode=11111111-aaaa} = %v, want 1", got)
	}
}

// A node that is not in the control plane yet has no id to give, and an empty
// one would match every alert that names no node.
func TestANodeWithoutABackendNodeSaysNothing(t *testing.T) {
	r := &StorageNodeReconciler{}
	before := testutil.CollectAndCount(nodeInfo)
	r.observePhase(infoNode("n-noid", ""))
	if got := testutil.CollectAndCount(nodeInfo); got != before {
		t.Errorf("%d info series more for a node without a backend node", got-before)
	}
}

// A node that is replaced keeps its object and gets another backend node. Two
// series for one object would name two ids as the same node.
func TestANodesNewBackendNodeReplacesTheOld(t *testing.T) {
	r := &StorageNodeReconciler{}
	before := testutil.CollectAndCount(nodeInfo)
	r.observePhase(infoNode("n-swap", "old-id"))
	r.observePhase(infoNode("n-swap", "new-id"))

	if got := testutil.CollectAndCount(nodeInfo) - before; got != 1 {
		t.Fatalf("%d info series for n-swap, want only the new one", got)
	}
	if got := testutil.ToFloat64(nodeInfo.WithLabelValues("c-info", "n-swap", "new-id")); got != 1 {
		t.Errorf("the new id is not published: %v", got)
	}
}

// A node whose object is deleted leaves no series: the same backend node
// under a new object would otherwise be named as both.
func TestADeletedNodeIsNoBackendNodeAnyMore(t *testing.T) {
	r := &StorageNodeReconciler{}
	before := testutil.CollectAndCount(nodeInfo)
	r.observePhase(infoNode("n-gone", "gone-id"))
	observeNodeInfo("c-info", "n-gone", "")
	if got := testutil.CollectAndCount(nodeInfo) - before; got != 0 {
		t.Errorf("%d info series left of a deleted node", got)
	}
}

func TestEveryPathThatLetsANodeGoDropsItsInfo(t *testing.T) {
	src, err := os.ReadFile("storagenode_controller.go")
	if err != nil {
		t.Fatal(err)
	}
	removals := strings.Count(string(src), "controllerutil.RemoveFinalizer(node, NodeFinalizer)")
	drops := strings.Count(string(src), `observeNodeInfo(node.Spec.ClusterRef, node.Name, "")`)
	if removals == 0 || drops != removals {
		t.Errorf("%d paths remove the node's finalizer and %d of them drop its info", removals, drops)
	}
}

func TestADeviceSaysWhichBackendDeviceItIs(t *testing.T) {
	c := newCollector(t, nil,
		collectorDevice("production-7f3a9c-5e0000a1", simplyblockv1alpha2.StorageDevicePhaseOnline, sdDevice, 4096))
	if err := c.collect(context.Background()); err != nil {
		t.Fatalf("collect: %v", err)
	}

	if got := testutil.ToFloat64(deviceInfo.WithLabelValues(
		"production", sdNodeCR, "production-7f3a9c-5e0000a1", sdDevice)); got != 1 {
		t.Errorf("simplyblock_storagedevice_info for the device = %v, want 1", got)
	}
}

// Like every device gauge, it is gone with its device.
func TestTheInfoOfADeviceThatIsGoneIsDropped(t *testing.T) {
	c := newCollector(t, nil,
		collectorDevice("production-7f3a9c-5e0000a1", simplyblockv1alpha2.StorageDevicePhaseOnline, sdDevice, 4096))
	if err := c.collect(context.Background()); err != nil {
		t.Fatalf("collect: %v", err)
	}
	gone := newCollector(t, nil)
	if err := gone.collect(context.Background()); err != nil {
		t.Fatalf("collect: %v", err)
	}
	if got := testutil.CollectAndCount(deviceInfo); got != 0 {
		t.Errorf("%d info series left of a device that is gone", got)
	}
}
