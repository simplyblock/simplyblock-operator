// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package node

// The latest end of a node's SPDK, as the control plane classified it, on the
// StorageNode, with what the SPDK launcher's gdb read from a crash's core
// (design-spdk-termination-capture.md §9). The operator runs nothing on the
// worker for it.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

const (
	crashImage = "quay.io/simplyblock-io/spdk@sha256:0123456789abcdef"
	sigsegv    = "SIGSEGV"
	gdbOutput  = "/var/simplyblock/spdk-core-analysis/core.reactor_1.0.b.4711.1765278000.zst.txt"
)

func anAnalysis() *subscriptions.CoreAnalysis {
	return &subscriptions.CoreAnalysis{
		State: "analyzed", Signal: sigsegv, File: gdbOutput,
		Frames: []string{
			"#0  0x00007f1 in raid_bdev_submit_rw_request (raid_io=0x0) at bdev_raid.c:812",
			"#1  0x00007f2 in distrib_io_split (io=0x55) at alg_io_split.cpp:1203",
			"#2  0x00007f3 in spdk_thread_poll (thread=0x56) at thread.c:1040",
		},
	}
}

func aSegfault() *subscriptions.SpdkTermination {
	return &subscriptions.SpdkTermination{
		ID: "spdk_8080-20261209T110000Z", EndedAt: "2026-12-09T11:00:00+00:00",
		Category: "seg_fault", Cause: "sigsegv", KillReason: "pre_start", ExitCode: 139,
		ImageID: crashImage, Core: "/host/var/lib/systemd/coredump/core.reactor_1.0.b.4711.1765278000.zst",
		CoreAnalysis: anAnalysis(),
	}
}

// reportingNode is a steady node whose control plane reports end as its
// latest, synced once, with the events of that pass still to be read.
func reportingNode(t *testing.T, end *subscriptions.SpdkTermination) (*StorageNodeReconciler, client.Client,
	*scriptedControlPlane) {
	t.Helper()
	api := aControlPlane()
	reading := api.nodes[opsNodeID]
	reading.LastSpdkTermination = end
	api.nodes[opsNodeID] = reading
	r, apiClient := aSteadyNode(t, api)
	settle(t, r)
	return r, apiClient, api
}

func report(api *scriptedControlPlane, end *subscriptions.SpdkTermination) {
	reading := api.nodes[opsNodeID]
	reading.LastSpdkTermination = end
	api.nodes[opsNodeID] = reading
}

func eventsNamed(events []string, reason string) []string {
	var out []string
	for _, e := range events {
		if strings.Contains(e, " "+reason+" ") {
			out = append(out, e)
		}
	}
	return out
}

func TestTheLatestEndOfSPDKIsOnTheNode(t *testing.T) {
	_, c, _ := reportingNode(t, aSegfault())

	end := nodeRead(t, c).Status.LastTermination
	if end == nil {
		t.Fatal("no lastTermination on the node")
	}
	if end.ID != "spdk_8080-20261209T110000Z" || end.Category != "seg_fault" || end.Cause != "sigsegv" ||
		end.ExitCode == nil || *end.ExitCode != 139 || end.ImageDigest != crashImage || end.KillReason != "pre_start" {
		t.Errorf("lastTermination = %+v", end)
	}
}

func TestWhatTheLaunchersGdbReadIsOnTheNodeAndAnnouncedOnce(t *testing.T) {
	r, c, _ := reportingNode(t, aSegfault())

	analysis := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if analysis == nil || analysis.State != simplyblockv1alpha2.CoreAnalysisAnalyzed || analysis.Signal != sigsegv ||
		len(analysis.Frames) != 3 || analysis.Output != gdbOutput {
		t.Fatalf("coreAnalysis = %+v, want Analyzed with SIGSEGV, 3 frames and the output path", analysis)
	}
	analyzed := eventsNamed(phaseEvents(r), SpdkCoreAnalyzed)
	if len(analyzed) != 1 {
		t.Fatalf("%d %s events, want 1", len(analyzed), SpdkCoreAnalyzed)
	}
	expectEvent(t, analyzed[0], "Normal "+SpdkCoreAnalyzed, sigsegv, "raid_bdev_submit_rw_request", opsWorker, gdbOutput)

	settle(t, r)
	if got := eventsNamed(phaseEvents(r), SpdkCoreAnalyzed); len(got) != 0 {
		t.Errorf("events %q on a pass that changed nothing", got)
	}
}

func TestAnAnalysisThatReadNothingSaysWhy(t *testing.T) {
	end := aSegfault()
	end.CoreAnalysis = &subscriptions.CoreAnalysis{State: "failed",
		Message: "not decompressed: 2.2 GiB would leave less than 15% of the filesystem free"}
	r, c, _ := reportingNode(t, end)

	analysis := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if analysis == nil || analysis.State != simplyblockv1alpha2.CoreAnalysisFailed ||
		!strings.Contains(analysis.Message, "15%") {
		t.Fatalf("coreAnalysis = %+v, want Failed with the launcher's reason", analysis)
	}
	failed := eventsNamed(phaseEvents(r), SpdkCoreAnalysisFailed)
	if len(failed) != 1 {
		t.Fatalf("%d %s events, want 1", len(failed), SpdkCoreAnalysisFailed)
	}
	expectEvent(t, failed[0], "Warning "+SpdkCoreAnalysisFailed, "15%")
}

func TestAnEndWithoutAnAnalysisHasNone(t *testing.T) {
	end := aSegfault()
	end.CoreAnalysis = nil
	r, c, _ := reportingNode(t, end)

	if a := nodeRead(t, c).Status.LastTermination.CoreAnalysis; a != nil {
		t.Errorf("coreAnalysis = %+v, want none", a)
	}
	events := phaseEvents(r)
	if got := append(eventsNamed(events, SpdkCoreAnalyzed), eventsNamed(events, SpdkCoreAnalysisFailed)...); len(got) != 0 {
		t.Errorf("events %q for an end without an analysis", got)
	}
}

func TestAnAnalysisInAStateItDoesNotKnowIsLeftOut(t *testing.T) {
	end := aSegfault()
	end.CoreAnalysis.State = "pending"
	_, c, _ := reportingNode(t, end)
	if a := nodeRead(t, c).Status.LastTermination.CoreAnalysis; a != nil {
		t.Errorf("coreAnalysis = %+v, want none", a)
	}
}

func TestAnAnalysisThatArrivesLaterIsAnnouncedThen(t *testing.T) {
	// The agent records the end when the next start or kill finds it, and the
	// launcher may still be reading the core at the first sighting.
	end := aSegfault()
	end.CoreAnalysis = nil
	r, c, api := reportingNode(t, end)
	phaseEvents(r)

	report(api, aSegfault())
	settle(t, r)

	if a := nodeRead(t, c).Status.LastTermination.CoreAnalysis; a == nil {
		t.Fatal("no coreAnalysis after the control plane reported one")
	}
	if got := eventsNamed(phaseEvents(r), SpdkCoreAnalyzed); len(got) != 1 {
		t.Errorf("%d %s events, want 1", len(got), SpdkCoreAnalyzed)
	}
}

func TestANewEndReplacesTheOldEndsAnalysis(t *testing.T) {
	r, c, api := reportingNode(t, aSegfault())
	phaseEvents(r)

	next := aSegfault()
	next.ID, next.Category, next.Cause, next.ExitCode = "spdk_8080-20261209T120000Z", "killed_by_snodeapi", "rpc_hang", 137
	next.Core, next.CoreAnalysis = "", nil
	report(api, next)
	settle(t, r)

	end := nodeRead(t, c).Status.LastTermination
	if end.ID != next.ID || end.CoreAnalysis != nil {
		t.Errorf("lastTermination = %+v, want the new end without the old end's analysis", end)
	}
}

func TestAReadingThatWentBackToAnOlderEndDoesNotReplaceTheNewer(t *testing.T) {
	// Live on cluster_81: a stale write in the control plane put the node's
	// previous end back for a while, and the status went back with it.
	r, c, api := reportingNode(t, aSegfault())
	phaseEvents(r)

	older := aSegfault()
	older.ID, older.Category, older.Cause, older.ExitCode = "spdk_8080-20261209T100000Z", "self_abort", "other", 134
	older.CoreAnalysis = nil
	report(api, older)
	settle(t, r)

	end := nodeRead(t, c).Status.LastTermination
	if end.ID != "spdk_8080-20261209T110000Z" || end.CoreAnalysis == nil ||
		end.CoreAnalysis.State != simplyblockv1alpha2.CoreAnalysisAnalyzed {
		t.Fatalf("lastTermination = %+v, want the newer end with its analysis", end)
	}
	if got := eventsNamed(phaseEvents(r), SpdkCoreAnalyzed); len(got) != 0 {
		t.Errorf("events %q for an end already announced", got)
	}
}

func TestLongFramesAndManyAreCut(t *testing.T) {
	end := aSegfault()
	end.CoreAnalysis.Frames = nil
	for i := 0; i < 30; i++ {
		end.CoreAnalysis.Frames = append(end.CoreAnalysis.Frames, "#"+strings.Repeat("x", 400))
	}
	_, c, _ := reportingNode(t, end)
	frames := nodeRead(t, c).Status.LastTermination.CoreAnalysis.Frames
	if len(frames) != maxCoreFrames || len(frames[0]) != maxFrameChars {
		t.Errorf("%d frames of %d chars, want %d of %d", len(frames), len(frames[0]), maxCoreFrames, maxFrameChars)
	}
}

func TestTheControlPlanesSummaryDecodes(t *testing.T) {
	// The shape sbcli's StorageNode.last_spdk_termination summary has.
	raw := `{"last_spdk_termination": {"id": "spdk_8080-20261209T110000Z", "category": "seg_fault",
		"cause": "sigsegv", "exit_code": 139, "core": "/host/var/lib/systemd/coredump/core.x.zst",
		"core_analysis": {"state": "analyzed", "signal": "SIGSEGV", "frames": ["#0  f ()"],
		"file": "/var/simplyblock/spdk-core-analysis/core.x.zst.txt", "message": ""}}}`
	var reading NodeReading
	if err := json.Unmarshal([]byte(raw), &reading); err != nil {
		t.Fatal(err)
	}
	a := reading.LastSpdkTermination.CoreAnalysis
	if a == nil || a.State != "analyzed" || a.Signal != sigsegv || len(a.Frames) != 1 ||
		a.File != "/var/simplyblock/spdk-core-analysis/core.x.zst.txt" {
		t.Errorf("core_analysis decoded as %+v", a)
	}
}

func TestNoJobIsStartedForACrash(t *testing.T) {
	_, c, _ := reportingNode(t, aSegfault())
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Errorf("%d Jobs, want none: the launcher reads the core", len(jobs.Items))
	}
}

func TestALongAnalysisEventFitsTheEventsLimitAndKeepsThePath(t *testing.T) {
	// Review of #1089: three long frames made a 1105-byte note, which the
	// events API refuses, and the event was never sent again.
	end := aSegfault()
	for i := range end.CoreAnalysis.Frames {
		end.CoreAnalysis.Frames[i] = "#" + strings.Repeat("f", maxFrameChars-1)
	}
	r, _, _ := reportingNode(t, end)

	analyzed := eventsNamed(phaseEvents(r), SpdkCoreAnalyzed)
	if len(analyzed) != 1 {
		t.Fatalf("%d %s events, want 1", len(analyzed), SpdkCoreAnalyzed)
	}
	note := strings.TrimPrefix(analyzed[0], "Normal "+SpdkCoreAnalyzed+" ")
	if len(note) > eventNoteLimit {
		t.Errorf("note of %d bytes, over the %d the events API takes", len(note), eventNoteLimit)
	}
	expectEvent(t, analyzed[0], "Normal "+SpdkCoreAnalyzed, sigsegv, gdbOutput, opsWorker)
}

func TestALongFailureReasonFitsTheEventsLimit(t *testing.T) {
	end := aSegfault()
	end.CoreAnalysis = &subscriptions.CoreAnalysis{State: "failed", Message: strings.Repeat("why ", 400)}
	r, _, _ := reportingNode(t, end)

	failed := eventsNamed(phaseEvents(r), SpdkCoreAnalysisFailed)
	if len(failed) != 1 {
		t.Fatalf("%d %s events, want 1", len(failed), SpdkCoreAnalysisFailed)
	}
	if note := strings.TrimPrefix(failed[0], "Warning "+SpdkCoreAnalysisFailed+" "); len(note) > eventNoteLimit {
		t.Errorf("note of %d bytes, over %d", len(note), eventNoteLimit)
	}
}

func TestEndsAreOrderedByTheirStampWhateverTheirPort(t *testing.T) {
	// Review of #1089: ends of different ports were not compared, so after a
	// port change a stale older end replaced the newer one.
	for _, c := range []struct {
		id, other string
		before    bool
	}{
		{"spdk_9090-20261209T100000Z", "spdk_8080-20261209T110000Z", true},
		{"spdk_8080-20261209T110000Z", "spdk_9090-20261209T100000Z", false},
		{"spdk_9999-20261209T100000Z", "spdk_10000-20261209T100001Z", true},
		{"spdk_8080-20261209T110000Z", "spdk_8080-20261209T110000Z-2", true},
		{"spdk_8080-20261209T110000Z-2", "spdk_8080-20261209T110000Z", false},
		{"spdk_8080-20261209T110000Z", "spdk_8080-20261209T110000Z", false},
		{"no-stamp", "spdk_8080-20261209T110000Z", false},
	} {
		if got := endedBefore(c.id, c.other); got != c.before {
			t.Errorf("endedBefore(%q, %q) = %v, want %v", c.id, c.other, got, c.before)
		}
	}
}

func TestAnOlderEndOnTheOldPortDoesNotReplaceANewerOneOnTheNew(t *testing.T) {
	newer := aSegfault()
	newer.ID = "spdk_4422-20261209T110000Z"
	r, c, api := reportingNode(t, newer)
	phaseEvents(r)

	older := aSegfault()
	older.ID, older.Category, older.Cause, older.ExitCode = "spdk_9090-20261209T100000Z", "self_abort", "other", 134
	older.CoreAnalysis = nil
	report(api, older)
	settle(t, r)

	end := nodeRead(t, c).Status.LastTermination
	if end.ID != "spdk_4422-20261209T110000Z" || end.CoreAnalysis == nil {
		t.Fatalf("lastTermination = %+v, want the newer end on the new port with its analysis", end)
	}
	if got := eventsNamed(phaseEvents(r), SpdkCoreAnalyzed); len(got) != 0 {
		t.Errorf("events %q for an end already announced", got)
	}

	newest := aSegfault()
	newest.ID = "spdk_9090-20261209T120000Z"
	report(api, newest)
	settle(t, r)
	if got := nodeRead(t, c).Status.LastTermination.ID; got != "spdk_9090-20261209T120000Z" {
		t.Errorf("lastTermination = %s, want the newest end, whatever its port", got)
	}
}
