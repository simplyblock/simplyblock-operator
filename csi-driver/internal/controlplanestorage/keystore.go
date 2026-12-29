// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The key store of encrypted volumes, and its Secret implementation
// (design-controlplane-storage.md §5.9.3). Every volume key is wrapped by a
// key-encryption key the store holds, so a key management service is a
// second KeyStore and not a change to the volume lifecycle.

package controlplanestorage

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"regexp"
	"strconv"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
)

const (
	// SecretKeyStoreName is the --key-store value of the Secret store.
	SecretKeyStoreName = "Secret"

	// volumeKeyBytes is the length of a volume key, the LUKS2 passphrase.
	volumeKeyBytes = 64

	// kekBytes is the length of a KEK of the Secret store: an AES-256 key.
	kekBytes = 32
)

// kekID is the form of a KEK's ID in the Secret: its version, a hyphen, and
// eight random hexadecimal digits that tell it apart from a KEK created again
// under the same version.
var kekID = regexp.MustCompile(`^([1-9][0-9]*)-[0-9a-f]{8}$`)

// WrappedKey is a volume key as its key store wrapped it.
type WrappedKey struct {
	// KeyStore names the store that wrapped the key, which is the store that
	// unwraps it.
	KeyStore string `json:"keyStore"`
	// KeyID names the key-encryption key inside that store.
	KeyID string `json:"keyID"`
	// Wrapped is the store's ciphertext.
	Wrapped []byte `json:"wrappedKey"`
}

// KeyStore creates and returns the keys of encrypted volumes. Its errors carry
// a gRPC status: Unavailable when the store cannot be reached, which the
// kubelet retries, and FailedPrecondition when the key cannot be produced from
// what the store holds.
type KeyStore interface {
	// Name is the value of --key-store that selects the store.
	Name() string
	// NewKey returns a new volume key for the named volume, and the same key
	// wrapped for the metadata file.
	NewKey(ctx context.Context, volume string) (key []byte, wrapped WrappedKey, err error)
	// Key unwraps the volume key of the named volume. A key wrapped for
	// another volume is refused.
	Key(ctx context.Context, volume string, wrapped WrappedKey) ([]byte, error)
	// Wrap wraps a volume key the store did not create, recovered from its
	// recovery copy, under the store's newest key-encryption key.
	Wrap(ctx context.Context, volume string, key []byte) (WrappedKey, error)
	// Rewrap returns the volume key wrapped under the store's newest
	// key-encryption key, and false when it already is.
	Rewrap(ctx context.Context, volume string, wrapped WrappedKey) (WrappedKey, bool, error)
	// Holds reports whether the store still holds the key-encryption key a
	// volume key is wrapped under.
	Holds(ctx context.Context, wrapped WrappedKey) (bool, error)
}

// SecretKeyStore wraps volume keys with AES-256-GCM under the KEKs of one
// Secret, binding each to its volume's name as associated data.
type SecretKeyStore struct {
	read func(context.Context) (map[string][]byte, error)

	mu   sync.Mutex
	keks map[string][]byte
}

// NewSecretKeyStore returns a store that reads the Secret's data through
// read.
func NewSecretKeyStore(read func(context.Context) (map[string][]byte, error)) *SecretKeyStore {
	return &SecretKeyStore{read: read}
}

// Name is SecretKeyStoreName.
func (*SecretKeyStore) Name() string { return SecretKeyStoreName }

// NewKey reads the Secret, so a KEK added for rotation is used from the next
// volume on, and wraps a new key under the KEK with the highest version.
func (s *SecretKeyStore) NewKey(ctx context.Context, volume string) ([]byte, WrappedKey, error) {
	keks, err := s.load(ctx)
	if err != nil {
		return nil, WrappedKey{}, err
	}
	key := make([]byte, volumeKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, WrappedKey{}, status.Errorf(codes.Internal, "draw a volume key: %v", err)
	}
	wrapped, err := seal(keks, newest(keks), volume, key)
	if err != nil {
		return nil, WrappedKey{}, err
	}
	return key, wrapped, nil
}

// Wrap reads the Secret and wraps a key under the KEK with the highest
// version.
func (s *SecretKeyStore) Wrap(ctx context.Context, volume string, key []byte) (WrappedKey, error) {
	keks, err := s.load(ctx)
	if err != nil {
		return WrappedKey{}, err
	}
	return seal(keks, newest(keks), volume, key)
}

// Rewrap reads the Secret and, when the key is wrapped under another KEK than
// the one with the highest version, opens it and wraps it under that one.
func (s *SecretKeyStore) Rewrap(ctx context.Context, volume string, wrapped WrappedKey) (WrappedKey, bool, error) {
	keks, err := s.load(ctx)
	if err != nil {
		return WrappedKey{}, false, err
	}
	id := newest(keks)
	if wrapped.KeyStore == SecretKeyStoreName && wrapped.KeyID == id {
		return wrapped, false, nil
	}
	key, err := s.Key(ctx, volume, wrapped)
	if err != nil {
		return WrappedKey{}, false, err
	}
	defer clear(key)
	rewrapped, err := seal(keks, id, volume, key)
	return rewrapped, err == nil, err
}

// Holds reads the Secret and reports whether it has an entry under the key ID
// of the wrap, valid or not: an entry that does not load may be repaired. A
// wrap of another store is reported as held, because this one cannot judge it.
func (s *SecretKeyStore) Holds(ctx context.Context, wrapped WrappedKey) (bool, error) {
	if wrapped.KeyStore != SecretKeyStoreName {
		return true, nil
	}
	data, err := s.read(ctx)
	if err != nil {
		return false, status.Errorf(codes.Unavailable, "read the key-encryption key Secret: %v", err)
	}
	_, ok := data[wrapped.KeyID]
	return ok, nil
}

// newest is the ID of the KEK with the highest version, the larger ID when two
// share a version.
func newest(keks map[string][]byte) string {
	id, version := "", 0
	for candidate := range keks {
		v, _ := strconv.Atoi(kekID.FindStringSubmatch(candidate)[1])
		if v > version || (v == version && candidate > id) {
			id, version = candidate, v
		}
	}
	return id
}

// seal wraps key with AES-256-GCM under the KEK id, with a random nonce and
// the volume's name as associated data.
func seal(keks map[string][]byte, id, volume string, key []byte) (WrappedKey, error) {
	aead, err := gcm(keks[id])
	if err != nil {
		return WrappedKey{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return WrappedKey{}, status.Errorf(codes.Internal, "draw a nonce: %v", err)
	}
	return WrappedKey{
		KeyStore: SecretKeyStoreName,
		KeyID:    id,
		Wrapped:  aead.Seal(nonce, nonce, key, []byte(volume)),
	}, nil
}

// Key unwraps a volume key with the KEK its ID names, from memory when the
// store holds it and from the Secret when it does not.
func (s *SecretKeyStore) Key(ctx context.Context, volume string, wrapped WrappedKey) ([]byte, error) {
	if wrapped.KeyStore != SecretKeyStoreName {
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %s was wrapped by key store %q, not %s", volume, wrapped.KeyStore, SecretKeyStoreName)
	}
	kek, ok := s.cached(wrapped.KeyID)
	if !ok {
		keks, err := s.load(ctx)
		if err != nil {
			return nil, err
		}
		if kek, ok = keks[wrapped.KeyID]; !ok {
			return nil, status.Errorf(codes.FailedPrecondition,
				"the key-encryption key %s of volume %s is not in the Secret: restore the Secret from backup",
				wrapped.KeyID, volume)
		}
	}
	aead, err := gcm(kek)
	if err != nil {
		return nil, err
	}
	if len(wrapped.Wrapped) < aead.NonceSize() {
		return nil, status.Errorf(codes.FailedPrecondition, "the wrapped key of volume %s is truncated", volume)
	}
	nonce, sealed := wrapped.Wrapped[:aead.NonceSize()], wrapped.Wrapped[aead.NonceSize():]
	key, err := aead.Open(nil, nonce, sealed, []byte(volume))
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"the wrapped key of volume %s does not open under %s: %v", volume, wrapped.KeyID, err)
	}
	return key, nil
}

func (s *SecretKeyStore) cached(id string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kek, ok := s.keks[id]
	return kek, ok
}

// load reads the Secret, checks every KEK in it, and keeps them in memory.
func (s *SecretKeyStore) load(ctx context.Context) (map[string][]byte, error) {
	data, err := s.read(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read the key-encryption key Secret: %v", err)
	}
	// An entry that is not a KEK is skipped rather than refused, so one bad
	// entry added by hand cannot stop every volume from staging.
	keks := map[string][]byte{}
	for id, kek := range data {
		switch {
		case !kekID.MatchString(id):
			klog.Warningf("the key-encryption key Secret holds %q, "+
				"which is no <version>-<8 hex digits> ID, and it is ignored", id)
		case len(kek) != kekBytes:
			klog.Warningf("the key-encryption key %s is %d bytes, not %d, and it is ignored", id, len(kek), kekBytes)
		default:
			keks[id] = kek
		}
	}
	if len(keks) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "the key-encryption key Secret holds no valid key")
	}
	s.mu.Lock()
	s.keks = keks
	s.mu.Unlock()
	return keks, nil
}

func gcm(kek []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "the key-encryption key: %v", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "AES-GCM: %v", err)
	}
	return aead, nil
}

// Crypt is the part of atlas-lib/luks the driver uses, so tests replace it.
type Crypt interface {
	// Format writes a LUKS2 header that key opens.
	Format(ctx context.Context, device string, key []byte) error
	// Open opens device's container as the mapping name.
	Open(ctx context.Context, device, name string, key []byte) error
	// Close closes the mapping name, and succeeds when it is not open.
	Close(ctx context.Context, name string) error
	// IsOpen reports whether the mapping name exists.
	IsOpen(name string) (bool, error)
	// MapperPath is the node of the mapping name.
	MapperPath(name string) string
}
