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
	"path/filepath"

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

// RefreshDHCHAPKeys gives every controller of the subsystem subsystemNQN the
// keys, and returns the controllers it wrote to.
//
// A rotation switches the target first, and SPDK holds one key per host, so
// from then on the target accepts only the new key. A controller that is
// already connected stays connected, but its next authentication, the
// reconnect after a path flap included, presents the key it was connected with
// and fails until ctrl_loss_tmo removes it. Writing the controller's
// dhchap_secret and dhchap_ctrl_secret attributes replaces the key in the
// controller's options, which is what a reconnect presents, and the kernel
// re-authenticates the live controller with it at once.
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
// The host secret is written before the controller secret. Each write starts a
// re-authentication, so the one the first write starts runs with one new key
// and one old one and may fail. The kernel only logs that and keeps the
// controller, and the second write starts the one that counts.
//
// A subsystem that is not attached has nothing to rekey and is not an error. A
// controller that could not be read or written is, and the error names the
// controller and the attribute, never a value: writeSysfs renders the path it
// wrote to and not what it wrote.
func RefreshDHCHAPKeys(
	ctx context.Context,
	subs nvme.SubsystemResolver,
	subsystemNQN string,
	keys DHCHAPKeys,
) ([]nvme.ControllerID, error) {
	return refreshDHCHAPKeys(ctx, subs, subsystemNQN, keys, writeSysfs)
}

const (
	dhchapSecretAttr     = "dhchap_secret"
	dhchapCtrlSecretAttr = "dhchap_ctrl_secret"
	// dhchapNone is what the kernel reads back for a secret the controller was
	// connected without.
	dhchapNone = "none"
)

func refreshDHCHAPKeys(
	ctx context.Context,
	subs nvme.SubsystemResolver,
	subsystemNQN string,
	keys DHCHAPKeys,
	write func(path, val string) error,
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

	var rekeyed []nvme.ControllerID
	var failures []error
	for _, ctrl := range sub.Controllers {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if keys.HostNQN != "" && ctrl.HostNQN != keys.HostNQN {
			continue
		}
		wrote, err := rekeyController(ctrl, keys, write)
		if err != nil {
			failures = append(failures, fmt.Errorf("controller %s: %w", ctrl.ID, err))
		}
		if wrote {
			rekeyed = append(rekeyed, ctrl.ID)
		}
	}
	if len(failures) > 0 {
		return rekeyed, fmt.Errorf("refresh the DHCHAP keys of %s: %w", subsystemNQN, errors.Join(failures...))
	}
	return rekeyed, nil
}

// rekeyController writes the keys ctrl does not hold yet, host secret first,
// and reports whether it wrote anything.
func rekeyController(ctrl nvme.Controller, keys DHCHAPKeys, write func(path, val string) error) (bool, error) {
	wrote := false
	for _, attr := range []struct{ name, value string }{
		{dhchapSecretAttr, keys.Secret},
		{dhchapCtrlSecretAttr, keys.CtrlSecret},
	} {
		if attr.value == "" {
			continue
		}
		held, err := sysfs.ReadAttr(ctrl.SysfsPath, attr.name)
		if err != nil {
			return wrote, fmt.Errorf("read %s: %w", attr.name, err)
		}
		if held == "" || held == dhchapNone || held == attr.value {
			continue
		}
		if err := write(filepath.Join(ctrl.SysfsPath, attr.name), attr.value); err != nil {
			return wrote, fmt.Errorf("write %s: %w", attr.name, err)
		}
		wrote = true
	}
	return wrote, nil
}

// HoldsDHCHAPSecret reports whether ctrl was connected with a DH-HMAC-CHAP
// host secret, which is what makes it a controller RefreshDHCHAPKeys can
// rekey. The secret itself is read and dropped here, so a caller that only
// needs to know which subsystems are authenticated never handles it.
func HoldsDHCHAPSecret(ctrl nvme.Controller) bool {
	held := sysfs.String(ctrl.SysfsPath, dhchapSecretAttr)
	return held != "" && held != dhchapNone
}
