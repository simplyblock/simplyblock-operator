// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/link"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const restartedPodUID = "mds-uid-2"

// readyPodHosted is a Ready export assembled by the pod instance testMDSPodUID.
func readyPodHosted() *simplyblockv1alpha2.NFSExport {
	return testExport(func(e *simplyblockv1alpha2.NFSExport) {
		bound(simplyblockv1alpha2.NFSExportPhaseReady)(e)
		e.Status.ObservedGeneration = e.Generation
	})
}

func runningMDSPod(uid, ip string) *corev1.Pod {
	p := mdsPod()
	p.UID = types.UID(uid)
	p.Status.PodIP = ip
	return p
}

func newResyncReconciler(
	t *testing.T, asm *fakeAssembler, objects ...client.Object,
) (*NFSExportReconciler, client.Client, *reasonRecorder) {
	t.Helper()
	r, cl := newExportReconciler(t, asm, objects...)
	recorder := &reasonRecorder{}
	r.Recorder = recorder
	return r, cl, recorder
}

// A restarted pod has a guest that lost every mount and exports entry. The
// mismatch between the pod that assembled the export and the pod running now
// is what says so, without asking the guest.
func TestAReadyExportIsReassembledAfterItsPodRestarted(t *testing.T) {
	asm := &fakeAssembler{}
	r, cl, events := newResyncReconciler(t, asm,
		readyPodHosted(), runningMDSPod(restartedPodUID, testMDSPodIP))

	reconcileExport(t, r)

	if want := link.MDSPeer(testMDSPod); len(asm.created) != 1 || asm.created[0] != want {
		t.Errorf("CreateExport reached %v, want [%s]", asm.created, want)
	}
	got := loadExport(t, cl)
	if got.Status.AssembledBy != restartedPodUID {
		t.Errorf("assembledBy = %q, want the running pod %q", got.Status.AssembledBy, restartedPodUID)
	}
	if got.Status.Phase != simplyblockv1alpha2.NFSExportPhaseReady {
		t.Errorf("phase = %q, want Ready: a resync is not a new assembly", got.Status.Phase)
	}
	if !slices.Contains(events.reasons, "MDSResynced") {
		t.Errorf("events = %v, want MDSResynced", events.reasons)
	}
}

// The pod IP changes with a restart. The EndpointSlice is repointed before the
// export is assembled again, so a client retrying reaches the new guest.
func TestAResyncRepointsTheEndpointSliceAtTheNewPodIP(t *testing.T) {
	const newIP = "10.244.7.4"
	asm := &fakeAssembler{}
	r, cl, events := newResyncReconciler(t, asm,
		readyPodHosted(), runningMDSPod(restartedPodUID, newIP))

	reconcileExport(t, r)

	var eps discoveryv1.EndpointSlice
	key := mdsSliceKeyFor(testMDSPod)
	if err := cl.Get(context.Background(), key, &eps); err != nil {
		t.Fatalf("reading the EndpointSlice: %v", err)
	}
	if len(eps.Endpoints) != 1 || eps.Endpoints[0].Addresses[0] != newIP {
		t.Errorf("EndpointSlice endpoints = %+v, want the new pod IP %s", eps.Endpoints, newIP)
	}
	if got := loadExport(t, cl); got.Status.MDSNodeIP != newIP {
		t.Errorf("mdsNodeIP = %q, want %q", got.Status.MDSNodeIP, newIP)
	}
	if !slices.Contains(events.reasons, "MDSAddressChanged") {
		t.Errorf("events = %v, want MDSAddressChanged", events.reasons)
	}
}

// The pod that assembled it is still running: a health check, and nothing else.
func TestAReadyExportOnItsAssemblingPodIsOnlyChecked(t *testing.T) {
	asm := &fakeAssembler{}
	r, _, _ := newResyncReconciler(t, asm,
		readyPodHosted(), runningMDSPod(testMDSPodUID, testMDSPodIP))

	reconcileExport(t, r)

	if len(asm.created) != 0 || len(asm.checked) != 1 {
		t.Errorf("created %v, checked %v, want only a check", asm.created, asm.checked)
	}
}

// A restarted pod that has not linked yet is waited for, and the export is not
// marked resynced before it was.
func TestAResyncWaitsForTheRestartedPodsSession(t *testing.T) {
	asm := &fakeAssembler{noSessions: true}
	r, cl, _ := newResyncReconciler(t, asm,
		readyPodHosted(), runningMDSPod(restartedPodUID, testMDSPodIP))

	res := reconcileExport(t, r)

	if res.RequeueAfter != nfsExportNoSessionRequeue {
		t.Errorf("requeue = %v, want %v", res.RequeueAfter, nfsExportNoSessionRequeue)
	}
	if got := loadExport(t, cl); got.Status.AssembledBy != testMDSPodUID {
		t.Errorf("assembledBy = %q, want it unchanged until the export is reassembled", got.Status.AssembledBy)
	}
}

// A guest that crashed comes back in the same pod: kubelet restarts the
// runner container and the pod keeps its UID. That guest booted cold all the
// same, with no mounts and no exports, and the runner container's new ID is
// what says so.
func TestAReadyExportIsReassembledAfterItsGuestRestartedInPlace(t *testing.T) {
	asm := &fakeAssembler{}
	export := readyPodHosted()
	export.Status.AssembledBy = testMDSPodUID + "/containerd://first"
	pod := runningMDSPod(testMDSPodUID, testMDSPodIP)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "mds-runner", ContainerID: "containerd://second", RestartCount: 1},
	}
	r, cl, _ := newResyncReconciler(t, asm, export, pod)

	reconcileExport(t, r)

	if len(asm.created) != 1 {
		t.Fatalf("CreateExport calls = %v, want one: the guest restarted inside the same pod", asm.created)
	}
	if got := loadExport(t, cl).Status.AssembledBy; got != testMDSPodUID+"/containerd://second" {
		t.Errorf("assembledBy = %q, want the pod and its running container", got)
	}
}

// The first assembly records the pod instance that did it, which is what a
// later restart is detected against.
func TestAssemblyRecordsTheAssemblingPod(t *testing.T) {
	asm := &fakeAssembler{}
	export := testExport(func(e *simplyblockv1alpha2.NFSExport) {
		bound(simplyblockv1alpha2.NFSExportPhaseAssembling)(e)
		e.Status.AssembledBy = ""
	})
	r, cl, _ := newResyncReconciler(t, asm, export, runningMDSPod(restartedPodUID, testMDSPodIP))

	reconcileExport(t, r)

	if got := loadExport(t, cl); got.Status.AssembledBy != restartedPodUID {
		t.Errorf("assembledBy = %q, want %q", got.Status.AssembledBy, restartedPodUID)
	}
}

// A change to a metadata server pod wakes the exports bound to it, and no
// others.
func TestAnMDSPodEventEnqueuesTheExportsBoundToIt(t *testing.T) {
	bound := readyPodHosted()
	other := testExport(func(e *simplyblockv1alpha2.NFSExport) {
		e.Name = "nfsexp-other"
		e.Status.MDSPodName = "simplyblock-pnfs-mds-7c3e9a10-0"
	})
	unbound := testExport(func(e *simplyblockv1alpha2.NFSExport) {
		e.Name = "nfsexp-unbound"
	})
	r, _, _ := newResyncReconciler(t, &fakeAssembler{}, bound, other, unbound)

	requests := r.exportsBoundToPod(context.Background(), mdsPod())

	if len(requests) != 1 || requests[0].Name != testExportName || requests[0].Namespace != testExportNS {
		t.Errorf("requests = %v, want only %s/%s", requests, testExportNS, testExportName)
	}
	if got := r.exportsBoundToPod(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"},
	}); len(got) != 0 {
		t.Errorf("an unrelated pod enqueued %v", got)
	}
}

// Regression: 2026-10-10-nfsexport-stale-mds-address (pnfs-1791627120). An
// export bound while its metadata server was being replaced recorded the old
// pod's address, and was then assembled by the replacement. Its instance
// matched, so nothing compared the address, and every client mount went to
// the dead pod. The address follows the running pod on every Ready reconcile.
func TestAnExportAssembledByTheRunningPodFollowsItsAddress(t *testing.T) {
	const newIP = "10.244.7.4"
	asm := &fakeAssembler{}
	r, cl, events := newResyncReconciler(t, asm,
		readyPodHosted(), runningMDSPod(testMDSPodUID, newIP))

	reconcileExport(t, r)

	if got := loadExport(t, cl); got.Status.MDSNodeIP != newIP {
		t.Errorf("mdsNodeIP = %q, want the running pod's %q", got.Status.MDSNodeIP, newIP)
	}
	var eps discoveryv1.EndpointSlice
	key := mdsSliceKeyFor(testMDSPod)
	if err := cl.Get(context.Background(), key, &eps); err != nil {
		t.Errorf("reading the EndpointSlice: %v", err)
	} else if len(eps.Endpoints) != 1 || eps.Endpoints[0].Addresses[0] != newIP {
		t.Errorf("EndpointSlice endpoints = %+v, want the running pod's IP %s", eps.Endpoints, newIP)
	}
	if !slices.Contains(events.reasons, "MDSAddressChanged") {
		t.Errorf("events = %v, want MDSAddressChanged", events.reasons)
	}
	if len(asm.created) != 0 {
		t.Errorf("CreateExport reached %v, want no reassembly: the running pod assembled it", asm.created)
	}
}

// servingBefore is a Ready export whose MDSReady was True before its pod
// restarted.
func servingBefore() *simplyblockv1alpha2.NFSExport {
	e := readyPodHosted()
	e.Status.Conditions = []metav1.Condition{{
		Type:   simplyblockv1alpha2.NFSExportConditionMDSReady,
		Status: metav1.ConditionTrue,
		Reason: simplyblockv1alpha2.NFSExportReasonServing,
	}}
	return e
}

func assertMDSReady(t *testing.T, cl client.Client, status metav1.ConditionStatus, reason string) {
	t.Helper()
	got := meta.FindStatusCondition(loadExport(t, cl).Status.Conditions,
		simplyblockv1alpha2.NFSExportConditionMDSReady)
	if got == nil || got.Status != status || got.Reason != reason {
		t.Errorf("MDSReady = %+v, want %s/%s", got, status, reason)
	}
}

// Regression: a restarted guest that cannot attach the export's volume left
// MDSReady True from before the restart, so the export looked served.
func TestAnExportWhoseReassemblyFailsIsNotReportedServed(t *testing.T) {
	asm := &fakeAssembler{createErr: errors.New("connecting the volume: no path")}
	r, cl, _ := newResyncReconciler(t, asm,
		servingBefore(), runningMDSPod(restartedPodUID, testMDSPodIP))

	_, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: client.ObjectKey{Name: testExportName, Namespace: testExportNS},
	})

	if err == nil {
		t.Error("Reconcile returned nil, want the reassembly error so it is retried")
	}
	assertMDSReady(t, cl, metav1.ConditionFalse, simplyblockv1alpha2.NFSExportReasonHealthCheckFailed)
}

// Regression: while the restarted guest has not linked yet, nothing serves
// the export.
func TestAnExportWaitingForItsRestartedPodIsNotReportedServed(t *testing.T) {
	asm := &fakeAssembler{noSessions: true}
	r, cl, _ := newResyncReconciler(t, asm,
		servingBefore(), runningMDSPod(restartedPodUID, testMDSPodIP))

	reconcileExport(t, r)

	assertMDSReady(t, cl, metav1.ConditionFalse, simplyblockv1alpha2.NFSExportReasonMDSUnreachable)
}

// Regression: with its pod gone, nothing serves the export.
func TestAnExportWhosePodIsGoneIsNotReportedServed(t *testing.T) {
	r, cl, _ := newResyncReconciler(t, &fakeAssembler{}, servingBefore())

	reconcileExport(t, r)

	assertMDSReady(t, cl, metav1.ConditionFalse, simplyblockv1alpha2.NFSExportReasonMDSUnreachable)
}
