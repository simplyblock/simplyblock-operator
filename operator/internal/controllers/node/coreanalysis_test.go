// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package node

// The latest end of a node's SPDK, as the control plane classified it, on the
// StorageNode; and for a crash, a Job on the node's worker that reads the core
// with gdb from the image that crashed (design-spdk-termination-capture.md §9).

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

const crashImage = "quay.io/simplyblock-io/spdk@sha256:0123456789abcdef"

func aSegfault() *subscriptions.SpdkTermination {
	return &subscriptions.SpdkTermination{
		ID: "spdk_8080-20261209T110000Z", EndedAt: "2026-12-09T11:00:00+00:00",
		Category: "seg_fault", Cause: "sigsegv", KillReason: "pre_start", ExitCode: 139,
		ImageID: crashImage, Core: "/host/var/crash/core.reactor_1.0.b.4711.1765278000.zst",
	}
}

// crashedNode is a steady node whose control plane reports end as its
// latest, synced once.
func crashedNode(t *testing.T, end *subscriptions.SpdkTermination) (*StorageNodeReconciler, client.Client, *scriptedControlPlane) {
	t.Helper()
	api := aControlPlane()
	reading := api.nodes[opsNodeID]
	reading.LastSpdkTermination = end
	reading.SpdkImage = "quay.io/simplyblock-io/spdk:main-latest"
	api.nodes[opsNodeID] = reading
	r, apiClient := aSteadyNode(t, api)
	settle(t, r)
	phaseEvents(r)
	return r, apiClient, api
}

func analysisJobs(t *testing.T, c client.Client) []batchv1.Job {
	t.Helper()
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs, client.InNamespace(opsNamespace),
		client.MatchingLabels{"app.kubernetes.io/component": coreAnalysisComponent}); err != nil {
		t.Fatal(err)
	}
	return jobs.Items
}

// finish makes the Job's pod end with message, as gdb's summary or its error.
func finish(t *testing.T, c client.Client, job *batchv1.Job, succeeded bool, message string) {
	t.Helper()
	ctx := context.Background()
	if succeeded {
		job.Status.Succeeded = 1
	} else {
		job.Status.Failed = 1
	}
	if err := c.Status().Update(ctx, job); err != nil {
		if err := c.Update(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Namespace: job.Namespace,
			Labels: map[string]string{"job-name": job.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  coreAnalysisContainer,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
		}}},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

const gdbSummary = `Program terminated with signal SIGSEGV, Segmentation fault.
#0  0x00007f1 in raid_bdev_submit_rw_request (raid_io=0x0) at raid.c:812
#1  0x00007f2 in distrib_io_split (io=0x55) at alg_io_split.cpp:1203
#2  0x00007f3 in spdk_thread_poll (thread=0x56) at thread.c:1040
`

func TestTheLatestEndOfSPDKIsOnTheNode(t *testing.T) {
	_, c, _ := crashedNode(t, aSegfault())

	end := nodeRead(t, c).Status.LastTermination
	if end == nil {
		t.Fatal("no lastTermination on the node")
	}
	if end.ID != "spdk_8080-20261209T110000Z" || end.Category != "seg_fault" || end.Cause != "sigsegv" ||
		end.ExitCode == nil || *end.ExitCode != 139 || end.ImageDigest != crashImage || end.KillReason != "pre_start" {
		t.Errorf("lastTermination = %+v", end)
	}
}

func TestACrashIsAnalysedOnItsWorkerFromTheImageThatCrashed(t *testing.T) {
	_, c, _ := crashedNode(t, aSegfault())

	jobs := analysisJobs(t, c)
	if len(jobs) != 1 {
		t.Fatalf("%d analysis Jobs, want 1", len(jobs))
	}
	spec := jobs[0].Spec.Template.Spec
	container := spec.Containers[0]
	if container.Image != crashImage {
		t.Errorf("image %q, want the digest the process ran, %q", container.Image, crashImage)
	}
	if spec.NodeName != opsWorker {
		t.Errorf("runs on %q, want the node's worker %q", spec.NodeName, opsWorker)
	}
	var core *corev1.Volume
	for i := range spec.Volumes {
		if spec.Volumes[i].Name == "core" {
			core = &spec.Volumes[i]
		}
	}
	if core == nil || core.HostPath == nil || core.HostPath.Path != "/var/crash" {
		t.Fatalf("core volume = %+v, want the worker's /var/crash", core)
	}
	for _, m := range container.VolumeMounts {
		if m.Name == "core" && !m.ReadOnly {
			t.Error("the core is mounted writable")
		}
	}
	if sc := container.SecurityContext; sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != 0 ||
		(sc.Privileged != nil && *sc.Privileged) {
		t.Errorf("security context %+v, want root and not privileged", sc)
	}
	if b := jobs[0].Spec.BackoffLimit; b == nil || *b != 0 {
		t.Errorf("backoffLimit %v, want 0: the core does not change", b)
	}
	if owners := jobs[0].OwnerReferences; len(owners) != 1 || owners[0].Kind != "StorageNode" {
		t.Errorf("owners %+v, want the StorageNode", owners)
	}

	analysis := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if analysis == nil || analysis.State != simplyblockv1alpha2.CoreAnalysisPending || analysis.Job != jobs[0].Name ||
		analysis.Output != "/var/simplyblock/spdk-terminations/spdk_8080-20261209T110000Z/core-analysis.txt" {
		t.Errorf("coreAnalysis = %+v, want Pending on the Job with its output path", analysis)
	}
}

func TestAnAnalysisThatReadTheStackSaysWhereItCrashedOnce(t *testing.T) {
	r, c, _ := crashedNode(t, aSegfault())
	job := analysisJobs(t, c)[0]
	finish(t, c, &job, true, gdbSummary)

	settle(t, r)

	analysis := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if analysis.State != simplyblockv1alpha2.CoreAnalysisAnalyzed || analysis.Signal != "SIGSEGV" || len(analysis.Frames) != 3 {
		t.Fatalf("coreAnalysis = %+v, want Analyzed with SIGSEGV and 3 frames", analysis)
	}
	if !strings.Contains(analysis.Frames[0], "raid_bdev_submit_rw_request") {
		t.Errorf("frame 0 = %q", analysis.Frames[0])
	}
	expectEvent(t, oneEvent(t, r), "Normal "+SpdkCoreAnalyzed, "SIGSEGV", "raid_bdev_submit_rw_request", opsWorker)

	settle(t, r)
	if got := phaseEvents(r); len(got) != 0 {
		t.Errorf("events %q on a pass that changed nothing", got)
	}
	if n := len(analysisJobs(t, c)); n != 1 {
		t.Errorf("%d Jobs after the analysis ended, want the one", n)
	}
}

func TestAnAnalysisThatFailedSaysWhy(t *testing.T) {
	r, c, _ := crashedNode(t, aSegfault())
	job := analysisJobs(t, c)[0]
	finish(t, c, &job, false, "the image has no zstd, so it cannot read the compressed core core.reactor_1.zst")

	settle(t, r)

	analysis := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if analysis.State != simplyblockv1alpha2.CoreAnalysisFailed || !strings.Contains(analysis.Message, "no zstd") {
		t.Fatalf("coreAnalysis = %+v, want Failed naming the missing zstd", analysis)
	}
	expectEvent(t, oneEvent(t, r), "Warning "+SpdkCoreAnalysisFailed, "no zstd")
}

func TestAJobGoneBeforeItFinishedIsAFailedAnalysis(t *testing.T) {
	r, c, _ := crashedNode(t, aSegfault())
	job := analysisJobs(t, c)[0]
	if err := c.Delete(context.Background(), &job); err != nil {
		t.Fatal(err)
	}

	settle(t, r)

	if a := nodeRead(t, c).Status.LastTermination.CoreAnalysis; a.State != simplyblockv1alpha2.CoreAnalysisFailed {
		t.Errorf("coreAnalysis = %+v, want Failed", a)
	}
}

func TestOnlyACrashGetsAnAnalysis(t *testing.T) {
	for name, end := range map[string]*subscriptions.SpdkTermination{
		"a kill": {ID: "spdk_8080-1", Category: "killed_by_snodeapi", Cause: "rpc_hang", ExitCode: 137,
			ImageID: crashImage, Core: ""},
		"a JC abort the control plane placed": {ID: "spdk_8080-2", Category: "self_abort_jc", Cause: "jcerr",
			ExitCode: 134, ImageID: crashImage, Core: "/host/var/crash/core.1"},
		"a crash that left no core": {ID: "spdk_8080-3", Category: "seg_fault", Cause: "sigsegv",
			ExitCode: 139, ImageID: crashImage},
	} {
		t.Run(name, func(t *testing.T) {
			_, c, _ := crashedNode(t, end)
			if jobs := analysisJobs(t, c); len(jobs) != 0 {
				t.Errorf("%d analysis Jobs, want none", len(jobs))
			}
		})
	}
}

func TestAnAbortTheControlPlaneCouldNotPlaceIsAnalysed(t *testing.T) {
	end := aSegfault()
	end.Category, end.Cause, end.ExitCode = "self_abort", "other", 134
	_, c, _ := crashedNode(t, end)
	if jobs := analysisJobs(t, c); len(jobs) != 1 {
		t.Errorf("%d analysis Jobs, want 1", len(jobs))
	}
}

func TestWithoutADigestTheNodesImageIsUsedAndTheAnalysisSaysSo(t *testing.T) {
	end := aSegfault()
	end.ImageID = "sha256:0123456789abcdef"
	_, c, _ := crashedNode(t, end)

	if image := analysisJobs(t, c)[0].Spec.Template.Spec.Containers[0].Image; image != "quay.io/simplyblock-io/spdk:main-latest" {
		t.Errorf("image %q, want the node's current one", image)
	}
	if a := nodeRead(t, c).Status.LastTermination.CoreAnalysis; !strings.Contains(a.Message, "not a digest") {
		t.Errorf("message %q, want it to say the symbols may not match", a.Message)
	}
}

func TestANewEndStartsAFreshAnalysisAndTheSameEndKeepsItsOwn(t *testing.T) {
	status := &simplyblockv1alpha2.StorageNodeStatus{}
	setLastTermination(status, aSegfault())
	status.LastTermination.CoreAnalysis = &simplyblockv1alpha2.StorageNodeCoreAnalysis{State: simplyblockv1alpha2.CoreAnalysisAnalyzed}

	setLastTermination(status, aSegfault())
	if status.LastTermination.CoreAnalysis == nil {
		t.Fatal("the same end lost its analysis")
	}

	next := aSegfault()
	next.ID = "spdk_8080-20261209T120000Z"
	setLastTermination(status, next)
	if status.LastTermination.ID != next.ID || status.LastTermination.CoreAnalysis != nil {
		t.Errorf("lastTermination = %+v, want the new end without an analysis", status.LastTermination)
	}

	setLastTermination(status, nil)
	if status.LastTermination.ID != next.ID {
		t.Error("a reading without an end cleared the last one")
	}
}

func TestTheCoreIsFoundWhereTheAgentSawIt(t *testing.T) {
	for agent, want := range map[string]string{
		"/host/var/crash/core.4711":                      "/var/crash/core.4711",
		"/host/var/lib/systemd/coredump/core.bdts.0.zst": "/var/lib/systemd/coredump/core.bdts.0.zst",
		"/etc/simplyblock/core.reactor_1":                "/var/simplyblock/core.reactor_1",
	} {
		if got, ok := hostCorePath(agent); !ok || got != want {
			t.Errorf("hostCorePath(%q) = %q, %v; want %q", agent, got, ok, want)
		}
	}
	for _, agent := range []string{"/tmp/core.1", "/host/var/crash/../../etc/shadow", "/host/var/crash/"} {
		if got, ok := hostCorePath(agent); ok {
			t.Errorf("hostCorePath(%q) = %q, want refused", agent, got)
		}
	}
}

func TestGdbsSummaryIsReadIntoASignalAndFrames(t *testing.T) {
	signal, frames := parseCoreAnalysis(gdbSummary + strings.Repeat("#9  0x1 in deep () at x.c:1\n", 40))
	if signal != "SIGSEGV" || len(frames) != maxCoreFrames {
		t.Errorf("signal %q, %d frames; want SIGSEGV and %d", signal, len(frames), maxCoreFrames)
	}
}
