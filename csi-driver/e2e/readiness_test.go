// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What "CSI driver components should be running" accepts while a node is lost.
//
// With standby controller replicas, a replica on a lost node waits out its
// lease term while a Ready one takes over, and the StatefulSet keeps that
// replica until the node is removed. Asking for every replica Ready failed the
// spec for as long as the node was down, while a replica that is not Ready on a
// Ready node (crash-looping) must still fail it, on 2026-12-16 on cluster_81 with the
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

func controllerSts() *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: controllerStsName, Namespace: testNS},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "csi-controller"}},
		},
	}
}

func controllerPod(name, nodeName string, ready bool) *corev1.Pod {
	pod := nodePluginPod(name, nodeName, ready)
	pod.Labels = map[string]string{"app": "csi-controller"}
	return pod
}

func controllerServesFor(t *testing.T, objects ...runtime.Object) bool {
	t.Helper()
	sts := controllerSts()
	serves, err := controllerServes(context.Background(), kfake.NewSimpleClientset(append(objects, sts)...), sts)
	if err != nil {
		t.Fatalf("controllerServes: %v", err)
	}
	return serves
}

func TestEveryControllerReplicaOnAReadyNodeMustBeReady(t *testing.T) {
	ready, lost := node("a", true), node("lost", false)
	b, c := node("b", true), node("c", true)
	for _, tc := range []struct {
		name    string
		objects []runtime.Object
		want    bool
	}{
		{"a single replica, Ready", []runtime.Object{ready, controllerPod("c-0", "a", true)}, true},
		{"a single replica, not Ready", []runtime.Object{ready, controllerPod("c-0", "a", false)}, false},
		{"three replicas, all Ready", []runtime.Object{ready, b, c,
			controllerPod("c-0", "a", true), controllerPod("c-1", "b", true), controllerPod("c-2", "c", true)}, true},
		{"three replicas, one on a lost node", []runtime.Object{ready, b, lost,
			controllerPod("c-0", "a", true), controllerPod("c-1", "b", true), controllerPod("c-2", "lost", false)}, true},
		// Review on #1190: with "one Ready is enough" two crash-looping
		// replicas passed the spec.
		{"three replicas, two crash-looping on Ready nodes", []runtime.Object{ready, b, c,
			controllerPod("c-0", "a", true), controllerPod("c-1", "b", false), controllerPod("c-2", "c", false)}, false},
		// controller-ha.md: a replica with no eligible node left stays
		// Pending while the others serve.
		{"three replicas, one with no node to run on", []runtime.Object{ready, b,
			controllerPod("c-0", "a", true), controllerPod("c-1", "b", true), controllerPod("c-2", "", false)}, true},
		{"every replica on a lost node", []runtime.Object{lost, controllerPod("c-0", "lost", false)}, false},
	} {
		if got := controllerServesFor(t, tc.objects...); got != tc.want {
			t.Errorf("%s: controllerServes = %v, want %v", tc.name, got, tc.want)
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

// nodePluginPodFor is a plugin pod the scheduler has not bound yet: the
// DaemonSet names its node in the pod's node affinity.
func nodePluginPodFor(name, nodeName string) *corev1.Pod {
	pod := nodePluginPod(name, "", false)
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{
				Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{nodeName},
			}}}},
		},
	}}
	return pod
}

// Review on #1190: a plugin pod with no node yet was counted as one on a lost
// node. It is the pod of the node its affinity names.
func TestAnUnboundPluginPodForAReadyNodeIsNotReady(t *testing.T) {
	if nodeServerReadyFor(t, nodePluginDs(2, 2), node("a", true), node("b", true),
		nodePluginPod("p-a", "a", true), nodePluginPodFor("p-b", "b")) {
		t.Error("a Ready node's plugin pod is not scheduled yet: want not ready")
	}
}

func TestAnUnboundPluginPodForALostNodeIsLeftOut(t *testing.T) {
	if !nodeServerReadyFor(t, nodePluginDs(3, 3), node("a", true), node("b", true), node("lost", false),
		nodePluginPod("p-a", "a", true), nodePluginPod("p-b", "b", true), nodePluginPodFor("p-lost", "lost")) {
		t.Error("the only pod not Ready is for a lost node: want ready")
	}
}
