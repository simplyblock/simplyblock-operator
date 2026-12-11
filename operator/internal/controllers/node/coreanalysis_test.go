// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package node

// The latest end of a node's SPDK, as the control plane classified it, on the
// StorageNode; and for a crash, a Job on the node's worker that reads the core
// with gdb from the image that crashed (design-spdk-termination-capture.md §9).

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

const (
	crashImage = "quay.io/simplyblock-io/spdk@sha256:0123456789abcdef"
	// nodeImage is the node's current SPDK image, which is not a digest.
	nodeImage = "quay.io/simplyblock-io/spdk:main-latest"
	sigsegv   = "SIGSEGV"
)

func aSegfault() *subscriptions.SpdkTermination {
	return &subscriptions.SpdkTermination{
		ID: "spdk_8080-20261209T110000Z", EndedAt: "2026-12-09T11:00:00+00:00",
		Category: "seg_fault", Cause: "sigsegv", KillReason: "pre_start", ExitCode: 139,
		ImageID: crashImage, Core: "/host/var/crash/core.reactor_1.0.b.4711.1765278000.zst",
	}
}

// crashedNode is a steady node whose control plane reports end as its
// latest, synced once.
func crashedNode(t *testing.T, end *subscriptions.SpdkTermination) (*StorageNodeReconciler, client.Client) {
	t.Helper()
	api := aControlPlane()
	reading := api.nodes[opsNodeID]
	reading.LastSpdkTermination = end
	reading.SpdkImage = nodeImage
	api.nodes[opsNodeID] = reading
	r, apiClient := aSteadyNode(t, api)
	settle(t, r)
	phaseEvents(r)
	return r, apiClient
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
	_, c := crashedNode(t, aSegfault())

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
	_, c := crashedNode(t, aSegfault())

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
	r, c := crashedNode(t, aSegfault())
	job := analysisJobs(t, c)[0]
	finish(t, c, &job, true, gdbSummary)

	settle(t, r)

	analysis := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if analysis.State != simplyblockv1alpha2.CoreAnalysisAnalyzed || analysis.Signal != sigsegv || len(analysis.Frames) != 3 {
		t.Fatalf("coreAnalysis = %+v, want Analyzed with SIGSEGV and 3 frames", analysis)
	}
	if !strings.Contains(analysis.Frames[0], "raid_bdev_submit_rw_request") {
		t.Errorf("frame 0 = %q", analysis.Frames[0])
	}
	expectEvent(t, oneEvent(t, r), "Normal "+SpdkCoreAnalyzed, sigsegv, "raid_bdev_submit_rw_request", opsWorker)

	settle(t, r)
	if got := phaseEvents(r); len(got) != 0 {
		t.Errorf("events %q on a pass that changed nothing", got)
	}
	if n := len(analysisJobs(t, c)); n != 1 {
		t.Errorf("%d Jobs after the analysis ended, want the one", n)
	}
}

func TestAnAnalysisThatFailedSaysWhy(t *testing.T) {
	r, c := crashedNode(t, aSegfault())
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
	r, c := crashedNode(t, aSegfault())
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
			_, c := crashedNode(t, end)
			if jobs := analysisJobs(t, c); len(jobs) != 0 {
				t.Errorf("%d analysis Jobs, want none", len(jobs))
			}
		})
	}
}

func TestAnAbortTheControlPlaneCouldNotPlaceIsAnalysed(t *testing.T) {
	end := aSegfault()
	end.Category, end.Cause, end.ExitCode = "self_abort", "other", 134
	_, c := crashedNode(t, end)
	if jobs := analysisJobs(t, c); len(jobs) != 1 {
		t.Errorf("%d analysis Jobs, want 1", len(jobs))
	}
}

func TestWithoutADigestTheNodesImageIsUsedAndTheAnalysisSaysSo(t *testing.T) {
	end := aSegfault()
	end.ImageID = "sha256:0123456789abcdef"
	_, c := crashedNode(t, end)

	if image := analysisJobs(t, c)[0].Spec.Template.Spec.Containers[0].Image; image != nodeImage {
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
	var deep strings.Builder
	for i := 3; i < 43; i++ {
		fmt.Fprintf(&deep, "#%d  0x1 in deep () at x.c:%d\n", i, i)
	}
	signal, frames := parseCoreAnalysis(gdbSummary + deep.String())
	if signal != sigsegv || len(frames) != maxCoreFrames {
		t.Errorf("signal %q, %d frames; want SIGSEGV and %d", signal, len(frames), maxCoreFrames)
	}
}

// refuse makes the kubelet refuse the Job's pod before it ran, the way a worker
// under DiskPressure does: the pod fails with a reason and no container ever
// started, and the Job counts it as failed.
func refuse(t *testing.T, c client.Client, job *batchv1.Job, reason, message string) {
	t.Helper()
	ctx := context.Background()
	job.Status.Failed = 1
	if err := c.Status().Update(ctx, job); err != nil {
		if err := c.Update(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Namespace: job.Namespace,
			Labels: map[string]string{"job-name": job.Name}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: reason, Message: message},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

// at moves the core analysis's clock to now+d for the rest of the test.
func at(t *testing.T, d time.Duration) {
	t.Helper()
	moved := time.Now().Add(d)
	previous := coreAnalysisNow
	coreAnalysisNow = func() time.Time { return moved }
	t.Cleanup(func() { coreAnalysisNow = previous })
}

func TestAnAnalysisPodTheWorkerRefusedIsTriedAgainLater(t *testing.T) {
	// Live on cluster_81: the abort's own core put the worker under DiskPressure
	// for the kubelet's five-minute transition period, and the analysis pod,
	// created within it, was refused before it ran. Nothing was analysed, so
	// nothing failed.
	r, c := crashedNode(t, aSegfault())
	first := analysisJobs(t, c)[0]
	refuse(t, c, &first, "Evicted", "The node had condition: [DiskPressure]. ")

	settle(t, r)

	a := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if a.State != simplyblockv1alpha2.CoreAnalysisPending || a.Job != "" || a.Attempts != 1 || a.RetryAt == nil ||
		!strings.Contains(a.Message, "DiskPressure") {
		t.Fatalf("coreAnalysis = %+v, want Pending with no Job, 1 attempt, a retry time and the reason", a)
	}
	if jobs := analysisJobs(t, c); len(jobs) != 0 {
		t.Errorf("%d Jobs, want the refused one deleted", len(jobs))
	}
	if got := phaseEvents(r); len(got) != 0 {
		t.Errorf("events %q for a refusal that will be retried", got)
	}

	settle(t, r)
	if jobs := analysisJobs(t, c); len(jobs) != 0 {
		t.Fatalf("%d Jobs before the retry time, want none", len(jobs))
	}

	at(t, coreAnalysisRetryDelay+time.Second)
	settle(t, r)

	jobs := analysisJobs(t, c)
	if len(jobs) != 1 || jobs[0].Name == first.Name {
		t.Fatalf("Jobs %v after the retry time, want one new Job", jobs)
	}
	a = nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if a.State != simplyblockv1alpha2.CoreAnalysisPending || a.Job != jobs[0].Name || a.Attempts != 2 || a.RetryAt != nil {
		t.Errorf("coreAnalysis = %+v, want Pending on the second Job", a)
	}

	finish(t, c, &jobs[0], true, gdbSummary)
	settle(t, r)
	if a := nodeRead(t, c).Status.LastTermination.CoreAnalysis; a.State != simplyblockv1alpha2.CoreAnalysisAnalyzed || a.Message != "" {
		t.Errorf("coreAnalysis = %+v, want Analyzed with the refusal forgotten", a)
	}
}

func TestAnAnalysisTheWorkerKeepsRefusingFailsSayingWhy(t *testing.T) {
	r, c := crashedNode(t, aSegfault())
	for attempt := 1; attempt <= maxCoreAnalysisAttempts; attempt++ {
		jobs := analysisJobs(t, c)
		if len(jobs) != 1 {
			t.Fatalf("attempt %d: %d Jobs, want 1", attempt, len(jobs))
		}
		refuse(t, c, &jobs[0], "Evicted", "The node had condition: [DiskPressure]. ")
		settle(t, r)
		at(t, time.Duration(attempt)*(coreAnalysisRetryDelay+time.Second))
		settle(t, r)
	}

	a := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if a.State != simplyblockv1alpha2.CoreAnalysisFailed || !strings.Contains(a.Message, "refused") ||
		!strings.Contains(a.Message, "DiskPressure") {
		t.Fatalf("coreAnalysis = %+v, want Failed saying the worker refused it and why", a)
	}
	expectEvent(t, oneEvent(t, r), "Warning "+SpdkCoreAnalysisFailed, "DiskPressure")
}

func TestAFailedJobThatLeftNoMessageSaysWhatKubernetesSaid(t *testing.T) {
	r, c := crashedNode(t, aSegfault())
	job := analysisJobs(t, c)[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		Reason: "DeadlineExceeded", Message: "Job was active longer than specified deadline"}}
	finish(t, c, &job, false, "")

	settle(t, r)

	a := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if a.State != simplyblockv1alpha2.CoreAnalysisFailed || !strings.Contains(a.Message, "DeadlineExceeded") {
		t.Fatalf("coreAnalysis = %+v, want Failed naming the Job's own reason", a)
	}
}

func TestAReadingThatWentBackToAnOlderEndDoesNotReplaceTheNewer(t *testing.T) {
	// Live on cluster_81: a stale write in the control plane put the node's
	// previous end back for a while. The status went back with it, dropped the
	// newer end's finished analysis, and analysed the older core again.
	older := aSegfault()
	older.ID, older.Category, older.Cause, older.ExitCode = "spdk_8080-20261209T100000Z", "self_abort", "other", 134
	api := aControlPlane()
	reading := api.nodes[opsNodeID]
	reading.LastSpdkTermination = aSegfault()
	reading.SpdkImage = nodeImage
	api.nodes[opsNodeID] = reading
	r, c := aSteadyNode(t, api)
	settle(t, r)
	job := analysisJobs(t, c)[0]
	finish(t, c, &job, true, gdbSummary)
	settle(t, r)
	phaseEvents(r)

	reading = api.nodes[opsNodeID]
	reading.LastSpdkTermination = older
	api.nodes[opsNodeID] = reading
	settle(t, r)

	end := nodeRead(t, c).Status.LastTermination
	if end.ID != "spdk_8080-20261209T110000Z" || end.CoreAnalysis == nil ||
		end.CoreAnalysis.State != simplyblockv1alpha2.CoreAnalysisAnalyzed {
		t.Fatalf("lastTermination = %+v, want the newer end with its analysis", end)
	}
	if n := len(analysisJobs(t, c)); n != 1 {
		t.Errorf("%d analysis Jobs, want only the newer end's", n)
	}
}

func TestTheFrameGdbPrintsOnLoadingTheCoreIsNotKeptTwice(t *testing.T) {
	// Live on cluster_81: gdb prints the current frame when it loads the core,
	// then bt prints it again as #0.
	message := "Program terminated with signal SIGSEGV, Segmentation fault.\n" +
		"#0  0x0000000000743b92 in __rdtsc () at ia32intrin.h:114\n" +
		"#0  0x0000000000743b92 in __rdtsc () at ia32intrin.h:114\n" +
		"#1  rte_rdtsc () at rte_cycles.h:50\n"
	signal, frames := parseCoreAnalysis(message)
	if signal != sigsegv || len(frames) != 2 || !strings.HasPrefix(frames[1], "#1") {
		t.Errorf("signal %q frames %q, want SIGSEGV and #0, #1 once each", signal, frames)
	}
}
