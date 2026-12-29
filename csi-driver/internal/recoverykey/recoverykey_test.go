// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The recovery key's sealing, opening, and parsing, and the offline recovery
// of a volume key from its metadata file. Scenarios U-184 to U-188 of
// test-plan-controlplane-storage.md.

package recoverykey

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"
)

// pair generates a recovery key and returns its private half as the
// key file holds it and its parsed public half.
func pair(t *testing.T) ([]byte, *PublicKey) {
	t.Helper()
	private, public, _, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	r, err := Parse(public)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return []byte(private), r
}

func volumeKey() []byte { return bytes.Repeat([]byte{0x5a, 0xa5}, 32) }

// U-184.
func TestRecoveryKeyRoundTrip(t *testing.T) {
	private, public, id, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	r, err := Parse(public)
	if err != nil {
		t.Fatalf("Parse: %v", err)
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
	key, err := Open([]byte(private+"\n"), "pvc-a", w)
	if err != nil || !bytes.Equal(key, volumeKey()) {
		t.Fatalf("Open = %v, want the sealed key", err)
	}
}

// U-185.
func TestARecoveryCopyOpensForItsVolumeAndKeyOnly(t *testing.T) {
	private, r := pair(t)
	other, _ := pair(t)
	w, err := r.Seal("pvc-a", volumeKey())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(private, "pvc-b", w); err == nil {
		t.Fatal("a copy sealed for pvc-a opened as pvc-b")
	}
	if _, err := Open(other, "pvc-a", w); err == nil {
		t.Fatal("a copy opened with another private key")
	}
}

// U-186: and a key whose X25519 half is a low-order point, which parses but
// can seal nothing.
func TestParseRefusesWhatIsNoKey(t *testing.T) {
	_, public, _, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	lowOrder, _ := base64.StdEncoding.DecodeString(public)
	clear(lowOrder[len(lowOrder)-32:])
	for name, value := range map[string]string{
		"empty":            "",
		"not base64":       "not base64!",
		"too short":        base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"one too few":      base64.StdEncoding.EncodeToString(make([]byte, 1215)),
		"low-order X25519": base64.StdEncoding.EncodeToString(lowOrder),
	} {
		if _, err := Parse(value); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

// U-187 and U-188: the offline command's core prints the key of a metadata
// file's recovery copy, and refuses a file without one and another key.
func TestRecoverFromAMetadataFile(t *testing.T) {
	private, r := pair(t)
	w, err := r.Seal("pvc-a", volumeKey())
	if err != nil {
		t.Fatal(err)
	}
	// A metadata file as the plugin writes it, with fields a recovery ignores.
	meta, _ := json.Marshal(map[string]any{"name": "pvc-a", "size": 1 << 30, "backing": "LoopFile",
		"encryption": map[string]any{"keyStore": "Secret", "keyID": "1-9f3c2a7d", "wrappedKey": []byte{1}},
		"recovery":   w})
	key, err := Recover(private, meta)
	if err != nil || !bytes.Equal(key, volumeKey()) {
		t.Fatalf("Recover = %v, want the sealed key", err)
	}

	other, _ := pair(t)
	if _, err := Recover(other, meta); err == nil {
		t.Fatal("another private key recovered the key")
	}
	plain, _ := json.Marshal(map[string]any{"name": "pvc-a", "size": 1 << 30, "backing": "LoopFile"})
	if _, err := Recover(private, plain); err == nil {
		t.Fatal("a metadata file without a recovery copy recovered a key")
	}
}
