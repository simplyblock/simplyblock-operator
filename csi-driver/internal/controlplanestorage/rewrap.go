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
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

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
	recovered, from := false, ""
	wrapped, changed, err := ks.Rewrap(ctx, name, *m.Encryption)
	if status.Code(err) == codes.FailedPrecondition {
		cause := err
		if key, from = previousKey(ctx, ks, m); key == nil && m.Recovery != nil {
			if key, err = d.recoverKey(ctx, name, m, cause, secret); err != nil {
				return false, err
			}
			recovered = true
		}
		if key != nil {
			if wrapped, err = ks.Wrap(ctx, name, key); err != nil {
				return false, err
			}
			changed = true
		}
	}
	if err != nil {
		return false, err
	}
	previous, err := keptWraps(ctx, ks, m, wrapped)
	if err != nil {
		return false, err
	}
	pruned := !slices.EqualFunc(previous, m.Previous, sameKEK)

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
	if !changed && !reseal && !pruned {
		return false, nil
	}
	m.Encryption, m.Previous = &wrapped, previous
	if err := d.writeMeta(m); err != nil {
		return false, err
	}
	switch {
	case d.deps.Event == nil:
	case recovered:
		d.deps.Event(recoveredReason, fmt.Sprintf(
			"Recovered the key of control-plane volume %s from its recovery copy, now wrapped under key-encryption key %s",
			name, wrapped.KeyID))
	case changed || reseal:
		d.deps.Event(rewrappedReason, rewrappedMessage(name, wrapped, m.Recovery, from))
	default:
		klog.Infof("dropped the wraps of volume %s under key-encryption keys its store no longer holds", name)
	}
	return true, nil
}

// keptWraps returns the volume's wraps other than current whose KEK the
// store still holds, newest first: the wrap current replaces, then the
// previous ones. A wrap is dropped only once the store answers that its KEK
// is gone, never on an error.
func keptWraps(ctx context.Context, ks KeyStore, m volumeMeta, current WrappedKey) ([]WrappedKey, error) {
	seen := []WrappedKey{current}
	var kept []WrappedKey
	for _, w := range append([]WrappedKey{*m.Encryption}, m.Previous...) {
		if slices.ContainsFunc(seen, func(s WrappedKey) bool { return sameKEK(s, w) }) {
			continue
		}
		seen = append(seen, w)
		held, err := ks.Holds(ctx, w)
		if err != nil {
			return nil, err
		}
		if held {
			kept = append(kept, w)
		}
	}
	return kept, nil
}

// sameKEK reports whether two wraps are under the same key-encryption key.
func sameKEK(a, b WrappedKey) bool { return a.KeyStore == b.KeyStore && a.KeyID == b.KeyID }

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

func rewrappedMessage(name string, wrapped WrappedKey, recovery *recoverykey.Wrap, from string) string {
	msg := fmt.Sprintf("Wrapped the key of control-plane volume %s under key-encryption key %s", name, wrapped.KeyID)
	if recovery != nil {
		msg += " and recovery key " + recovery.KeyID
	}
	if from != "" {
		msg += ". Its wrap under the current key-encryption key did not open, because that key is gone " +
			"or no longer active, and the key was opened from its previous wrap under " + from
	}
	return msg
}
