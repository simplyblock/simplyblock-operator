// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The recovery key's sealing, opening, and parsing, and the offline recovery
// of a volume key from its metadata file. Scenarios U-184 to U-188 of
// test-plan-controlplane-storage.md.

package controlplanestorage

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"
)

// recoveryPair generates a recovery key and returns its private half as the
// key file holds it and its parsed public half.
func recoveryPair(t *testing.T) ([]byte, *RecoveryKey) {
	t.Helper()
	private, public, _, err := GenerateRecoveryKey()
	if err != nil {
		t.Fatalf("GenerateRecoveryKey: %v", err)
	}
	r, err := ParseRecoveryKey(public)
	if err != nil {
		t.Fatalf("ParseRecoveryKey: %v", err)
	}
	return []byte(private), r
}

func volumeKey() []byte { return bytes.Repeat([]byte{0x5a, 0xa5}, 32) }

// U-184.
func TestRecoveryKeyRoundTrip(t *testing.T) {
	private, public, id, err := GenerateRecoveryKey()
	if err != nil {
		t.Fatalf("GenerateRecoveryKey: %v", err)
	}
	r, err := ParseRecoveryKey(public)
	if err != nil {
		t.Fatalf("ParseRecoveryKey: %v", err)
	}
	raw, _ := base64.StdEncoding.DecodeString(public)
	sum := sha256.Sum256(raw)
	if want := hex.EncodeToString(sum[:8]); r.ID() != want || id != want {
		t.Fatalf("IDs %s and %s, want %s", r.ID(), id, want)
	}
	if len(raw) != 1216 {
		t.Fatalf("public key is %d bytes, want 1216", len(raw))
	}
	w, err := r.Seal("pvc-a", volumeKey())
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if w.KeyID != r.ID() || bytes.Contains(w.Wrapped, volumeKey()) {
		t.Fatalf("copy names %s or carries the key in plain form", w.KeyID)
	}
	key, err := OpenRecovery([]byte(private+"\n"), "pvc-a", w)
	if err != nil || !bytes.Equal(key, volumeKey()) {
		t.Fatalf("OpenRecovery = %v, want the sealed key", err)
	}
}

// U-185.
func TestARecoveryCopyOpensForItsVolumeAndKeyOnly(t *testing.T) {
	private, r := recoveryPair(t)
	other, _ := recoveryPair(t)
	w, err := r.Seal("pvc-a", volumeKey())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRecovery(private, "pvc-b", w); err == nil {
		t.Fatal("a copy sealed for pvc-a opened as pvc-b")
	}
	if _, err := OpenRecovery(other, "pvc-a", w); err == nil {
		t.Fatal("a copy opened with another private key")
	}
}

// U-186.
func TestParseRecoveryKeyRefusesWhatIsNoKey(t *testing.T) {
	for name, value := range map[string]string{
		"empty":       "",
		"not base64":  "not base64!",
		"too short":   base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"one too few": base64.StdEncoding.EncodeToString(make([]byte, 1215)),
	} {
		if _, err := ParseRecoveryKey(value); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

// U-187 and U-188: the offline command's core prints the key of a metadata
// file's recovery copy, and refuses a file without one and another key.
func TestRecoverVolumeKeyFromAMetadataFile(t *testing.T) {
	private, r := recoveryPair(t)
	w, err := r.Seal("pvc-a", volumeKey())
	if err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(volumeMeta{Name: "pvc-a", Size: gib, Backing: BackingLoopFile,
		Encryption: &WrappedKey{KeyStore: SecretKeyStoreName, KeyID: kekV1, Wrapped: []byte{1}}, Recovery: &w})
	key, err := RecoverVolumeKey(private, meta)
	if err != nil || !bytes.Equal(key, volumeKey()) {
		t.Fatalf("RecoverVolumeKey = %v, want the sealed key", err)
	}

	other, _ := recoveryPair(t)
	if _, err := RecoverVolumeKey(other, meta); err == nil {
		t.Fatal("another private key recovered the key")
	}
	plain, _ := json.Marshal(volumeMeta{Name: "pvc-a", Size: gib, Backing: BackingLoopFile})
	if _, err := RecoverVolumeKey(private, plain); err == nil {
		t.Fatal("a metadata file without a recovery copy recovered a key")
	}
}
