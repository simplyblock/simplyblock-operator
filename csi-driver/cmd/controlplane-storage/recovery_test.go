// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The recovery commands end to end, against files in a temporary directory.
// Scenario U-203 of test-plan-controlplane-storage.md.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/simplyblock/csi-driver/internal/controlplanestorage"
)

// U-203: keygen writes a private key only its owner reads and prints the
// public key and its ID, and key prints the volume key of a metadata file
// whose recovery copy is under that key, and nothing else.
func TestRecoveryCommands(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "recovery.key")
	var out, errOut bytes.Buffer
	if code := recovery([]string{"keygen", "--out", keyFile}, &out, &errOut); code != 0 {
		t.Fatalf("keygen exited %d: %s", code, errOut.String())
	}
	st, err := os.Stat(keyFile)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file %v, mode %v, want 0600", err, st.Mode().Perm())
	}
	var public, id string
	for line := range strings.Lines(out.String()) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), ": ")
		switch k {
		case "public key":
			public = v
		case "id":
			id = v
		}
	}
	r, err := controlplanestorage.ParseRecoveryKey(public)
	if err != nil || r.ID() != id {
		t.Fatalf("printed public key %q, id %q: %v", public, id, err)
	}

	key := bytes.Repeat([]byte{7}, 64)
	w, err := r.Seal("pvc-a", key)
	if err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"name": "pvc-a", "recovery": w})
	metaFile := filepath.Join(dir, "pvc-a.json")
	if err := os.WriteFile(metaFile, meta, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := recovery([]string{"key", "--private-key", keyFile, metaFile}, &out, &errOut); code != 0 {
		t.Fatalf("key exited %d: %s", code, errOut.String())
	}
	if !bytes.Equal(out.Bytes(), key) {
		t.Fatalf("key printed %d bytes, want the 64-byte volume key alone", out.Len())
	}
	if code := recovery([]string{"key", metaFile}, &out, &errOut); code == 0 {
		t.Fatal("key without --private-key succeeded")
	}
}
