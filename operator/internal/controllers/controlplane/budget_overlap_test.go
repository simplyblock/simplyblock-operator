// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The eviction API against the budgets the operator raises on one worker, run
// on a real apiserver because the refusal under test is the apiserver's own.
//
// A pod two budgets select is not held by both. The eviction subresource
// answers it with a 500 that says "This pod has more than one
// PodDisruptionBudget," and `kubectl drain` gives up on a 500 where it retries
// a 429. On a converged worker,
// one running an SPDK storage node and the control plane, the storage node's
// maintenance window and this package's budgets both cover the FoundationDB and
// management API pods, so every eviction here has to come back a 429 and never a
// 500.
//
// The storage node's budget is written here by hand, from the selector
// node/workload.go gives it, because that package imports this one.
//
// Regression: 2026-11-28-fdb-pod-two-budgets (run 46110609823, vm204 left
// cordoned with its two FoundationDB pods on it).

package controlplane

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const convergedWorker = "vm204"

// overlapWorld is a namespace on the test apiserver with a FoundationDB log pod
// and a management API pod on the converged worker.
type overlapWorld struct {
	t      *testing.T
	c      client.Client
	ns     string
	fdb    *corev1.Pod
	webAPI *corev1.Pod
}

func newOverlapWorld(t *testing.T) *overlapWorld {
	t.Helper()
	c := apiServer(t)
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "budget-overlap-"}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatalf("creating the namespace: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), ns) })

	w := &overlapWorld{t: t, c: c, ns: ns.Name}
	w.fdb = w.pod(ComponentFDBCluster+"-log-93082", map[string]string{
		utils.LabelFDBClusterName: ComponentFDBCluster,
	})
	w.webAPI = w.pod(ComponentWebAPI+"-0", map[string]string{appLabel: ComponentWebAPI})
	return w
}

func (w *overlapWorld) pod(name string, labels map[string]string) *corev1.Pod {
	w.t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: w.ns, Labels: labels},
		Spec: corev1.PodSpec{
			NodeName:   convergedWorker,
			Containers: []corev1.Container{{Name: "main", Image: "registry.k8s.io/pause:3.10"}},
		},
	}
	if err := w.c.Create(context.Background(), pod); err != nil {
		w.t.Fatalf("creating pod %s: %v", name, err)
	}
	// The eviction API skips every budget for a pod that is still Pending, and
	// nothing here runs a kubelet to move it on.
	pod.Status.Phase = corev1.PodRunning
	if err := w.c.Status().Update(context.Background(), pod); err != nil {
		w.t.Fatalf("marking pod %s running: %v", name, err)
	}
	return pod
}

// budget creates a budget and writes the status the disruption controller would:
// seen at its generation, no disruption allowed. Nothing here runs that
// controller, and the eviction API waits on a budget it has not seen for a
// hundred seconds before answering.
func (w *overlapWorld) budget(budget *policyv1.PodDisruptionBudget) {
	w.t.Helper()
	ctx := context.Background()
	budget.Namespace = w.ns
	if err := w.c.Create(ctx, budget); err != nil {
		w.t.Fatalf("creating budget %s: %v", budget.Name, err)
	}
	budget.Status.ObservedGeneration = budget.Generation
	budget.Status.DisruptionsAllowed = 0
	if err := w.c.Status().Update(ctx, budget); err != nil {
		w.t.Fatalf("marking budget %s seen: %v", budget.Name, err)
	}
}

func (w *overlapWorld) delete(obj client.Object) {
	w.t.Helper()
	if err := w.c.Delete(context.Background(), obj); err != nil {
		w.t.Fatalf("deleting %s: %v", obj.GetName(), err)
	}
}

// label sets or, with an empty value, removes one label on a pod.
func (w *overlapWorld) label(pod *corev1.Pod, key, value string) {
	w.t.Helper()
	ctx := context.Background()
	if err := w.c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		w.t.Fatalf("reading pod %s: %v", pod.Name, err)
	}
	patch := client.MergeFrom(pod.DeepCopy())
	if value == "" {
		delete(pod.Labels, key)
	} else {
		pod.Labels[key] = value
	}
	if err := w.c.Patch(ctx, pod, patch); err != nil {
		w.t.Fatalf("labeling pod %s: %v", pod.Name, err)
	}
}

// storageNodeBudget is the budget a storage node's window raises over the pods
// it labels (node/workload.go, blockBudget).
func storageNodeBudget() *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "sb-maintenance-test"},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: &intstr.IntOrString{Type: intstr.Int, IntVal: 0},
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{utils.LabelMaintenanceWorker: convergedWorker},
			},
		},
	}
}

// evict asks the eviction API for a pod and returns its answer.
func (w *overlapWorld) evict(pod *corev1.Pod) error {
	return w.c.SubResource("eviction").Create(context.Background(), pod, &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
	})
}

// held asserts the eviction was refused the way a drain retries: a 429.
func (w *overlapWorld) held(pod *corev1.Pod, why string) {
	w.t.Helper()
	err := w.evict(pod)
	switch {
	case apierrors.IsTooManyRequests(err):
	case err == nil:
		w.t.Errorf("pod %s was evicted, want it held (%s)", pod.Name, why)
	case strings.Contains(err.Error(), "more than one PodDisruptionBudget"):
		w.t.Errorf("pod %s is selected by more than one budget, which a drain cannot get past "+
			"(%s): %v", pod.Name, why, err)
	default:
		w.t.Errorf("evicting pod %s: %v, want 429 (%s)", pod.Name, err, why)
	}
}

// On a converged worker both windows hold the FoundationDB pod, and the storage
// node's window holds the management API pod the always-on budget also covers.
// Each has to answer a drain with a 429.
func TestAConvergedWorkersPodsAreHeldByOneBudgetEach(t *testing.T) {
	w := newOverlapWorld(t)

	w.budget(webAPIDisruptionBudget(w.ns))
	fdbWindow := aWindowFor(convergedWorker)
	fdbWindow.Namespace = w.ns
	w.budget(windowBudget(fdbWindow))
	w.budget(storageNodeBudget())

	w.label(w.fdb, fdbMaintenanceLabel, convergedWorker)
	w.label(w.fdb, utils.LabelMaintenanceWorker, convergedWorker)
	w.label(w.webAPI, utils.LabelMaintenanceWorker, convergedWorker)

	w.held(w.fdb, "both windows hold it")
	w.held(w.webAPI, "the storage node's window holds it")
}

// The storage node's window releases first, by taking its label off and then its
// budget down: the FoundationDB pod is still the FoundationDB window's until
// that one releases too, and the management API pod is back under its own
// budget. Once both windows are gone, the FoundationDB pod is evictable.
func TestAPodOutlivesOneWindowsReleaseUnderTheOther(t *testing.T) {
	w := newOverlapWorld(t)

	fdbWindow := aWindowFor(convergedWorker)
	fdbWindow.Namespace = w.ns
	fdbBudget := windowBudget(fdbWindow)
	w.budget(webAPIDisruptionBudget(w.ns))
	w.budget(fdbBudget)
	nodeBudget := storageNodeBudget()
	w.budget(nodeBudget)
	w.label(w.fdb, fdbMaintenanceLabel, convergedWorker)
	w.label(w.fdb, utils.LabelMaintenanceWorker, convergedWorker)
	w.label(w.webAPI, utils.LabelMaintenanceWorker, convergedWorker)

	w.label(w.fdb, utils.LabelMaintenanceWorker, "")
	w.label(w.webAPI, utils.LabelMaintenanceWorker, "")
	w.delete(nodeBudget)

	w.held(w.fdb, "the FoundationDB window has not released")
	w.held(w.webAPI, "its own budget covers it again")

	w.delete(fdbBudget)
	w.label(w.fdb, fdbMaintenanceLabel, "")
	if err := w.evict(w.fdb); err != nil {
		t.Errorf("evicting the FoundationDB pod after both windows released: %v", err)
	}
}
