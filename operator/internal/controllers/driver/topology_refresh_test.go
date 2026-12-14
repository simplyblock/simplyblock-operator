// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the node plugin restart that brings a CSINode's topology keys back
// in line with its worker's labels, driven reconcile by reconcile against a
// fake client.

package driver

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/simplyblock/atlas/kube"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	topoWorker      = "worker-1"
	topoOtherWorker = "worker-2"
	topoClusterUUID = "6c8b0f4e-1f0a-4a44-9b8e-1d3c2a7f9e10"
)

// topoSlotKey is the label key of one storage-node slot of the test cluster.
func topoSlotKey(slot string) string {
	return kube.LabelStorageNodeUUIDPrefix + topoClusterUUID + "." + slot
}

// topoStaticLabels are labels the node plugin publishes that never change
// while it runs, and therefore never call for a restart.
func topoStaticLabels() map[string]string {
	return map[string]string{
		"topology.kubernetes.io/zone":   "eu-central-1a",
		"topology.kubernetes.io/region": "eu-central-1",
		"kubernetes.io/hostname":        topoWorker,
	}
}

func topoNode(name string, labels map[string]string) *corev1.Node {
	merged := topoStaticLabels()
	merged["kubernetes.io/hostname"] = name
	for k, v := range labels {
		merged[k] = v
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: merged}}
}

// topoCSINode is what kubelet recorded when the node plugin registered: the
// static keys plus the given ones.
func topoCSINode(name, driver string, keys ...string) *storagev1.CSINode {
	all := append([]string{"topology.kubernetes.io/region", "topology.kubernetes.io/zone"}, keys...)
	return &storagev1.CSINode{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{
			{Name: "ebs.csi.aws.com", NodeID: name, TopologyKeys: []string{"topology.ebs.csi.aws.com/zone"}},
			{Name: driver, NodeID: name, TopologyKeys: all},
		}},
	}
}

// topoPluginPod is the node plugin pod the driver's DaemonSet runs on a worker.
func topoPluginPod(d *simplyblockv1alpha2.SimplyblockDriver, name, worker string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: d.Namespace, UID: types.UID(name),
			Labels: map[string]string{"app": names(d).nodeDaemonSet},
		},
		Spec: corev1.PodSpec{NodeName: worker},
	}
}

func topoReconciler(t *testing.T, objects ...client.Object) *NodeTopologyReconciler {
	t.Helper()
	return &NodeTopologyReconciler{
		Client:   fake.NewClientBuilder().WithScheme(reconcilerScheme(t)).WithObjects(objects...).Build(),
		Recorder: events.NewFakeRecorder(16),
	}
}

func topoReconcile(t *testing.T, r *NodeTopologyReconciler, worker string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: worker}}); err != nil {
		t.Fatalf("reconcile %s: %v", worker, err)
	}
}

func topoPodExists(t *testing.T, r *NodeTopologyReconciler, namespace, name string) bool {
	t.Helper()
	var pod corev1.Pod
	err := r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, &pod)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatalf("get pod %s: %v", name, err)
	}
	return true
}

// Regression: #1090. The node plugin registered before the worker's first
// storage node existed, so its CSINode lists no slot key, while the operator
// has labeled the worker since. external-provisioner passes CreateVolume only
// the keys the CSINode lists, so pod-affinity placement never saw the slot.
// The plugin on that worker has to register again, which takes a restart.
func TestNodeTopologyRestartsThePluginWhenASlotKeyIsAddedLater(t *testing.T) {
	d := testDriver("simplyblock")
	worker := topoNode(topoWorker, map[string]string{topoSlotKey("0"): "sn-a"})
	r := topoReconciler(t, d, worker,
		topoCSINode(topoWorker, driverName(d)),
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker),
		topoPluginPod(d, "simplyblock-csi-node-fghij", topoOtherWorker),
	)

	topoReconcile(t, r, topoWorker)

	if topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Errorf("the node plugin on %s registered without %s and was not restarted",
			topoWorker, topoSlotKey("0"))
	}
	if !topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-fghij") {
		t.Errorf("the node plugin on %s was restarted for another worker's labels", topoOtherWorker)
	}
}

// Regression: #1090. A two-socket worker gains its second slot after the plugin
// registered the first: the second key has to reach the CSINode too.
func TestNodeTopologyRestartsThePluginWhenAWorkerGainsASecondSlot(t *testing.T) {
	d := testDriver("simplyblock")
	worker := topoNode(topoWorker, map[string]string{topoSlotKey("0"): "sn-a", topoSlotKey("1"): "sn-b"})
	r := topoReconciler(t, d, worker,
		topoCSINode(topoWorker, driverName(d), topoSlotKey("0")),
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker),
	)

	topoReconcile(t, r, topoWorker)

	if topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Errorf("the node plugin registered only slot 0 of two and was not restarted")
	}
}

// Regression: #1090, the reverse direction. A storage node removed from the
// worker, or moved off it, takes its slot label away while the CSINode keeps
// the key. external-provisioner fails CreateVolume for every claim scheduled
// to a Node that lacks a key its CSINode lists, so the plugin must register
// again without it.
func TestNodeTopologyRestartsThePluginWhenASlotKeyIsRemoved(t *testing.T) {
	d := testDriver("simplyblock")
	worker := topoNode(topoWorker, nil)
	r := topoReconciler(t, d, worker,
		topoCSINode(topoWorker, driverName(d), topoSlotKey("0")),
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker),
	)

	topoReconcile(t, r, topoWorker)

	if topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Errorf("the worker lost %s but its node plugin still registers it and was not restarted",
			topoSlotKey("0"))
	}
}

// Regression: #1090. A storage node that moves to another worker leaves one
// worker with a key too many and the other with one too few. Both plugins
// register again.
func TestNodeTopologyRestartsBothPluginsWhenAStorageNodeMoves(t *testing.T) {
	d := testDriver("simplyblock")
	left := topoNode(topoWorker, nil)
	joined := topoNode(topoOtherWorker, map[string]string{topoSlotKey("0"): "sn-a"})
	r := topoReconciler(t, d, left, joined,
		topoCSINode(topoWorker, driverName(d), topoSlotKey("0")),
		topoCSINode(topoOtherWorker, driverName(d)),
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker),
		topoPluginPod(d, "simplyblock-csi-node-fghij", topoOtherWorker),
	)

	topoReconcile(t, r, topoWorker)
	topoReconcile(t, r, topoOtherWorker)

	if topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Errorf("the worker the storage node left still registers its slot")
	}
	if topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-fghij") {
		t.Errorf("the worker the storage node moved to does not register its slot")
	}
}

// A pool label taken off a worker leaves the same stale key as a slot label,
// and fails CreateVolume the same way. A restart for a slot change registers
// whatever pool keys the worker carries at that moment, so the pool keys have
// to be kept in step too, or a later pool change breaks the worker.
func TestNodeTopologyRestartsThePluginWhenAPoolLabelIsRemoved(t *testing.T) {
	d := testDriver("simplyblock")
	poolKey := kube.LabelPoolPrefix + "pool-1"
	worker := topoNode(topoWorker, map[string]string{topoSlotKey("0"): "sn-a"})
	r := topoReconciler(t, d, worker,
		topoCSINode(topoWorker, driverName(d), topoSlotKey("0"), poolKey),
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker),
	)

	topoReconcile(t, r, topoWorker)

	if topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Errorf("the worker left pool-1 but its node plugin still registers %s", poolKey)
	}
}

// The negative of the cases above: a CSINode that lists exactly the keys the
// worker carries is left alone, and so is a slot whose storage node changed
// while its key stayed. The key leaves the UUID out precisely so that a
// replaced storage node changes only the value.
func TestNodeTopologyLeavesAPluginInStepAlone(t *testing.T) {
	d := testDriver("simplyblock")
	worker := topoNode(topoWorker, map[string]string{
		topoSlotKey("0"):            "sn-replacement",
		kube.LabelPoolPrefix + "p1": kube.LabelPoolAllowed,
		kube.LabelVDOCapable:        "true",
	})
	r := topoReconciler(t, d, worker,
		topoCSINode(topoWorker, driverName(d), topoSlotKey("0"), kube.LabelPoolPrefix+"p1"),
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker),
	)

	topoReconcile(t, r, topoWorker)

	if !topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Errorf("a node plugin whose registered keys match its worker was restarted")
	}
}

// The restart is recorded on the worker, and a plugin that still does not
// list the keys after it is not restarted again for the same key set. An
// older driver image that does not publish a key would otherwise be restarted
// on every reconcile, forever.
func TestNodeTopologyRestartsOncePerKeySet(t *testing.T) {
	d := testDriver("simplyblock")
	worker := topoNode(topoWorker, map[string]string{topoSlotKey("0"): "sn-a"})
	r := topoReconciler(t, d, worker,
		topoCSINode(topoWorker, driverName(d)),
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker),
	)

	topoReconcile(t, r, topoWorker)
	if topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Fatalf("the first pass did not restart the stale node plugin")
	}

	// The DaemonSet's replacement comes up and, in this case, registers the
	// same stale set again.
	if err := r.Create(context.Background(), topoPluginPod(d, "simplyblock-csi-node-klmno", topoWorker)); err != nil {
		t.Fatal(err)
	}
	topoReconcile(t, r, topoWorker)

	if !topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-klmno") {
		t.Errorf("the replacement plugin was restarted again for a key set it was already restarted for")
	}

	// A further change to the worker's keys is a new key set, and restarts it.
	var current corev1.Node
	if err := r.Get(context.Background(), types.NamespacedName{Name: topoWorker}, &current); err != nil {
		t.Fatal(err)
	}
	current.Labels[topoSlotKey("1")] = "sn-b"
	if err := r.Update(context.Background(), &current); err != nil {
		t.Fatal(err)
	}
	topoReconcile(t, r, topoWorker)

	if topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-klmno") {
		t.Errorf("the worker gained slot 1 and its node plugin was not restarted")
	}
}

// A worker whose CSINode has no entry for the driver has a plugin that has not
// registered yet. It reads the labels when it does, so there is nothing to
// restart.
func TestNodeTopologyLeavesAnUnregisteredPluginAlone(t *testing.T) {
	d := testDriver("simplyblock")
	worker := topoNode(topoWorker, map[string]string{topoSlotKey("0"): "sn-a"})
	csiNode := topoCSINode(topoWorker, "another.csi.driver")
	r := topoReconciler(t, d, worker, csiNode,
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker),
	)

	topoReconcile(t, r, topoWorker)

	if !topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Errorf("a node plugin that has not registered yet was restarted")
	}
}

// A worker with no CSINode yet and a Node that is gone are both nothing to do.
func TestNodeTopologyToleratesMissingObjects(t *testing.T) {
	d := testDriver("simplyblock")
	r := topoReconciler(t, d, topoNode(topoWorker, map[string]string{topoSlotKey("0"): "sn-a"}),
		topoPluginPod(d, "simplyblock-csi-node-abcde", topoWorker))

	topoReconcile(t, r, topoWorker)
	topoReconcile(t, r, "no-such-worker")

	if !topoPodExists(t, r, d.Namespace, "simplyblock-csi-node-abcde") {
		t.Errorf("a node plugin was restarted on a worker with no CSINode")
	}
}

// The Node watch passes only a change to the runtime topology keys: the
// annotation this controller writes, a new storage node UUID under an
// unchanged slot key, and an unrelated label do not wake it.
func TestNodeTopologyWatchPassesOnlyKeyChanges(t *testing.T) {
	before := topoNode(topoWorker, map[string]string{topoSlotKey("0"): "sn-a"})
	cases := []struct {
		name   string
		mutate func(*corev1.Node)
		passes bool
	}{
		{"a slot key added", func(n *corev1.Node) { n.Labels[topoSlotKey("1")] = "sn-b" }, true},
		{"a slot key removed", func(n *corev1.Node) { delete(n.Labels, topoSlotKey("0")) }, true},
		{"a pool label added", func(n *corev1.Node) { n.Labels[kube.LabelPoolPrefix+"p1"] = kube.LabelPoolAllowed }, true},
		{"a slot's storage node replaced", func(n *corev1.Node) { n.Labels[topoSlotKey("0")] = "sn-c" }, false},
		{"the restart recorded", func(n *corev1.Node) {
			n.Annotations = map[string]string{topologyRefreshedForAnnotation: topoSlotKey("0")}
		}, false},
		{"an unrelated label", func(n *corev1.Node) { n.Labels["example.com/team"] = "storage" }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			after := before.DeepCopy()
			c.mutate(after)
			got := runtimeTopologyKeysChanged().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})
			if got != c.passes {
				t.Errorf("passes = %v, want %v", got, c.passes)
			}
		})
	}
}
