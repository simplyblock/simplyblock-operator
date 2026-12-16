// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What "CSI driver components should be running" accepts while a node is lost.
//
// With standby controller replicas, a replica on a lost node waits out its
// lease term while a Ready one takes over, and the StatefulSet keeps that
// replica until the node is removed. Asking for every replica Ready failed the
// spec for as long as the node was down, on 2026-12-16 on cluster_81 with the
// controller serving every other spec through its standbys. The node plugin's
// pod on the lost node cannot be Ready either, and stages nothing meanwhile.

package e2e

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kfake "k8s.io/client-go/kubernetes/fake"
)

func controllerSts(replicas, ready int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		Spec:   appsv1.StatefulSetSpec{Replicas: &replicas},
		Status: appsv1.StatefulSetStatus{Replicas: replicas, ReadyReplicas: ready},
	}
}

func TestOneReadyControllerReplicaServes(t *testing.T) {
	for _, c := range []struct {
		name            string
		replicas, ready int32
		want            bool
	}{
		{"a single replica, Ready", 1, 1, true},
		{"a single replica, not Ready", 1, 0, false},
		{"three replicas, all Ready", 3, 3, true},
		{"three replicas, one on a lost node", 3, 2, true},
		{"three replicas, one left", 3, 1, true},
		{"three replicas, none Ready", 3, 0, false},
	} {
		if got := controllerServes(controllerSts(c.replicas, c.ready)); got != c.want {
			t.Errorf("%s: controllerServes = %v, want %v", c.name, got, c.want)
		}
	}
}

const testNS = "simplyblock"

func node(name string, ready bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}},
	}
}

func nodePluginPod(name, nodeName string, ready bool) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS, Labels: map[string]string{"app": "csi-node"}},
		Spec:       corev1.PodSpec{NodeName: nodeName},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
	}
}

// nodePluginDs is the node plugin's DaemonSet as its controller reports it:
// desired pods wanted, scheduled of them running on a node that should run one.
func nodePluginDs(desired, scheduled int32) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: nodeDsName, Namespace: testNS},
		Spec:       appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "csi-node"}}},
		Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: desired, CurrentNumberScheduled: scheduled},
	}
}

func nodeServerReadyFor(t *testing.T, objects ...runtime.Object) bool {
	t.Helper()
	ready, err := nodeServerReady(context.Background(), kfake.NewSimpleClientset(objects...), testNS)
	if err != nil {
		t.Fatalf("nodeServerReady: %v", err)
	}
	return ready
}

func TestTheNodePluginIsReadyWhenEveryReadyNodeRunsIt(t *testing.T) {
	if !nodeServerReadyFor(t, nodePluginDs(2, 2), node("a", true), node("b", true),
		nodePluginPod("p-a", "a", true), nodePluginPod("p-b", "b", true)) {
		t.Error("every node Ready with a Ready plugin pod: want ready")
	}
}

func TestAPluginPodOnALostNodeIsLeftOut(t *testing.T) {
	// Before the DaemonSet controller drops the lost node: it still wants three.
	if !nodeServerReadyFor(t, nodePluginDs(3, 3), node("a", true), node("b", true), node("lost", false),
		nodePluginPod("p-a", "a", true), nodePluginPod("p-b", "b", true), nodePluginPod("p-lost", "lost", false)) {
		t.Error("the only pod not Ready is on a lost node: want ready")
	}
}

func TestANotReadyPluginPodOnAReadyNodeIsNotReady(t *testing.T) {
	if nodeServerReadyFor(t, nodePluginDs(2, 2), node("a", true), node("b", true),
		nodePluginPod("p-a", "a", true), nodePluginPod("p-b", "b", false)) {
		t.Error("a Ready node's plugin pod is not Ready: want not ready")
	}
}

func TestAReadyNodeMissingItsPluginPodIsNotReady(t *testing.T) {
	if nodeServerReadyFor(t, nodePluginDs(2, 1), node("a", true), node("b", true),
		nodePluginPod("p-a", "a", true)) {
		t.Error("a Ready node has no plugin pod yet: want not ready")
	}
}

func TestALostNodeTheDaemonSetAlreadyDroppedIsNotCountedTwice(t *testing.T) {
	// Live on cluster_81: five plugin pods, one on the lost node, and the
	// DaemonSet already down to four desired and four scheduled.
	if !nodeServerReadyFor(t, nodePluginDs(2, 2), node("a", true), node("b", true), node("lost", false),
		nodePluginPod("p-a", "a", true), nodePluginPod("p-b", "b", true), nodePluginPod("p-lost", "lost", true)) {
		t.Error("the DaemonSet already left the lost node out of its desired count: want ready")
	}
}

func TestAMissingPodIsNotHiddenByALostNodeTheDaemonSetDropped(t *testing.T) {
	// The DaemonSet already wants two pods (a, b) and not the lost node's; b
	// has none. Subtracting the lost node's pod from two would hide that.
	if nodeServerReadyFor(t, nodePluginDs(2, 1), node("a", true), node("b", true), node("lost", false),
		nodePluginPod("p-a", "a", true), nodePluginPod("p-lost", "lost", true)) {
		t.Error("a Ready node has no plugin pod: want not ready")
	}
}
