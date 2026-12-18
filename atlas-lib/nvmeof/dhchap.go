// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// DH-HMAC-CHAP key refresh for controllers that are already attached.
//
// It lives beside the connectors because it is the other half of the same
// credential: a connect hands the kernel the secrets in its options line, and
// this hands it the replacements once the target's keys have been rotated, by
// writing the controller's own sysfs attributes rather than reconnecting.
package nvmeof

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/simplyblock/atlas/errs"
	"github.com/simplyblock/atlas/internal/sysfs"
	"github.com/simplyblock/atlas/nvme"
)

// DHCHAPKeys is the DH-HMAC-CHAP key material a target expects from one host.
//
// Secret and CtrlSecret are credentials, exactly as lvol.Endpoint carries them:
// nothing here logs them or renders them into an error.
type DHCHAPKeys struct {
	// HostNQN is the identity the keys were issued for. Only controllers that
	// present it are rekeyed, since a secret belongs to one host and subsystem
	// pair. Empty means every controller of the subsystem.
	HostNQN string
	// Secret authenticates the host to the target (dhchap_secret).
	Secret string
	// CtrlSecret authenticates the target back to the host
	// (dhchap_ctrl_secret), and is empty for one-way authentication.
	CtrlSecret string
}

// ErrRekeyedPathDown is returned when a controller that was live when it was
// rekeyed did not stay live again within the timeout, or was removed. The
// target most likely refused the new key, so the refresh stops there and
// leaves the subsystem's other live paths on the key they hold.
var ErrRekeyedPathDown = errors.New("a rekeyed path did not come back live")

// Default pacing of a Rekeyer.
const (
	// DefaultRekeyLiveTimeout bounds the wait for a rekeyed controller to be
	// live again. A reconnect that the target accepts takes a reconnect delay
	// and a connect, a few seconds; one it refuses never completes.
	DefaultRekeyLiveTimeout = 30 * time.Second
	// DefaultRekeySettle is how long a rekeyed controller has to stay live
	// before the next path is touched. The re-authentication a write starts
	// runs after the write has returned, so a controller that still reads live
	// right after the write may be about to drop.
	DefaultRekeySettle = 3 * time.Second
	// DefaultRekeyPoll is how often the controller's state is read meanwhile.
	DefaultRekeyPoll = 250 * time.Millisecond
)

// Rekeyer writes rotated DH-HMAC-CHAP keys into attached controllers, one
// path at a time. The zero value uses the default pacing and the controllers'
// sysfs state.
type Rekeyer struct {
	// LiveTimeout, Settle and Poll pace the wait after each rekeyed controller
	// (see DefaultRekeyLiveTimeout and the constants beside it). Zero means
	// the default.
	LiveTimeout time.Duration
	Settle      time.Duration
	Poll        time.Duration
	// State reads a controller's kernel state, such as "live" or
	// "connecting". Nil reads its sysfs state attribute. An error wrapping
	// fs.ErrNotExist means the controller is gone.
	State func(ctrl nvme.Controller) (string, error)

	// write writes a sysfs attribute; nil is writeSysfs. Tests substitute it.
	write func(path, val string) error
}

// RefreshDHCHAPKeys is Rekeyer{}.Refresh: it rekeys the subsystem's
// controllers at the default pacing.
func RefreshDHCHAPKeys(
	ctx context.Context,
	subs nvme.SubsystemResolver,
	subsystemNQN string,
	keys DHCHAPKeys,
) ([]nvme.ControllerID, error) {
	return Rekeyer{}.Refresh(ctx, subs, subsystemNQN, keys)
}

// Refresh gives every controller of the subsystem subsystemNQN the keys, the
// ones that are down first and then the live ones one at a time, and returns
// the controllers it wrote to.
//
// A rotation switches the target to the new key, and SPDK holds one key per
// host, so from then on the target accepts only the new key. A controller that
// is already connected stays connected, but its next authentication, the
// reconnect after a path flap included, presents the key it was connected
// with. Writing the controller's dhchap_secret and dhchap_ctrl_secret
// attributes replaces the key in the controller's options, which is what a
// reconnect presents, and makes the kernel re-authenticate the controller.
//
// A rekey is not free. Each write starts a re-authentication, and the path
// can drop while it runs: about two seconds per path were measured on Rocky
// 9.5 with a target that had switched. A target that has not switched yet
// refuses the new key, and what the kernel does with a refused key depends on
// the version: Rocky 9.5 retries until ctrl_loss_tmo, 6.12 removes the
// controller at once. The caller must therefore only hand over keys the
// target already serves, and Refresh limits the damage when that does not
// hold:
//
//   - the controllers that are down, reconnecting or resetting, are written
//     first, and none of them is waited for. A down path carries no I/O, so
//     its write takes nothing away, and it needs the key more than any other:
//     its next reconnect presents whatever key it holds, and the target that
//     switched refuses the old one. The kernel's re-authentication skips a
//     controller that is not live, and the reconnect authenticates with the
//     key just written. A write to one that fails is reported, and does not
//     stop the others or the live ones;
//   - then the live controllers, one at a time: after one is rekeyed, the
//     next one is not touched until the rekeyed one has stayed live for
//     Settle, within LiveTimeout. Down paths do not hold this back, so a path
//     stuck reconnecting for as long as its ctrl_loss_tmo does not keep the
//     subsystem's live paths on a key the target no longer accepts;
//   - a live controller that does not come back after its rekey, or is
//     removed, ends the refresh (ErrRekeyedPathDown), and the live controllers
//     after it keep the key they hold;
//   - a controller that is being deleted, or is dead, is left alone: it never
//     authenticates again.
//
// The state a controller is in right before its write decides whether it is
// waited for, so a live controller that went down while an earlier one was
// waited for is written as a down one.
//
// Only what can and has to change is written:
//
//   - a controller that presents another host NQN than keys.HostNQN is left
//     alone, since it was issued another secret;
//   - a controller connected without DHCHAP is left alone, because the kernel
//     refuses to give one a secret it was not connected with (EINVAL), and for
//     the same reason a controller connected for one-way authentication is
//     given no controller secret;
//   - an attribute that already holds the key is not written again, because
//     every write makes the kernel re-authenticate.
//
// The host secret is written before the controller secret. The
// re-authentication the first write starts may run with one new key and one
// old one and fail, which is one more reason to wait for the controller to be
// live again before going on.
//
// A subsystem that is not attached has nothing to rekey and is not an error. A
// controller that could not be read or written is, and the error names the
// controller and the attribute, never a value: writeSysfs renders the path it
// wrote to and not what it wrote.
func (r Rekeyer) Refresh(
	ctx context.Context,
	subs nvme.SubsystemResolver,
	subsystemNQN string,
	keys DHCHAPKeys,
) ([]nvme.ControllerID, error) {
	if keys.Secret == "" {
		return nil, fmt.Errorf("refresh the DHCHAP keys of %s: no host secret to write", subsystemNQN)
	}
	sub, err := subs.ByNQN(ctx, subsystemNQN)
	if errors.Is(err, errs.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("refresh the DHCHAP keys of %s: %w", subsystemNQN, err)
	}

	// The controllers that need a write, down ones first. Everything is read
	// before anything is written, so a controller that cannot be read fails
	// the refresh before it changed anything.
	var down, live []dueRekey
	for _, ctrl := range sub.Controllers {
		if keys.HostNQN != "" && ctrl.HostNQN != keys.HostNQN {
			continue
		}
		due, err := dueWrites(ctrl, keys)
		if err != nil {
			return nil, fmt.Errorf("refresh the DHCHAP keys of %s: controller %s: %w", subsystemNQN, ctrl.ID, err)
		}
		if len(due) == 0 {
			continue
		}
		state, err := r.state(ctrl)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// Removed since the subsystem was read.
			continue
		case err != nil:
			return nil, fmt.Errorf("refresh the DHCHAP keys of %s: controller %s: read the state: %w",
				subsystemNQN, ctrl.ID, err)
		case state == controllerLive:
			live = append(live, dueRekey{ctrl, due})
		case !finished(state):
			down = append(down, dueRekey{ctrl, due})
		}
	}

	var rekeyed []nvme.ControllerID
	var failures []error
	for i, p := range append(down, live...) {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		wrote, err := r.rekeyController(ctx, p)
		if wrote {
			rekeyed = append(rekeyed, p.ctrl.ID)
		}
		if err == nil {
			continue
		}
		failures = append(failures, fmt.Errorf("controller %s: %w", p.ctrl.ID, err))
		// A down path that could not be written takes nothing away from the
		// others. Anything that went wrong with a live one ends the refresh.
		if i >= len(down) || errors.Is(err, ErrRekeyedPathDown) || ctx.Err() != nil {
			break
		}
	}
	if err := errors.Join(failures...); err != nil {
		return rekeyed, fmt.Errorf("refresh the DHCHAP keys of %s: %w", subsystemNQN, err)
	}
	return rekeyed, nil
}

const (
	dhchapSecretAttr     = "dhchap_secret"
	dhchapCtrlSecretAttr = "dhchap_ctrl_secret"
	// dhchapNone is what the kernel reads back for a secret the controller was
	// connected without.
	dhchapNone = "none"
	// controllerLive is the kernel state of a controller that serves I/O.
	controllerLive = "live"
)

type attrWrite struct{ name, value string }

// dueRekey is a controller and the attributes it has to be written.
type dueRekey struct {
	ctrl nvme.Controller
	due  []attrWrite
}

// finished reports whether a controller in the kernel state state will never
// connect again, so that a key written into it would never be presented.
func finished(state string) bool {
	switch state {
	case "deleting", "deleting (no IO)", "dead":
		return true
	}
	return false
}

// rekeyController writes the keys p.ctrl does not hold yet, host secret first.
// A controller that is live right before the write is waited for until it is
// live again; one that is down is not, since its reconnect, not the write,
// authenticates it. It reports whether it wrote anything.
func (r Rekeyer) rekeyController(ctx context.Context, p dueRekey) (bool, error) {
	state, err := r.state(p.ctrl)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read the state: %w", err)
	case finished(state):
		return false, nil
	}
	write := r.write
	if write == nil {
		write = writeSysfs
	}
	wrote := false
	var writeErr error
	for _, w := range p.due {
		if err := write(filepath.Join(p.ctrl.SysfsPath, w.name), w.value); err != nil {
			writeErr = fmt.Errorf("write %s: %w", w.name, err)
			break
		}
		wrote = true
	}
	if !wrote || state != controllerLive {
		return wrote, writeErr
	}
	// Even a half-written pair started a re-authentication, so the path is
	// waited for either way.
	return true, errors.Join(writeErr, r.waitLive(ctx, p.ctrl))
}

// dueWrites is the attributes of ctrl that have to be written for it to hold
// keys, in the order they are written.
func dueWrites(ctrl nvme.Controller, keys DHCHAPKeys) ([]attrWrite, error) {
	var due []attrWrite
	for _, attr := range []attrWrite{
		{dhchapSecretAttr, keys.Secret},
		{dhchapCtrlSecretAttr, keys.CtrlSecret},
	} {
		if attr.value == "" {
			continue
		}
		held, err := sysfs.ReadAttr(ctrl.SysfsPath, attr.name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", attr.name, err)
		}
		if held == "" || held == dhchapNone || held == attr.value {
			continue
		}
		due = append(due, attr)
	}
	return due, nil
}

// waitLive waits until ctrl has stayed live for Settle, and fails with
// ErrRekeyedPathDown once LiveTimeout has passed without that or the
// controller is gone.
func (r Rekeyer) waitLive(ctx context.Context, ctrl nvme.Controller) error {
	timeout, settle, poll := r.pacing()
	deadline := time.Now().Add(timeout)
	var liveSince time.Time
	last := ""
	for {
		state, err := r.state(ctrl)
		now := time.Now()
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("removed after its rekey: %w", ErrRekeyedPathDown)
		case err == nil && state == controllerLive:
			if liveSince.IsZero() {
				liveSince = now
			}
			if now.Sub(liveSince) >= settle {
				return nil
			}
		default:
			liveSince = time.Time{}
			last = state
			if err != nil {
				last = err.Error()
			}
		}
		if now.After(deadline) {
			return fmt.Errorf("not live for %s within %s of its rekey (last seen: %s): %w",
				settle, timeout, last, ErrRekeyedPathDown)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the rekeyed path: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
}

func (r Rekeyer) pacing() (timeout, settle, poll time.Duration) {
	timeout, settle, poll = r.LiveTimeout, r.Settle, r.Poll
	if timeout <= 0 {
		timeout = DefaultRekeyLiveTimeout
	}
	if settle <= 0 {
		settle = DefaultRekeySettle
	}
	if poll <= 0 {
		poll = DefaultRekeyPoll
	}
	return timeout, settle, poll
}

func (r Rekeyer) state(ctrl nvme.Controller) (string, error) {
	if r.State != nil {
		return r.State(ctrl)
	}
	return sysfs.ReadAttr(ctrl.SysfsPath, "state")
}

// HoldsDHCHAPSecret reports whether ctrl was connected with a DH-HMAC-CHAP
// host secret, which is what makes it a controller RefreshDHCHAPKeys can
// rekey. The secret itself is read and dropped here, so a caller that only
// needs to know which subsystems are authenticated never handles it.
func HoldsDHCHAPSecret(ctrl nvme.Controller) bool {
	held := sysfs.String(ctrl.SysfsPath, dhchapSecretAttr)
	return held != "" && held != dhchapNone
}
