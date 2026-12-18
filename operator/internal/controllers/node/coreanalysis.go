// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package node

// The latest end of a node's SPDK process, and what gdb read from the core a
// crash left (design-spdk-termination-capture.md §9).
//
// The control plane says how the process ended, and for a crash what the core
// shows: the SPDK launcher runs gdb over the core in the SPDK container as the
// process ends, and the node agent reads that into the record. The controller
// only mirrors it into status.lastTermination and announces it once. It runs
// nothing on the worker.

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

const (
	// maxCoreFrames is how many of the faulting thread's frames the status keeps.
	maxCoreFrames = 20
	maxFrameChars = 300
)

// setLastTermination puts the control plane's latest end into the status, with
// what gdb read from its core when the launcher read one. A reading that
// carries no end leaves the status as it is: an older control plane says
// nothing about ends, which is not that there were none.
func setLastTermination(status *simplyblockv1alpha2.StorageNodeStatus, t *subscriptions.SpdkTermination) {
	if t == nil || t.ID == "" {
		return
	}
	if previous := status.LastTermination; previous != nil && endedBefore(t.ID, previous.ID) {
		// A stale write in the control plane can put an older end back for a
		// while; following it would drop the newer end.
		return
	}
	next := &simplyblockv1alpha2.StorageNodeTermination{
		ID:           t.ID,
		EndedAt:      t.EndedAt,
		Category:     t.Category,
		Cause:        t.Cause,
		Detail:       t.Detail,
		Planned:      t.Planned,
		KillReason:   t.KillReason,
		ImageDigest:  t.ImageID,
		Core:         t.Core,
		CoreAnalysis: coreAnalysisOf(t.CoreAnalysis),
	}
	if t.ExitCode >= 0 {
		next.ExitCode = ptr.To(t.ExitCode)
	}
	status.LastTermination = next
}

// coreAnalysisOf is the status form of what the launcher's gdb read, nil when
// the end has none.
func coreAnalysisOf(a *subscriptions.CoreAnalysis) *simplyblockv1alpha2.StorageNodeCoreAnalysis {
	if a == nil {
		return nil
	}
	var state string
	switch a.State {
	case "analyzed":
		state = simplyblockv1alpha2.CoreAnalysisAnalyzed
	case "failed":
		state = simplyblockv1alpha2.CoreAnalysisFailed
	case "missing":
		state = simplyblockv1alpha2.CoreAnalysisMissing
	default:
		return nil
	}
	out := &simplyblockv1alpha2.StorageNodeCoreAnalysis{
		State:   state,
		Signal:  a.Signal,
		Output:  a.File,
		Message: truncate(a.Message, maxFrameChars),
	}
	for _, f := range a.Frames {
		if len(out.Frames) == maxCoreFrames {
			break
		}
		out.Frames = append(out.Frames, truncate(f, maxFrameChars))
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// endStamp matches the end of an end id: the agent names each end
// <subject>-<UTC stamp>, with -<n> for a second end in the same second.
var endStamp = regexp.MustCompile(`-(\d{8}T\d{6}Z)(?:-(\d+))?$`)

// endOrder is an end id's place in time: its UTC stamp, then its same-second
// number, as sbcli's spdk_termination.record_order orders them. ok is false for
// an id without a stamp.
func endOrder(id string) (stamp string, n int, ok bool) {
	m := endStamp.FindStringSubmatch(id)
	if m == nil {
		return "", 0, false
	}
	n = 1
	if m[2] != "" {
		n, _ = strconv.Atoi(m[2])
	}
	return m[1], n, true
}

// endedBefore reports whether the end id names ended before the end other
// names. Ends are ordered by their stamps whatever their subject: the subject
// holds the node's RPC port, which can change, so an end on the new port is
// newer than one on the old port when its stamp says so. Ids without a stamp
// are not compared.
func endedBefore(id, other string) bool {
	stamp, n, ok := endOrder(id)
	otherStamp, otherN, otherOK := endOrder(other)
	if !ok || !otherOK {
		return false
	}
	return stamp < otherStamp || (stamp == otherStamp && n < otherN)
}

// announceCoreAnalysis records, once, what the core of the node's latest end
// shows, or why nothing was read from it: when an end's analysis first
// appears in the status, against the status before this pass.
func (r *StorageNodeReconciler) announceCoreAnalysis(
	node *simplyblockv1alpha2.StorageNode, previous *simplyblockv1alpha2.StorageNodeTermination,
) {
	end := node.Status.LastTermination
	if end == nil || end.CoreAnalysis == nil {
		return
	}
	if previous != nil && previous.ID == end.ID && previous.CoreAnalysis != nil {
		return
	}
	a := end.CoreAnalysis
	switch a.State {
	case simplyblockv1alpha2.CoreAnalysisAnalyzed:
		top := a.Frames
		if len(top) > 3 {
			top = top[:3]
		}
		// The path comes before the frames, so cutting the note to the events
		// API's limit cuts frames, never where the full output is. A note
		// over the limit is refused and never sent again.
		r.emit(node, corev1.EventTypeNormal, SpdkCoreAnalyzed, clip(fmt.Sprintf(
			"The core of SPDK end %s on node %s shows %s; full output on worker %s at %s; top frames: %s",
			end.ID, node.Status.UUID, firstNonEmpty(a.Signal, "a crash"), node.Spec.WorkerNode, a.Output,
			strings.Join(top, " | "))))
	case simplyblockv1alpha2.CoreAnalysisFailed:
		r.emit(node, corev1.EventTypeWarning, SpdkCoreAnalysisFailed, clip(fmt.Sprintf(
			"The core of SPDK end %s on node %s was not read: %s", end.ID, node.Status.UUID,
			firstNonEmpty(a.Message, "the launcher gave no reason"))))
	case simplyblockv1alpha2.CoreAnalysisMissing:
		r.emit(node, corev1.EventTypeWarning, SpdkCoreMissing, clip(fmt.Sprintf(
			"SPDK end %s on node %s left no core to read: %s", end.ID, node.Status.UUID,
			firstNonEmpty(a.Message, "the launcher gave no reason"))))
	}
}
