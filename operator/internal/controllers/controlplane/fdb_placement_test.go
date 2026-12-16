// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the database's placement: whether a log or storage pod may share a
// worker with another of its class.
//
// Regression: the 2026-11-18 EKS run of the host-maintenance windows. The
// anti-affinity was preferred, so pods evicted by the first drains came back on
// a worker that already held their class (EBS kept them in the AZ). The third
// drain then evicted every log, storage and coordinator process that remained
// at once: one FoundationDB zone held all of them, and double redundancy could
// not recover for two minutes.

package controlplane

import (
	"context"
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// worker is a Node the database may be placed on.
func worker(name string, labels map[string]string, taints ...corev1.Taint) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{Taints: taints},
	}
}

// workers is n plain Nodes.
func workers(n int) []client.Object {
	out := make([]client.Object, 0, n)
	for i := range n {
		out = append(out, worker("worker-"+string(rune('a'+i)), nil))
	}
	return out
}

// fdbPod is a database pod of a class on a Node.
func fdbPod(name, class, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: testNamespace,
			Labels: map[string]string{
				fdbClusterNameLabel:  ComponentFDBCluster,
				fdbProcessClassLabel: class,
			},
		},
		Spec: corev1.PodSpec{NodeName: node},
	}
}

// antiAffinity is the class template's pod anti-affinity as written.
func antiAffinity(t *testing.T, cluster *unstructured.Unstructured, class string) map[string]any {
	t.Helper()
	got, found, err := unstructured.NestedMap(cluster.Object,
		"spec", "processes", class, "podTemplate", "spec", "affinity", "podAntiAffinity")
	if err != nil || !found {
		t.Fatalf("process class %s has no pod anti-affinity (found %v, err %v)", class, found, err)
	}
	return got
}

func isRequired(t *testing.T, cluster *unstructured.Unstructured, class string) bool {
	t.Helper()
	rule := antiAffinity(t, cluster, class)
	_, required := rule["requiredDuringSchedulingIgnoredDuringExecution"]
	_, preferred := rule["preferredDuringSchedulingIgnoredDuringExecution"]
	if required == preferred {
		t.Fatalf("process class %s carries required=%v preferred=%v, want exactly one", class, required, preferred)
	}
	return required
}

func decide(t *testing.T, cp *simplyblockv1alpha2.ControlPlane, objects ...client.Object) fdbSpread {
	t.Helper()
	spread, err := decideFDBSpread(context.Background(), newClient(t, objects...), cp,
		coordinatorCount(foundationDBSpecOf(cp)))
	if err != nil {
		t.Fatalf("decideFDBSpread: %v", err)
	}
	return spread
}

// With a spare worker beyond the processes, no two of a class share one: the
// rule is required, keyed on the class within this cluster.
func TestEnoughWorkersKeepEveryLogAndStoragePodOnItsOwnWorker(t *testing.T) {
	cp := localControlPlane()
	spread := decide(t, cp, workers(4)...)
	if !spread.log || !spread.storage {
		t.Fatalf("spread = %+v, want both classes required on four workers for three processes", spread)
	}

	cluster := foundationDBCluster(cp, spread)
	for _, class := range []string{"log", "storage"} {
		if !isRequired(t, cluster, class) {
			t.Errorf("process class %s is not required to spread", class)
		}
		terms, _, _ := unstructured.NestedSlice(antiAffinity(t, cluster, class),
			"requiredDuringSchedulingIgnoredDuringExecution")
		if len(terms) != 1 {
			t.Fatalf("process class %s carries %d required terms, want 1", class, len(terms))
		}
		term := terms[0].(map[string]any)
		if term["topologyKey"] != "kubernetes.io/hostname" {
			t.Errorf("process class %s spreads over %v, want kubernetes.io/hostname", class, term["topologyKey"])
		}
		labels, _, _ := unstructured.NestedStringMap(term, "labelSelector", "matchLabels")
		if labels[fdbProcessClassLabel] != class || labels[fdbClusterNameLabel] != ComponentFDBCluster {
			t.Errorf("process class %s selects %v, want its class within %s", class, labels, ComponentFDBCluster)
		}
	}
}

// Five processes need five workers; on four the rule stays preferred, so the
// fifth pod is placed rather than left Pending.
func TestFewerWorkersThanProcessesFallBackToPreferred(t *testing.T) {
	cp := localControlPlane()
	cp.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{Replicas: ptr.To(int32(5))}

	spread := decide(t, cp, workers(4)...)
	if spread.log || spread.storage {
		t.Fatalf("spread = %+v, want preferred for five processes on four workers", spread)
	}
	cluster := foundationDBCluster(cp, spread)
	for _, class := range []string{"log", "storage"} {
		if isRequired(t, cluster, class) {
			t.Errorf("process class %s is required on too few workers", class)
		}
	}
}

// A log pod whose template changes is replaced, not recreated: the FoundationDB
// operator's default podUpdateStrategy (ReplaceTransactionSystem) creates the
// new process group first and removes the old one after. With a worker per log
// process and nothing spare, a required rule leaves every new log pod Pending
// beside the old ones, and the old ones are removed one at a time, each after
// five minutes of missing processes and with the redundancy one log short. So
// log needs one worker more than it has processes; storage pods are recreated
// in place and need only one each.
//
// Regression: review of #1033 (3-worker cluster, replicas 3).
func TestLogNeedsASpareWorkerAndStorageDoesNot(t *testing.T) {
	cp := localControlPlane()
	spread := decide(t, cp, workers(3)...)
	if spread.log {
		t.Error("log was made required with no worker to place a replacement on")
	}
	if !spread.storage {
		t.Error("storage was not made required on a worker per process")
	}
}

// The preferred rule is the one every cluster carries today, to the byte, so a
// cluster that stays preferred sees no change to its pod template and the
// FoundationDB operator replaces none of its pods.
func TestThePreferredRuleIsTheOneExistingClustersCarry(t *testing.T) {
	want := map[string]any{
		"preferredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
			"weight": int64(100),
			"podAffinityTerm": map[string]any{
				"labelSelector": map[string]any{
					"matchLabels": map[string]any{"foundationdb.org/fdb-process-class": "log"},
				},
				"topologyKey": "kubernetes.io/hostname",
			},
		}},
	}
	got := antiAffinity(t, foundationDBCluster(localControlPlane(), fdbSpread{}), "log")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("preferred rule = %v, want %v", got, want)
	}
}

// Only workers the database may be placed on count: the FoundationDB node
// selector, and taints the database does not tolerate. A cordoned or NotReady
// worker still counts, because those conditions pass, and the choice must not
// flip the pod template (a rollout of every pod) in the middle of a drain.
func TestOnlyWorkersTheDatabaseMayUseAreCounted(t *testing.T) {
	selector := map[string]string{"storage.simplyblock.io/foundationdb": "true"}
	cp := localControlPlane()
	cp.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{NodeSelector: selector}

	dedicated := corev1.Taint{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}
	cordoned := corev1.Taint{Key: "node.kubernetes.io/unschedulable", Effect: corev1.TaintEffectNoSchedule}
	notReady := corev1.Taint{Key: "node.kubernetes.io/not-ready", Effect: corev1.TaintEffectNoExecute}

	base := []client.Object{
		worker("a", selector),
		worker("b", selector, cordoned),
		worker("unlabelled", nil),
		worker("tainted", selector, dedicated),
	}
	if spread := decide(t, cp, base...); spread.storage {
		t.Fatalf("spread = %+v: an unlabelled and an untolerated worker were counted", spread)
	}

	if spread := decide(t, cp, slices.Concat(base, []client.Object{worker("c", selector, notReady)})...); !spread.storage {
		t.Errorf("spread = %+v: a NotReady or cordoned worker was not counted", spread)
	}

	cp.Spec.Source.Local.FoundationDB.Tolerations = []corev1.Toleration{{
		Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "gpu", Effect: corev1.TaintEffectNoSchedule,
	}}
	if spread := decide(t, cp, base...); !spread.storage {
		t.Errorf("spread = %+v: a worker whose taint the database tolerates was not counted", spread)
	}
}

// Once a class is required it stays required: a worker deleted while its
// replacement registers (an EKS node update) drops the count for a moment, and
// flipping back would roll every pod of the class.
func TestARequiredClassStaysRequiredWhenAWorkerGoes(t *testing.T) {
	cp := localControlPlane()
	live := foundationDBCluster(cp, fdbSpread{log: true, storage: true})
	live.SetNamespace(testNamespace)

	spread := decide(t, cp, append(workers(2), live)...)
	if !spread.log || !spread.storage {
		t.Errorf("spread = %+v, want both classes kept required with a worker gone", spread)
	}
}

// A class whose pods already share a worker is not made required: the
// FoundationDB operator recreates a storage pod in place, its volume binds it to
// that worker, and the rule would leave it Pending. The other class, spread
// already, is made required.
func TestAClassAlreadySharingAWorkerStaysPreferred(t *testing.T) {
	cp := localControlPlane()
	objects := append(workers(4),
		fdbPod("storage-1", "storage", "worker-a"),
		fdbPod("storage-2", "storage", "worker-a"),
		fdbPod("storage-3", "storage", "worker-b"),
		fdbPod("log-1", "log", "worker-a"),
		fdbPod("log-2", "log", "worker-b"),
		fdbPod("log-3", "log", "worker-c"),
	)
	spread := decide(t, cp, objects...)
	if spread.storage {
		t.Error("storage was made required while two of its pods share worker-a")
	}
	if !spread.log {
		t.Error("log was not made required though its pods are spread")
	}
}

// A pending pod and a pod of another cluster are not stacking.
func TestOnlyPlacedPodsOfThisClusterAreStacking(t *testing.T) {
	cp := localControlPlane()
	other := fdbPod("other-log", "log", "worker-a")
	other.Labels[fdbClusterNameLabel] = "someone-else"
	objects := append(workers(4),
		fdbPod("log-1", "log", "worker-a"),
		fdbPod("log-2", "log", ""),
		fdbPod("log-3", "log", ""),
		other,
	)
	if spread := decide(t, cp, objects...); !spread.log {
		t.Errorf("spread = %+v: an unplaced pod or another cluster's pod counted as stacking", spread)
	}
}

// Misconfigured process groups are replaced one at a time. The FoundationDB
// operator's limit is unlimited by default, so a log template change marks
// every log group at once; with one spare worker only the first new pod can be
// placed, and the others wait out five minutes of missing processes before any
// old log is excluded. One at a time, each new log pod lands on the worker the
// previous replacement freed.
//
// Regression: review of #1033.
func TestMisconfiguredProcessGroupsAreReplacedOneAtATime(t *testing.T) {
	cluster := foundationDBCluster(localControlPlane(), fdbSpread{})
	got, found, err := unstructured.NestedInt64(cluster.Object,
		"spec", "automationOptions", "maxConcurrentReplacements")
	if err != nil || !found || got != 1 {
		t.Errorf("automationOptions.maxConcurrentReplacements = %d (found %v, err %v), want 1", got, found, err)
	}
	// The automatic replacement of failed process groups is a separate limit,
	// and stays enabled.
	if enabled, _, _ := unstructured.NestedBool(cluster.Object,
		"spec", "automationOptions", "replacements", "enabled"); !enabled {
		t.Error("automatic replacements are no longer enabled")
	}
}

// A process group whose process has been missing for five minutes is replaced.
// The FoundationDB operator waits two hours by default, and on a node-bound
// StorageClass a process whose worker is gone never returns, so the database
// ran without it for those two hours. Five minutes outlasts a reboot and
// matches the time Kubernetes gives an unreachable node before it evicts. A
// drain under a HostMaintenance window is unaffected for storage processes,
// which the FoundationDB operator never replaces inside the maintenance zone.
func TestFailedProcessGroupsAreReplacedAfterFiveMinutes(t *testing.T) {
	cluster := foundationDBCluster(localControlPlane(), fdbSpread{})
	got, found, err := unstructured.NestedInt64(cluster.Object,
		"spec", "automationOptions", "replacements", "failureDetectionTimeSeconds")
	if err != nil || !found || got != 300 {
		t.Errorf("automationOptions.replacements.failureDetectionTimeSeconds = %d (found %v, err %v), want 300",
			got, found, err)
	}
}
