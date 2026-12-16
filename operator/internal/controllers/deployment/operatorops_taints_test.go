// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// How a discovery run treats tainted workers, beyond the dedicated storage
// taint the tests beside it cover: the taint Kubernetes puts on control-plane
// nodes, the condition taints the node lifecycle controller sets, and the
// effects a run does and does not have to tolerate.
//
// They live apart from operatorops_unit_test.go because they are about one
// question, whether discovery and the deployment it drafts agree on which
// tainted machines hold storage, and that file is already long.

package deployment

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// controlPlaneLabeled marks a node as a control-plane node the way kubeadm and
// most distributions do.
var controlPlaneLabeled = labeled("node-role.kubernetes.io/control-plane", "")

// legacyMasterTainted carries the taint clusters installed before the rename
// still put on their control-plane nodes.
func legacyMasterTainted(node *corev1.Node) {
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{
		Key: "node-role.kubernetes.io/master", Effect: corev1.TaintEffectNoSchedule,
	})
}

// declineFor is the WorkerDeclined event the run raised for one worker, or
// empty.
func declineFor(recorder *events.FakeRecorder, worker string) string {
	var declined string
	for len(recorder.Events) > 0 {
		line := <-recorder.Events
		if strings.Contains(line, WorkerDeclined) && strings.Contains(line, worker+" ") {
			declined = line
		}
	}
	return declined
}

// Regression: 2026-12-15-control-plane-taint-defeats-enable-control-plane-nodes.
// kubeadm and most distributions taint every control-plane node with
// node-role.kubernetes.io/control-plane:NoSchedule. A run told to include
// control-plane nodes still declined each one for that taint, so on those
// clusters the field did nothing unless the same run also tolerated the taint
// by hand.
func TestDiscoverIncludesATaintedControlPlaneNodeItWasToldToInclude(t *testing.T) {
	for _, tc := range []struct {
		name  string
		taint func(*corev1.Node)
	}{
		{"control-plane taint", tainted},
		{"legacy master taint", legacyMasterTainted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunner(t,
				discoverRun(&simplyblockv1alpha2.DiscoverSpec{EnableControlPlaneNodes: ptr.To(true)}),
				worker("worker-1"),
				worker("master-1", controlPlaneLabeled, tc.taint),
			)
			recorder := events.NewFakeRecorder(64)
			r.reconciler.Recorder = recorder

			r.step()
			_, ops := r.step()

			if !slices.Equal(ops.Status.Workers, []string{"master-1", "worker-1"}) {
				t.Errorf("the run settled on %v, want master-1 and worker-1; declined: %q",
					ops.Status.Workers, declineFor(recorder, "master-1"))
			}
		})
	}
}

// Enabling control-plane nodes tolerates the taint that marks them and no
// other: a control-plane node that also carries a taint the run does not
// tolerate is still declined, by that taint.
func TestDiscoverDeclinesAControlPlaneNodeForAnotherTaint(t *testing.T) {
	r := newRunner(t,
		discoverRun(&simplyblockv1alpha2.DiscoverSpec{EnableControlPlaneNodes: ptr.To(true)}),
		worker("worker-1"),
		worker("master-1", controlPlaneLabeled, tainted, gpuTainted),
	)
	recorder := events.NewFakeRecorder(64)
	r.reconciler.Recorder = recorder

	r.step()
	_, ops := r.step()

	if !slices.Equal(ops.Status.Workers, []string{"worker-1"}) {
		t.Errorf("the run settled on %v, want worker-1 alone", ops.Status.Workers)
	}
	if declined := declineFor(recorder, "master-1"); !strings.Contains(declined, "nvidia.com/gpu") {
		t.Errorf("the decline does not name the untolerated taint: %q", declined)
	}
}

// The control-plane taint is tolerated for control-plane nodes only. A node
// with no control-plane role that carries the taint anyway is declined for it,
// because nobody asked for it to be used.
func TestDiscoverDoesNotTolerateTheControlPlaneTaintOnAWorker(t *testing.T) {
	r := newRunner(t,
		discoverRun(&simplyblockv1alpha2.DiscoverSpec{EnableControlPlaneNodes: ptr.To(true)}),
		worker("worker-1"),
		worker("worker-2", tainted),
	)

	r.step()
	_, ops := r.step()

	if !slices.Equal(ops.Status.Workers, []string{"worker-1"}) {
		t.Errorf("the run settled on %v, want worker-1 alone", ops.Status.Workers)
	}
}

// Regression: 2026-12-15-control-plane-taint-defeats-enable-control-plane-nodes.
// A tainted control-plane node in a run that does not include control-plane
// nodes was declined for its taint, which sent a reviewer to
// spec.discover.tolerations. Tolerating the taint only got the node declined
// for its role on the next run, so the event names the setting that resolves
// both.
func TestDiscoverDeclinesATaintedControlPlaneNodeForItsRole(t *testing.T) {
	r := newRunner(t,
		discoverRun(nil),
		worker("worker-1"),
		worker("master-1", controlPlaneLabeled, tainted),
	)
	recorder := events.NewFakeRecorder(64)
	r.reconciler.Recorder = recorder

	r.step()
	_, ops := r.step()

	if !slices.Equal(ops.Status.Workers, []string{"worker-1"}) {
		t.Errorf("the run settled on %v, want worker-1 alone", ops.Status.Workers)
	}
	declined := declineFor(recorder, "master-1")
	if !strings.Contains(declined, "enableControlPlaneNodes") {
		t.Errorf("the decline does not name enableControlPlaneNodes: %q", declined)
	}
	if strings.Contains(declined, "spec.discover.tolerations") {
		t.Errorf("the decline sends the reviewer to the tolerations: %q", declined)
	}
}

// Regression: 2026-12-15-control-plane-taint-defeats-enable-control-plane-nodes.
// A draft that includes a tainted control-plane node has to tolerate its taint,
// or the storage-node DaemonSet the approved draft builds schedules nowhere on
// it, and discovery and the deployment disagree about that machine.
func TestTheDraftToleratesTheControlPlaneTaintOfTheNodesItIncludes(t *testing.T) {
	r := newRunner(t,
		discoverRun(&simplyblockv1alpha2.DiscoverSpec{
			EnableControlPlaneNodes: ptr.To(true),
			Tolerations:             storagePlaneTaint,
		}),
		worker("worker-1", storagePlaneTainted),
		worker("master-1", controlPlaneLabeled, tainted),
	)
	recorder := events.NewFakeRecorder(256)
	r.reconciler.Recorder = recorder

	config := runToDraft(t, r, "master-1", "worker-1")

	if config.Spec.Cluster == nil {
		t.Fatal("the draft describes no cluster")
	}
	tolerations := config.Spec.Cluster.Tolerations
	if !slices.Contains(tolerations, storagePlaneTaint[0]) {
		t.Errorf("the draft lost the run's own toleration: %+v", tolerations)
	}
	controlPlane := corev1.Toleration{
		Key:      "node-role.kubernetes.io/control-plane",
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	}
	if !slices.Contains(tolerations, controlPlane) {
		t.Errorf("the draft tolerates %+v, and not the control-plane taint of master-1", tolerations)
	}

	var noted bool
	for len(recorder.Events) > 0 {
		line := <-recorder.Events
		if strings.Contains(line, ConfigWritten) && strings.Contains(line, "master-1") &&
			strings.Contains(line, "node-role.kubernetes.io/control-plane") {
			noted = true
		}
	}
	if !noted {
		t.Error("no note says why the draft tolerates the control-plane taint")
	}
}

// The other half of the pair above: a compact cluster whose control-plane nodes
// carry no taint, as OpenShift sets one up, gets no toleration it does not need.
func TestTheDraftAddsNoControlPlaneTolerationForUntaintedNodes(t *testing.T) {
	compact := labeled("node-role.kubernetes.io/worker", "")
	r := newRunner(t,
		discoverRun(nil),
		worker("master-1", controlPlaneLabeled, compact),
		worker("master-2", controlPlaneLabeled, compact),
	)

	config := runToDraft(t, r, "master-1", "master-2")

	if config.Spec.Cluster == nil {
		t.Fatal("the draft describes no cluster")
	}
	if len(config.Spec.Cluster.Tolerations) != 0 {
		t.Errorf("the draft tolerates %+v for nodes with no taint", config.Spec.Cluster.Tolerations)
	}
}

// Regression: 2026-12-15-condition-taint-sends-reviewer-to-tolerations. The
// node lifecycle controller taints a node while it reports a condition such as
// memory pressure or not being ready. Declining the node is right, since a
// probe there would fail or be evicted, but the event told the reviewer that
// spec.discover.tolerations did not tolerate the taint. Tolerating it would copy
// a toleration for a transient condition onto every storage node, so the event
// says what the taint is and that a later run picks the node up.
func TestDiscoverDeclinesAWorkerUnderAConditionTaintAsTransient(t *testing.T) {
	for _, taint := range []corev1.Taint{
		{Key: "node.kubernetes.io/memory-pressure", Effect: corev1.TaintEffectNoSchedule},
		{Key: "node.kubernetes.io/not-ready", Effect: corev1.TaintEffectNoExecute},
		{Key: "node.cloudprovider.kubernetes.io/uninitialized", Value: "true", Effect: corev1.TaintEffectNoSchedule},
	} {
		t.Run(taint.Key, func(t *testing.T) {
			r := newRunner(t,
				discoverRun(nil),
				worker("worker-1"),
				worker("worker-2", func(node *corev1.Node) { node.Spec.Taints = []corev1.Taint{taint} }),
			)
			recorder := events.NewFakeRecorder(64)
			r.reconciler.Recorder = recorder

			r.step()
			_, ops := r.step()

			if !slices.Equal(ops.Status.Workers, []string{"worker-1"}) {
				t.Errorf("the run settled on %v, want worker-1 alone", ops.Status.Workers)
			}
			declined := declineFor(recorder, "worker-2")
			if !strings.Contains(declined, taint.Key) {
				t.Errorf("the decline does not name the taint: %q", declined)
			}
			if strings.Contains(declined, "spec.discover.tolerations") {
				t.Errorf("the decline sends the reviewer to the tolerations: %q", declined)
			}
			if !strings.Contains(declined, "run discovery again") {
				t.Errorf("the decline does not say a later run includes the worker: %q", declined)
			}
		})
	}
}

// A NoExecute taint dedicates a machine as surely as a NoSchedule one, and a
// run that tolerates it inspects the machine.
func TestDiscoverInspectsAWorkerWhoseNoExecuteTaintTheRunTolerates(t *testing.T) {
	r := newRunner(t,
		discoverRun(&simplyblockv1alpha2.DiscoverSpec{Tolerations: []corev1.Toleration{{
			Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "storage",
			Effect: corev1.TaintEffectNoExecute,
		}}}),
		worker("storage-1", func(node *corev1.Node) {
			node.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "storage", Effect: corev1.TaintEffectNoExecute}}
		}),
	)

	r.step()
	_, ops := r.step()

	if !slices.Equal(ops.Status.Workers, []string{"storage-1"}) {
		t.Errorf("the run settled on %v, want storage-1", ops.Status.Workers)
	}
}

// PreferNoSchedule keeps no pod off a node, the storage-node DaemonSet's
// included, so a run that does not tolerate it still inspects the node.
func TestDiscoverInspectsAWorkerWithAPreferNoScheduleTaint(t *testing.T) {
	r := newRunner(t,
		discoverRun(nil),
		worker("worker-1", func(node *corev1.Node) {
			node.Spec.Taints = []corev1.Taint{{Key: "batch", Effect: corev1.TaintEffectPreferNoSchedule}}
		}),
	)

	r.step()
	_, ops := r.step()

	if !slices.Equal(ops.Status.Workers, []string{"worker-1"}) {
		t.Errorf("the run settled on %v, want worker-1", ops.Status.Workers)
	}
}

// growthTarget is the StorageCluster a growth run names, tolerating what is
// given.
func growthTarget(tolerations ...corev1.Toleration) *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sb-cluster", Namespace: opsNamespace},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			StorageNodes: &simplyblockv1alpha2.StorageNodesSpec{Tolerations: tolerations},
		},
	}
}

// Regression: 2026-12-16-growth-run-takes-an-untolerated-control-plane-node.
// A growth draft adds nodes to a cluster that exists, whose storage-node
// DaemonSet tolerates what that cluster states and nothing the draft says. A
// growth run tolerated the control-plane taint on its own authority, so it
// drafted a tainted control-plane node the cluster's DaemonSet never schedules
// on. The node is declined, and the event names the cluster whose tolerations
// decide it.
func TestAGrowthRunDeclinesAControlPlaneNodeTheClusterDoesNotTolerate(t *testing.T) {
	r := newRunner(t,
		discoverRun(&simplyblockv1alpha2.DiscoverSpec{
			ClusterRef:              "sb-cluster",
			EnableControlPlaneNodes: ptr.To(true),
		}),
		growthTarget(),
		worker("worker-1"),
		worker("master-1", controlPlaneLabeled, tainted),
	)
	recorder := events.NewFakeRecorder(64)
	r.reconciler.Recorder = recorder

	r.step()
	_, ops := r.step()

	if !slices.Equal(ops.Status.Workers, []string{"worker-1"}) {
		t.Errorf("the run settled on %v, want worker-1 alone", ops.Status.Workers)
	}
	declined := declineFor(recorder, "master-1")
	if !strings.Contains(declined, "sb-cluster") || !strings.Contains(declined, "spec.storageNodes.tolerations") {
		t.Errorf("the decline does not name the cluster whose tolerations decide it: %q", declined)
	}
}

// The other half: a growth run against a cluster whose storage nodes tolerate
// the control-plane taint inspects the tainted control-plane node.
func TestAGrowthRunInspectsAControlPlaneNodeTheClusterTolerates(t *testing.T) {
	r := newRunner(t,
		discoverRun(&simplyblockv1alpha2.DiscoverSpec{
			ClusterRef:              "sb-cluster",
			EnableControlPlaneNodes: ptr.To(true),
		}),
		growthTarget(corev1.Toleration{
			Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists,
		}),
		worker("worker-1"),
		worker("master-1", controlPlaneLabeled, tainted),
	)

	r.step()
	_, ops := r.step()

	if !slices.Equal(ops.Status.Workers, []string{"master-1", "worker-1"}) {
		t.Errorf("the run settled on %v, want master-1 and worker-1", ops.Status.Workers)
	}
}

// Regression: 2026-12-16-noexecute-control-plane-taint-evicts-the-probe. A
// control-plane taint with the NoExecute effect passed inspection, but the
// probe Job carried only the run's own tolerations, and the kubelet refuses or
// evicts a pod pinned with spec.nodeName for an untolerated NoExecute taint. The
// worker ended as one the run could not describe rather than being probed.
func TestTheProbeOnAControlPlaneNodeToleratesItsTaint(t *testing.T) {
	noExecute := func(node *corev1.Node) {
		node.Spec.Taints = []corev1.Taint{{
			Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoExecute,
		}}
	}
	r := newRunner(t,
		discoverRun(&simplyblockv1alpha2.DiscoverSpec{EnableControlPlaneNodes: ptr.To(true)}),
		worker("worker-1"),
		worker("master-1", controlPlaneLabeled, noExecute),
	)

	r.step() // start
	r.step() // inspect
	r.step() // probe

	taint := corev1.Taint{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoExecute}
	for _, job := range r.jobs() {
		node := job.Spec.Template.Spec.NodeName
		tolerated := slices.ContainsFunc(job.Spec.Template.Spec.Tolerations, func(toleration corev1.Toleration) bool {
			return toleration.ToleratesTaint(logr.Discard(), &taint, false)
		})
		switch {
		case node == "master-1" && !tolerated:
			t.Errorf("the probe on master-1 tolerates %+v, and not its NoExecute taint",
				job.Spec.Template.Spec.Tolerations)
		case node == "worker-1" && tolerated:
			t.Errorf("the probe on worker-1, which is no control-plane node, tolerates the control-plane taint: %+v",
				job.Spec.Template.Spec.Tolerations)
		}
	}
}

// Regression: 2026-12-16-out-of-service-is-not-a-passing-condition. The
// out-of-service taint shares the node.kubernetes.io/ prefix with the
// condition taints, but an administrator or a fence remediation sets it and it
// does not clear by itself, so "run discovery again once it has cleared" is
// advice that never comes true.
func TestDiscoverDeclinesAnOutOfServiceWorkerWithoutWaitingForIt(t *testing.T) {
	r := newRunner(t,
		discoverRun(nil),
		worker("worker-1"),
		worker("worker-2", func(node *corev1.Node) {
			node.Spec.Taints = []corev1.Taint{{
				Key: simplyblockv1alpha2.TaintOutOfService, Value: "nodeshutdown", Effect: corev1.TaintEffectNoExecute,
			}}
		}),
	)
	recorder := events.NewFakeRecorder(64)
	r.reconciler.Recorder = recorder

	r.step()
	_, ops := r.step()

	if !slices.Equal(ops.Status.Workers, []string{"worker-1"}) {
		t.Errorf("the run settled on %v, want worker-1 alone", ops.Status.Workers)
	}
	declined := declineFor(recorder, "worker-2")
	if !strings.Contains(declined, simplyblockv1alpha2.TaintOutOfService) {
		t.Errorf("the decline does not name the taint: %q", declined)
	}
	if strings.Contains(declined, "once it has cleared") || strings.Contains(declined, "spec.discover.tolerations") {
		t.Errorf("the decline gives advice that does not apply to an out-of-service node: %q", declined)
	}
	if !strings.Contains(declined, "removed") {
		t.Errorf("the decline does not say the taint has to be removed: %q", declined)
	}
}

// A control-plane node the run inspected and the plan then left out, here for
// having no device, is no node of the draft, so the draft does not tolerate its
// taint.
func TestTheDraftAddsNoControlPlaneTolerationForANodeThePlanLeftOut(t *testing.T) {
	r := newRunner(t,
		discoverRun(&simplyblockv1alpha2.DiscoverSpec{EnableControlPlaneNodes: ptr.To(true)}),
		worker("worker-1"),
		worker("worker-2"),
		worker("master-1", controlPlaneLabeled, tainted),
	)

	r.step() // start
	_, ops := r.step()
	if !slices.Equal(ops.Status.Workers, []string{"master-1", "worker-1", "worker-2"}) {
		t.Fatalf("the run settled on %v", ops.Status.Workers)
	}
	r.step() // probing: creates the Jobs
	for node, addresses := range map[string][]string{
		"worker-1": {"0000:5e:00.0", "0000:5f:00.0", "0000:af:00.0", "0000:b0:00.0"},
		"worker-2": {"0000:5e:00.0", "0000:5f:00.0", "0000:af:00.0", "0000:b0:00.0"},
		"master-1": nil,
	} {
		if err := r.client.Create(context.Background(), reportConfigMap(t, node, addresses...)); err != nil {
			t.Fatalf("write a report: %v", err)
		}
	}
	r.step() // probing: sees the reports
	_, ops = r.step()
	if ops.Status.Phase != simplyblockv1alpha2.OperatorOpsPhaseSucceeded {
		t.Fatalf("the run is %q: %s", ops.Status.Phase, ops.Status.Message)
	}

	configs := r.configs()
	if len(configs) != 1 || configs[0].Spec.Cluster == nil {
		t.Fatalf("wrote %d documents, or one with no cluster", len(configs))
	}
	for _, set := range configs[0].Spec.NodeSets {
		for _, group := range set.Groups {
			if slices.Contains(group.Workers, "master-1") {
				t.Fatalf("master-1, which has no device, is in node set %s", set.Name)
			}
		}
	}
	if tolerations := configs[0].Spec.Cluster.Tolerations; len(tolerations) != 0 {
		t.Errorf("the draft tolerates %+v for a control-plane node it does not include", tolerations)
	}
}

// runToDraft drives a run from its start to its draft, with every worker named
// reporting four blank NVMe disks, and returns the draft.
func runToDraft(t *testing.T, r *runner, workers ...string) simplyblockv1alpha2.ClusterDeploymentConfig {
	t.Helper()

	r.step() // start
	_, ops := r.step()
	if !slices.Equal(ops.Status.Workers, workers) {
		t.Fatalf("the run settled on %v, want %v", ops.Status.Workers, workers)
	}
	r.step() // probing: creates the Jobs
	for _, node := range workers {
		cm := reportConfigMap(t, node, "0000:5e:00.0", "0000:5f:00.0", "0000:af:00.0", "0000:b0:00.0")
		if err := r.client.Create(context.Background(), cm); err != nil {
			t.Fatalf("write a report: %v", err)
		}
	}
	r.step() // probing: sees the reports
	_, ops = r.step()
	if ops.Status.Phase != simplyblockv1alpha2.OperatorOpsPhaseSucceeded {
		t.Fatalf("the run is %q: %s", ops.Status.Phase, ops.Status.Message)
	}

	configs := r.configs()
	if len(configs) != 1 {
		t.Fatalf("wrote %d documents", len(configs))
	}
	return configs[0]
}
