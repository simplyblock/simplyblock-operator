// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The rewrap pass (design-controlplane-storage.md §5.9.5): every encrypted
// volume's key is moved under its store's newest key-encryption key and the
// configured recovery key, and recovered from its recovery copy when its
// key-encryption key is lost. Only metadata files change: the volume key,
// which is the LUKS2 passphrase, stays the same.

package controlplanestorage

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/simplyblock/csi-driver/internal/recoverykey"
)

const (
	// rewrappedReason is the reason of the event on the node's Node object
	// for each volume whose key the pass wrapped again.
	rewrappedReason = "ControlPlaneVolumeKeyRewrapped"
	// recoveredReason is the reason of the event for each volume whose key
	// the pass recovered from its recovery copy.
	recoveredReason = "ControlPlaneVolumeKeyRecovered"
)

// recoverySecret reads the private recovery key at most once per pass, and
// only when a volume needs it.
type recoverySecret struct {
	read    func(context.Context) ([]byte, error)
	done    bool
	private []byte
	err     error
}

func (r *recoverySecret) get(ctx context.Context) ([]byte, error) {
	if !r.done && r.read != nil {
		r.private, r.err = r.read(ctx)
		r.done = true
	}
	return r.private, r.err
}

// Rewrap runs one rewrap pass over the encrypted volumes under the root and
// returns the names of those whose metadata it rewrote. A volume it cannot
// rewrap is reported in the error and does not stop the pass.
func (d *Driver) Rewrap(ctx context.Context) ([]string, error) {
	if len(d.deps.KeyStores) == 0 {
		return nil, nil
	}
	metas, err := d.listMeta()
	if err != nil {
		return nil, err
	}
	secret := &recoverySecret{read: d.deps.RecoveryPrivateKey}
	// The private key is held for this pass only.
	defer func() { clear(secret.private) }()
	var changed []string
	var errs []error
	for _, m := range metas {
		if m.Encryption == nil {
			continue
		}
		ok, err := d.rewrapOne(ctx, m.Name, secret)
		if err != nil {
			errs = append(errs, fmt.Errorf("volume %s: %w", m.Name, err))
			continue
		}
		if ok {
			changed = append(changed, m.Name)
		}
	}
	return changed, errors.Join(errs...)
}

// rewrapOne brings one volume's wraps up to date under the lock every create
// and delete holds, and reports whether it rewrote the metadata file.
func (d *Driver) rewrapOne(ctx context.Context, name string, secret *recoverySecret) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	m, found, err := d.readMeta(name)
	if err != nil || !found || m.Encryption == nil {
		return false, err // deleted since the listing
	}
	ks := d.keyStore(m.Encryption.KeyStore)
	if ks == nil {
		return false, status.Errorf(codes.FailedPrecondition,
			"volume %s was wrapped by key store %q, which this plugin does not run", name, m.Encryption.KeyStore)
	}

	var key []byte
	defer func() { clear(key) }()
	recovered := false
	wrapped, changed, err := ks.Rewrap(ctx, name, *m.Encryption)
	if status.Code(err) == codes.FailedPrecondition && m.Recovery != nil {
		if key, err = d.recoverKey(ctx, name, m, err, secret); err != nil {
			return false, err
		}
		if wrapped, err = ks.Wrap(ctx, name, key); err != nil {
			return false, err
		}
		changed, recovered = true, true
	}
	if err != nil {
		return false, err
	}

	r := d.deps.Recovery
	reseal := r != nil && (m.Recovery == nil || m.Recovery.KeyID != r.ID())
	if reseal {
		if key == nil {
			if key, err = ks.Key(ctx, name, wrapped); err != nil {
				return false, err
			}
		}
		sealed, err := r.Seal(name, key)
		if err != nil {
			return false, err
		}
		m.Recovery = &sealed
	}
	if !changed && !reseal {
		return false, nil
	}
	m.Encryption = &wrapped
	if err := d.writeMeta(m); err != nil {
		return false, err
	}
	if d.deps.Event != nil {
		if recovered {
			d.deps.Event(recoveredReason, fmt.Sprintf(
				"Recovered the key of control-plane volume %s from its recovery copy, now wrapped under key-encryption key %s",
				name, wrapped.KeyID))
		} else {
			d.deps.Event(rewrappedReason, rewrappedMessage(name, wrapped, m.Recovery))
		}
	}
	return true, nil
}

// recoverKey opens a volume's recovery copy with the private key of the
// recovery Secret. cause is why its key store could not produce the key.
func (d *Driver) recoverKey(
	ctx context.Context, name string, m volumeMeta, cause error, secret *recoverySecret,
) ([]byte, error) {
	private, err := secret.get(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read the recovery Secret: %v", err)
	}
	if private == nil {
		return nil, fmt.Errorf("%w, and no recovery Secret holds the private recovery key %s",
			cause, m.Recovery.KeyID)
	}
	return recoverykey.Open(private, name, *m.Recovery)
}

func rewrappedMessage(name string, wrapped WrappedKey, recovery *recoverykey.Wrap) string {
	msg := fmt.Sprintf("Wrapped the key of control-plane volume %s under key-encryption key %s", name, wrapped.KeyID)
	if recovery != nil {
		msg += " and recovery key " + recovery.KeyID
	}
	return msg
}
