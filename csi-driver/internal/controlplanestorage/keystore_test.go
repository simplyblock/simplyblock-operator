// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Secret key store against a scripted Secret source. Scenarios U-163 to
// U-169, U-179, U-199, U-200, and U-207 of test-plan-controlplane-storage.md.

package controlplanestorage

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// secretSource stands for the KEK Secret's data as the API server returns it.
type secretSource struct {
	data  map[string][]byte
	err   error
	reads int
}

func (s *secretSource) read(context.Context) (map[string][]byte, error) {
	s.reads++
	if s.err != nil {
		return nil, s.err
	}
	return maps.Clone(s.data), nil
}

const (
	kekV1 = "1-9f3c2a7d"
	kekV2 = "2-0b44e1c9"
)

func kekOf(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func newSecretStore(data map[string][]byte) (*SecretKeyStore, *secretSource) {
	src := &secretSource{data: data}
	return NewSecretKeyStore(src.read), src
}

func codeOf(err error) codes.Code { return status.Code(err) }

// U-163.
func TestSecretKeyStoreRoundTrip(t *testing.T) {
	ks, _ := newSecretStore(map[string][]byte{kekV1: kekOf(1)})
	ctx := context.Background()
	key, wrapped, err := ks.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	if len(key) != 64 {
		t.Fatalf("key is %d bytes, want 64", len(key))
	}
	if wrapped.KeyStore != SecretKeyStoreName || wrapped.KeyID != kekV1 {
		t.Fatalf("wrapped names %s/%s, want %s/%s", wrapped.KeyStore, wrapped.KeyID, SecretKeyStoreName, kekV1)
	}
	if bytes.Contains(wrapped.Wrapped, key) {
		t.Fatal("the wrapped key carries the key in plain form")
	}
	got, err := ks.Key(ctx, "pvc-a", wrapped)
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	if !bytes.Equal(got, key) {
		t.Fatal("the unwrapped key differs from the key NewKey returned")
	}
	other, _, err := ks.NewKey(ctx, "pvc-a")
	if err != nil || bytes.Equal(other, key) {
		t.Fatalf("a second NewKey returned the same key (err %v)", err)
	}
}

// U-164.
func TestSecretKeyStoreBindsTheKeyToItsVolume(t *testing.T) {
	ks, _ := newSecretStore(map[string][]byte{kekV1: kekOf(1)})
	ctx := context.Background()
	_, wrapped, err := ks.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ks.Key(ctx, "pvc-b", wrapped); codeOf(err) != codes.FailedPrecondition {
		t.Fatalf("Key for another volume = %v, want FailedPrecondition", err)
	}
}

// U-165.
func TestSecretKeyStoreWrapsUnderTheNewestKEK(t *testing.T) {
	ks, src := newSecretStore(map[string][]byte{kekV1: kekOf(1)})
	ctx := context.Background()
	old, oldWrapped, err := ks.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	src.data[kekV2] = kekOf(2)
	_, wrapped, err := ks.NewKey(ctx, "pvc-b")
	if err != nil {
		t.Fatal(err)
	}
	if wrapped.KeyID != kekV2 {
		t.Fatalf("wrapped under %s, want the newest KEK %s", wrapped.KeyID, kekV2)
	}
	got, err := ks.Key(ctx, "pvc-a", oldWrapped)
	if err != nil || !bytes.Equal(got, old) {
		t.Fatalf("a key wrapped under version 1 no longer unwraps: %v", err)
	}
}

// U-166.
func TestSecretKeyStoreRereadsForAnUnknownKeyID(t *testing.T) {
	ks, src := newSecretStore(map[string][]byte{kekV1: kekOf(1)})
	ctx := context.Background()
	if _, _, err := ks.NewKey(ctx, "pvc-a"); err != nil {
		t.Fatal(err)
	}
	// Another plugin wrapped a key under a KEK this store has never read.
	other, _ := newSecretStore(map[string][]byte{kekV2: kekOf(2)})
	key, wrapped, err := other.NewKey(ctx, "pvc-b")
	if err != nil {
		t.Fatal(err)
	}

	reads := src.reads
	_, err = ks.Key(ctx, "pvc-b", wrapped)
	if codeOf(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), kekV2) {
		t.Fatalf("Key = %v, want FailedPrecondition naming %s", err, kekV2)
	}
	if src.reads != reads+1 {
		t.Fatalf("the Secret was read %d more times, want 1", src.reads-reads)
	}

	// The rotation reaches the Secret: the next Key reads it and unwraps.
	src.data[kekV2] = kekOf(2)
	got, err := ks.Key(ctx, "pvc-b", wrapped)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("Key after the Secret gained %s = %v", kekV2, err)
	}
}

// U-167.
func TestSecretKeyStoreServesFromMemory(t *testing.T) {
	ks, src := newSecretStore(map[string][]byte{kekV1: kekOf(1)})
	ctx := context.Background()
	key, wrapped, err := ks.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	src.err = errors.New("dial tcp 10.96.0.1:443: connect: connection refused")
	got, err := ks.Key(ctx, "pvc-a", wrapped)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("Key with the API server unreachable = %v, want the cached KEK to serve", err)
	}
}

// U-168.
func TestSecretKeyStoreRefusesABadSecret(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string][]byte
		err  error
		code codes.Code
	}{
		{"missing", nil, status.Error(codes.NotFound, `secrets "simplyblock-controlplane-storage-kek" not found`),
			codes.Unavailable},
		{"empty", map[string][]byte{}, nil, codes.FailedPrecondition},
		{"short KEK", map[string][]byte{kekV1: kekOf(1)[:16]}, nil, codes.FailedPrecondition},
		{"ID without a version", map[string][]byte{"9f3c2a7d": kekOf(1)}, nil, codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &secretSource{data: tc.data, err: tc.err}
			key, _, err := NewSecretKeyStore(src.read).NewKey(context.Background(), "pvc-a")
			if codeOf(err) != tc.code {
				t.Fatalf("NewKey = %v, want %s", err, tc.code)
			}
			if key != nil {
				t.Fatal("NewKey returned a key with its error")
			}
		})
	}
}

// U-169.
func TestSecretKeyStoreRefusesATamperedKey(t *testing.T) {
	ks, _ := newSecretStore(map[string][]byte{kekV1: kekOf(1)})
	ctx := context.Background()
	_, wrapped, err := ks.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	wrapped.Wrapped[len(wrapped.Wrapped)-1] ^= 1
	if _, err := ks.Key(ctx, "pvc-a", wrapped); codeOf(err) != codes.FailedPrecondition {
		t.Fatalf("Key of a tampered key = %v, want FailedPrecondition", err)
	}
}

// U-179: an entry that is not a KEK beside a valid one is skipped, and the
// valid one still serves.
func TestSecretKeyStoreSkipsAMalformedEntry(t *testing.T) {
	ks, _ := newSecretStore(map[string][]byte{
		kekV1: kekOf(1), "notes": []byte("rotated by hand"), "2-0b44e1c9": kekOf(2)[:16],
	})
	ctx := context.Background()
	key, wrapped, err := ks.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatalf("NewKey beside malformed entries: %v", err)
	}
	if wrapped.KeyID != kekV1 {
		t.Fatalf("wrapped under %s, want the one valid KEK %s", wrapped.KeyID, kekV1)
	}
	if got, err := ks.Key(ctx, "pvc-a", wrapped); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("Key: %v", err)
	}
	wrapped.KeyID = "2-0b44e1c9"
	if _, err := ks.Key(ctx, "pvc-a", wrapped); codeOf(err) != codes.FailedPrecondition {
		t.Fatalf("Key under the malformed entry = %v, want FailedPrecondition", err)
	}
}

// U-199: Rewrap moves a key under the newest KEK, and reports an unchanged
// key once it is there.
func TestSecretKeyStoreRewrapsUnderTheNewestKEK(t *testing.T) {
	ks, src := newSecretStore(map[string][]byte{kekV1: kekOf(1)})
	ctx := context.Background()
	key, w1, err := ks.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	src.data[kekV2] = kekOf(2)
	w2, changed, err := ks.Rewrap(ctx, "pvc-a", w1)
	if err != nil || !changed || w2.KeyID != kekV2 {
		t.Fatalf("Rewrap = %s, %v, %v, want a change to %s", w2.KeyID, changed, err, kekV2)
	}
	if got, err := ks.Key(ctx, "pvc-a", w2); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("the rewrapped key opens to another key (%v)", err)
	}
	w3, changed, err := ks.Rewrap(ctx, "pvc-a", w2)
	if err != nil || changed || !bytes.Equal(w3.Wrapped, w2.Wrapped) {
		t.Fatalf("a second Rewrap changed %v (%v)", changed, err)
	}
}

// U-200: Wrap wraps a key the store did not create under the newest KEK,
// bound to its volume.
func TestSecretKeyStoreWrapsAnOutsideKey(t *testing.T) {
	ks, _ := newSecretStore(map[string][]byte{kekV1: kekOf(1), kekV2: kekOf(2)})
	ctx := context.Background()
	w, err := ks.Wrap(ctx, "pvc-a", volumeKey())
	if err != nil || w.KeyID != kekV2 {
		t.Fatalf("Wrap = %s, %v, want %s", w.KeyID, err, kekV2)
	}
	if got, err := ks.Key(ctx, "pvc-a", w); err != nil || !bytes.Equal(got, volumeKey()) {
		t.Fatalf("Key = %v, want the wrapped key", err)
	}
	if _, err := ks.Key(ctx, "pvc-b", w); err == nil {
		t.Fatal("a key wrapped for pvc-a opened as pvc-b")
	}
}

// volumeKey is a volume key a test wraps.
func volumeKey() []byte { return bytes.Repeat([]byte{0x5a, 0xa5}, 32) }

// U-207.
func TestSecretKeyStoreHoldsOnlyTheKEKsOfItsSecret(t *testing.T) {
	ks, src := newSecretStore(map[string][]byte{kekV1: kekOf(1), "2-0000000x": kekOf(2)})
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		wrapped WrappedKey
		want    bool
	}{
		{"a KEK in the Secret", WrappedKey{KeyStore: SecretKeyStoreName, KeyID: kekV1}, true},
		{"a KEK not in the Secret", WrappedKey{KeyStore: SecretKeyStoreName, KeyID: kekV2}, false},
		{"a malformed entry, which may be repaired", WrappedKey{KeyStore: SecretKeyStoreName, KeyID: "2-0000000x"}, true},
		{"another store's key, which this store cannot judge", WrappedKey{KeyStore: fakeStore, KeyID: kekV1}, true},
	} {
		if got, err := ks.Holds(ctx, tc.wrapped); err != nil || got != tc.want {
			t.Errorf("%s: Holds = %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
	src.err = errors.New("connection refused")
	if _, err := ks.Holds(ctx, WrappedKey{KeyStore: SecretKeyStoreName, KeyID: kekV1}); err == nil {
		t.Error("Holds answered without the Secret")
	}
}
