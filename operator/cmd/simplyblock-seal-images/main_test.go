// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The seal command end to end, against an in-process registry.

package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// pushIndex pushes a two-platform manifest list to ref.
func pushIndex(t *testing.T, ref string) string {
	t.Helper()
	idx := v1.ImageIndex(empty.Index)
	for _, arch := range []string{"amd64", "arm64"} {
		img, err := random.Image(64, 1)
		if err != nil {
			t.Fatal(err)
		}
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}},
		})
	}
	tag, err := name.NewTag(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, idx); err != nil {
		t.Fatal(err)
	}
	digest, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return digest.String()
}

func TestTheCommandWritesTheSealedFileAndTheMirrorList(t *testing.T) {
	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "http://")
	rebalancer := pushIndex(t, host+"/simplyblock-io/simplyblock-rebalancer:v26.4.0")
	operator := pushIndex(t, host+"/simplyblock-io/simplyblock-operator:v26.4.0")

	dir := t.TempDir()
	base := filepath.Join(dir, "images.yaml")
	if err := os.WriteFile(base, []byte("version: 1\nimages:\n  rebalancer:\n    image: "+
		host+"/simplyblock-io/simplyblock-rebalancer:${release}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sealed, mirror := filepath.Join(dir, "sealed.yaml"), filepath.Join(dir, "images.txt")
	var stderr bytes.Buffer
	err := run(t.Context(), []string{
		"--base", base, "--release", "v26.4.0",
		"--operator-image", host + "/simplyblock-io/simplyblock-operator:v26.4.0",
		"--sealed", sealed, "--mirror-list", mirror,
	}, &stderr)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	gotSealed, _ := os.ReadFile(sealed)
	if !strings.Contains(string(gotSealed), "simplyblock-rebalancer:v26.4.0@"+rebalancer) ||
		!strings.Contains(string(gotSealed), "release: v26.4.0") {
		t.Errorf("sealed file:\n%s", gotSealed)
	}
	gotMirror, _ := os.ReadFile(mirror)
	want := host + "/simplyblock-io/simplyblock-operator@" + operator + "\n" +
		host + "/simplyblock-io/simplyblock-rebalancer@" + rebalancer + "\n"
	if string(gotMirror) != want {
		t.Errorf("images.txt =\n%s\nwant\n%s", gotMirror, want)
	}
}

func TestTheCommandRequiresARelease(t *testing.T) {
	var stderr bytes.Buffer
	if err := run(t.Context(), []string{"--base", "images.yaml"}, &stderr); err == nil {
		t.Error("a seal without --release ran")
	}
}
