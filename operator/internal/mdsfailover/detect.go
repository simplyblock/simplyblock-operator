// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Deciding that the active is lost (design-pnfs-mds-standby.md §7.2).
//
// Every condition has to hold continuously for the detection window, so a
// blip of any one signal restarts it. The detector keeps only the instant the
// conditions began to hold, in memory: a new leader has none, which is the
// window restarting at leadership.

package mdsfailover

import "time"

// Conditions are the facts one pass observed about the active.
type Conditions struct {
	// Planned is a pod with a deletion timestamp.
	Planned bool
	// Rebooted is a recorded boot that ended while its pod's guest is back and
	// reports the standby role, which the guest itself proves.
	Rebooted bool
	// NoSession is no csi-link session for the active.
	NoSession bool
	// Unready is the active's pod or its node not being Ready.
	Unready bool
	// Silent is the active's node silent for a span already measured (see
	// Guest.NodeSilent). With NoSession, the short window follows.
	Silent bool
	// Unresponsive is an active that holds a session and does not answer Describe.
	Unresponsive bool
	// StandbyUp is a standby with a session that reports the standby role.
	StandbyUp bool
}

// Verdict is the detector's answer for one observation.
type Verdict int

const (
	// VerdictHealthy is an active that is not lost.
	VerdictHealthy Verdict = iota
	// VerdictHeld is a loss observed whose window has not elapsed.
	VerdictHeld
	// VerdictLost is a loss to act on.
	VerdictLost
)

// Detector applies the detection window.
type Detector struct {
	window time.Duration
	since  time.Time
	// silentSince is when the short window's conditions began to hold.
	silentSince time.Time
}

// NewDetector returns a detector with the given window.
func NewDetector(window time.Duration) *Detector {
	return &Detector{window: window}
}

// Reset forgets the loss observed so far. It is what leadership and a failed
// read do: neither lets the elapsed time count.
func (d *Detector) Reset() { d.since, d.silentSince = time.Time{}, time.Time{} }

// Judge folds one observation in.
func (d *Detector) Judge(now time.Time, c Conditions) Verdict {
	if c.Planned || c.Rebooted {
		d.Reset()
		return VerdictLost
	}
	// A lost node shows as no session. A frozen guest keeps its runner's
	// session and shows as an active that does not answer. Either way the pod
	// has to be not Ready, and a standby has to be able to take over.
	gone := c.NoSession || c.Unresponsive
	if !gone || !c.Unready || !c.StandbyUp {
		d.Reset()
		return VerdictHealthy
	}
	if d.since.IsZero() {
		d.since = now
	}
	// The short window counts silence alone, never the loss before it.
	if !shortWindow(c) {
		d.silentSince = time.Time{}
	} else if d.silentSince.IsZero() {
		d.silentSince = now
	}
	if now.Sub(d.since) > d.window ||
		(!d.silentSince.IsZero() && now.Sub(d.silentSince) > d.Window(c)) {
		return VerdictLost
	}
	return VerdictHeld
}

// shortWindow is a loss on a silent node whose guest also lost its session.
func shortWindow(c Conditions) bool { return c.Silent && c.NoSession }

// Window is the span a loss with conditions c has to hold. A silent node whose
// guest also lost its session waits only the short window; a guest that holds
// its session shows its node still reaches the operator.
func (d *Detector) Window(c Conditions) time.Duration {
	if shortWindow(c) && silentDetectionWindow < d.window {
		return silentDetectionWindow
	}
	return d.window
}
