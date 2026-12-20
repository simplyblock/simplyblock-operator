// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package recoverykey is the recovery key of encrypted control-plane volumes
// (design-controlplane-storage.md §5.9.4): a second wrap of every volume key,
// with HPKE under an MLKEM768-X25519 public key whose private half the cluster
// does not hold, so a lost key-encryption key loses no volume.
//
// It imports the standard library only, because simplyblock-recovery, the
// tool an administrator runs outside the cluster, is built from it alone.
package recoverykey

import (
	"bytes"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	// recoveryInfo opens the HPKE info of every recovery copy, which goes on
	// with a zero byte and the volume's name.
	recoveryInfo = "simplyblock controlplane-storage recovery v1"

	// recoveryPublicKeyBytes is the length of an MLKEM768-X25519 public key.
	recoveryPublicKeyBytes = 1216
)

// The suite is HPKE base mode with MLKEM768-X25519, HKDF-SHA256, and
// AES-256-GCM.
func recoveryKEM() hpke.KEM   { return hpke.MLKEM768X25519() }
func recoveryKDF() hpke.KDF   { return hpke.HKDFSHA256() }
func recoveryAEAD() hpke.AEAD { return hpke.AES256GCM() }

// Wrap is a volume key sealed under a recovery key, as a volume's metadata
// file records it.
type Wrap struct {
	// KeyID names the recovery key the copy is sealed under.
	KeyID string `json:"keyID"`
	// Wrapped is the HPKE encapsulated key followed by the ciphertext.
	Wrapped []byte `json:"wrappedKey"`
}

// PublicKey is the public half of a recovery key.
type PublicKey struct {
	id  string
	pub hpke.PublicKey
}

// Parse parses a public recovery key from its base64 form, as Generate
// returns it.
func Parse(s string) (*PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("the recovery key is not base64: %w", err)
	}
	if len(raw) != recoveryPublicKeyBytes {
		return nil, fmt.Errorf("the recovery key is %d bytes, not the %d of an MLKEM768-X25519 public key",
			len(raw), recoveryPublicKeyBytes)
	}
	pub, err := recoveryKEM().NewPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("the recovery key is no MLKEM768-X25519 public key: %w", err)
	}
	// A key can parse and still seal nothing, such as one whose X25519 half
	// is a low-order point, which would fail every encrypted CreateVolume.
	if _, err := hpke.Seal(pub, recoveryKDF(), recoveryAEAD(), info(""), nil); err != nil {
		return nil, fmt.Errorf("the recovery key cannot seal: %w", err)
	}
	return &PublicKey{id: recoveryID(raw), pub: pub}, nil
}

// recoveryID is the first eight bytes of the SHA-256 of a public key, in
// hexadecimal.
func recoveryID(pub []byte) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// ID names the recovery key in a volume's metadata.
func (r *PublicKey) ID() string { return r.id }

// Seal seals the volume key of the named volume under the recovery key.
func (r *PublicKey) Seal(volume string, key []byte) (Wrap, error) {
	wrapped, err := hpke.Seal(r.pub, recoveryKDF(), recoveryAEAD(), info(volume), key)
	if err != nil {
		return Wrap{}, fmt.Errorf("seal the key of %s under recovery key %s: %w", volume, r.id, err)
	}
	return Wrap{KeyID: r.id, Wrapped: wrapped}, nil
}

// info binds a recovery copy to its volume.
func info(volume string) []byte {
	return append([]byte(recoveryInfo+"\x00"), volume...)
}

// Generate returns a new recovery key: its private half as the key
// file holds it, its public half as the ControlPlane takes it, both in
// base64, and its ID.
func Generate() (private, public, id string, err error) {
	k, err := recoveryKEM().GenerateKey()
	if err != nil {
		return "", "", "", err
	}
	seed, err := k.Bytes()
	if err != nil {
		return "", "", "", err
	}
	pub := k.PublicKey().Bytes()
	return base64.StdEncoding.EncodeToString(seed), base64.StdEncoding.EncodeToString(pub), recoveryID(pub), nil
}

// Open opens the recovery copy of the named volume with the private
// key, given as the key file holds it.
func Open(private []byte, volume string, w Wrap) ([]byte, error) {
	seed, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(private)))
	if err != nil {
		return nil, fmt.Errorf("the private recovery key is not base64: %w", err)
	}
	defer clear(seed)
	k, err := recoveryKEM().NewPrivateKey(seed)
	if err != nil {
		return nil, fmt.Errorf("the private recovery key is no MLKEM768-X25519 key: %w", err)
	}
	if id := recoveryID(k.PublicKey().Bytes()); id != w.KeyID {
		return nil, fmt.Errorf("the recovery copy of %s is under recovery key %s, and this private key is %s",
			volume, w.KeyID, id)
	}
	key, err := hpke.Open(k, recoveryKDF(), recoveryAEAD(), info(volume), w.Wrapped)
	if err != nil {
		return nil, fmt.Errorf("open the recovery copy of %s: %w", volume, err)
	}
	return key, nil
}

// metadata is the part of a volume's metadata file a recovery reads.
type metadata struct {
	Name     string `json:"name"`
	Recovery *Wrap  `json:"recovery,omitempty"`
}

// Recover opens the recovery copy a volume's metadata file holds, for a node
// whose cluster is gone.
func Recover(private, metadataFile []byte) ([]byte, error) {
	var m metadata
	if err := json.Unmarshal(metadataFile, &m); err != nil {
		return nil, fmt.Errorf("read the metadata file: %w", err)
	}
	if m.Recovery == nil {
		return nil, errors.New("the metadata file of " + m.Name + " holds no recovery copy")
	}
	return Open(private, m.Name, *m.Recovery)
}
