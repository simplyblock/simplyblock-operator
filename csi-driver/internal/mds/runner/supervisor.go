// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The guest's lifecycle inside the MDS pod: start QEMU, wait for the guest to
// turn healthy within the boot deadline, report readiness, and shut the guest
// down when the pod is told to stop.
//
// The pod is the unit of recovery. Whatever ends the guest (a panic, a power
// off from inside, a missed boot deadline, a booted guest unhealthy past
// UnhealthyDeadline) ends Run with an error, the runner
// exits, and kubelet restarts the pod into a cold boot that the operator then
// resyncs. The supervisor therefore never restarts QEMU itself. QEMU, the
// health probe, and the power button are injected, so the lifecycle is tested
// without KVM or a guest.

package runner

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"k8s.io/klog"

	"github.com/simplyblock/atlas/errs/deferrers"
)

// ErrBootDeadline is returned when the guest did not turn healthy in time.
var ErrBootDeadline = errors.New("guest did not turn healthy within the boot deadline")

// ErrGuestUnhealthy is returned when a booted guest stayed unhealthy past
// UnhealthyDeadline.
var ErrGuestUnhealthy = errors.New("guest stayed unhealthy past the unhealthy deadline")

// ErrGuestExited is returned when QEMU ended without being asked to.
var ErrGuestExited = errors.New("guest exited")

// Process is a started QEMU.
type Process interface {
	// Wait blocks until the process has exited.
	Wait() error
	Kill() error
}

// Supervisor runs one guest.
type Supervisor struct {
	// StoragePath starts what carries the guest's connections to its storage,
	// before QEMU, and serves it until ctx ends. Run hands it a context that
	// outlives Run's own and ends only once QEMU has exited, because a guest
	// powering down still flushes and unmounts through it. Optional.
	StoragePath func(ctx context.Context) error
	// Start starts QEMU.
	Start func(ctx context.Context) (Process, error)
	// Probe returns nil while the guest is healthy.
	Probe func(ctx context.Context) error
	// Powerdown asks the guest to shut down.
	Powerdown func(ctx context.Context) error
	// Drain stops new requests from reaching the guest before Powerdown.
	// Optional.
	Drain func(ctx context.Context) error
	// DrainWait is how long requests already in the guest get to be answered
	// after Drain.
	DrainWait time.Duration

	BootDeadline time.Duration
	// UnhealthyDeadline is how long a guest that has booted may stay unhealthy
	// before QEMU is killed and Run fails. Zero never gives up.
	UnhealthyDeadline time.Duration
	ProbeInterval     time.Duration
	// ShutdownGrace is how long a powered-down guest gets to exit before
	// QEMU is killed. It has to fit in the pod's termination grace period.
	ShutdownGrace time.Duration

	ready atomic.Bool
	// promoting counts promotions in flight.
	promoting atomic.Int32
}

// Run starts the guest and supervises it until ctx is canceled, which shuts
// it down, or until it fails. It returns nil only for a shutdown that was
// asked for.
func (s *Supervisor) Run(ctx context.Context) error {
	if s.StoragePath != nil {
		storage, stopStorage := context.WithCancel(context.WithoutCancel(ctx))
		defer stopStorage()
		if err := s.StoragePath(storage); err != nil {
			return fmt.Errorf("starting the guest's storage path: %w", err)
		}
	}
	proc, err := s.Start(ctx)
	if err != nil {
		return fmt.Errorf("starting QEMU: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- proc.Wait() }()
	defer s.ready.Store(false)

	boot := time.NewTimer(s.BootDeadline)
	defer boot.Stop()
	probe := time.NewTicker(s.ProbeInterval)
	defer probe.Stop()
	booted := false
	var unhealthySince time.Time

	for {
		select {
		case <-ctx.Done():
			s.ready.Store(false)
			return s.shutdown(proc, exited)

		case err := <-exited:
			return fmt.Errorf("%w: %s", ErrGuestExited, describeExit(err))

		case <-boot.C:
			kill(proc, exited)
			return fmt.Errorf("%w (%s)", ErrBootDeadline, s.BootDeadline)

		case <-probe.C:
			healthy := s.probeOnce(ctx) == nil
			s.ready.Store(healthy)
			if healthy && !booted {
				booted = true
				boot.Stop()
			}
			if !booted || healthy || s.promoting.Load() > 0 {
				unhealthySince = time.Time{}
				continue
			}
			if unhealthySince.IsZero() {
				unhealthySince = time.Now()
			}
			if s.UnhealthyDeadline > 0 && time.Since(unhealthySince) >= s.UnhealthyDeadline {
				kill(proc, exited)
				return fmt.Errorf("%w (%s)", ErrGuestUnhealthy, s.UnhealthyDeadline)
			}
		}
	}
}

// Ready reports whether the last probe found the guest healthy.
func (s *Supervisor) Ready() bool {
	return s.ready.Load()
}

// probeOnce bounds one probe by the interval, so a hanging guest shows up as
// unhealthy on time instead of stalling the loop.
func (s *Supervisor) probeOnce(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.ProbeInterval)
	defer cancel()
	return s.Probe(ctx)
}

// shutdown presses the power button and gives the guest ShutdownGrace to
// exit, then kills QEMU. The guest unmounts its filesystems and stops nfsd on
// the way down, which a kill skips.
func (s *Supervisor) shutdown(proc Process, exited <-chan error) error {
	s.drain()
	ctx, cancel := context.WithTimeout(context.Background(), s.ShutdownGrace)
	defer cancel()

	if err := s.Powerdown(ctx); err != nil {
		kill(proc, exited)
		return fmt.Errorf("pressing the power button: %w, killed QEMU", err)
	}
	select {
	case <-exited: //nolint:errcheck // the guest powered down, and QEMU's exit status after that is not a shutdown failure
		return nil
	case <-ctx.Done():
		kill(proc, exited)
		return fmt.Errorf("guest did not power down within %s, killed QEMU", s.ShutdownGrace)
	}
}

// drain stops new requests from reaching the guest, then waits DrainWait for
// those already in it to be answered. NFSv4.1 runs a request once only within a
// session, and a restarted server has none: a request the stopping guest ran
// but never answered is run again on the new one, and a mkdir or a rename then
// fails. A request that never reached the guest is run once, on the new
// server. A drain that fails is logged, and the guest is shut down regardless.
func (s *Supervisor) drain() {
	if s.Drain == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), drainInstallTimeout)
	defer cancel()
	if err := s.Drain(ctx); err != nil {
		klog.Warningf("draining the guest before shutdown: %v; shutting down without it", err)
		return
	}
	time.Sleep(s.DrainWait)
}

// drainInstallTimeout bounds installing the drain, so a stuck iptables cannot
// eat the pod's termination grace period.
const drainInstallTimeout = 5 * time.Second

// kill kills QEMU and waits until it has exited, so nothing outlives Run.
func kill(proc Process, exited <-chan error) {
	deferrers.Run(proc.Kill)
	<-exited //nolint:errcheck // QEMU was killed, so its exit status is known to be a failure
}

func describeExit(err error) string {
	if err == nil {
		return "QEMU exited 0"
	}
	return "QEMU " + err.Error()
}

// PromoteStarted and PromoteEnded bracket a promotion the relay hands the
// guest. A promoting guest reports unhealthy, and its connect and fence can
// wait on storage that is failing over: the deadline does not run meanwhile.
// The operator bounds the call, so a hung promotion still ends.
func (s *Supervisor) PromoteStarted() { s.promoting.Add(1) }

// PromoteEnded ends the bracket PromoteStarted opened.
func (s *Supervisor) PromoteEnded() { s.promoting.Add(-1) }
