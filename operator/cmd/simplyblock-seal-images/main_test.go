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
	want := host + "/simplyblock-io/simplyblock-rebalancer@" + rebalancer + "\n"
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

// writeSealed writes a sealed file with one entry and a channel repository.
func writeSealed(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "images.yaml")
	d := "sha256:" + strings.Repeat("7", 64)
	doc := "version: 1\nrelease: v26.4.0\nchannels:\n  OpenShiftCertified:\n    environment: OpenShift\n" +
		"    registries: [registry.connect.redhat.com]\n    mirror: false\nimages:\n  simplyblock:\n" +
		"    image: quay.io/simplyblock-io/simplyblock:26.4.0@" + d + "\n    repositories:\n" +
		"      OpenShiftCertified: registry.connect.redhat.com/simplyblock/simplyblock\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTheCommandPrintsTheRelatedImages(t *testing.T) { // U-55, U-161
	var out, stderr bytes.Buffer
	err := runTo(t.Context(), []string{"related-images", "--list", writeSealed(t),
		"--environment", "OpenShift", "--channel", "OpenShiftCertified"}, &out, &stderr)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	want := `[{"name":"simplyblock-26.4.0","image":"registry.connect.redhat.com/simplyblock/simplyblock@sha256:` +
		strings.Repeat("7", 64) + `"}]` + "\n"
	if out.String() != want {
		t.Errorf("related-images printed\n%s\nwant\n%s", out.String(), want)
	}
}

func TestTheCommandPrintsAnEntrysImage(t *testing.T) {
	var out, stderr bytes.Buffer
	err := runTo(t.Context(), []string{"image", "--list", writeSealed(t), "simplyblock"}, &out, &stderr)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	if want := "quay.io/simplyblock-io/simplyblock:26.4.0@sha256:" + strings.Repeat("7", 64) + "\n"; out.String() != want {
		t.Errorf("image printed %q, want %q", out.String(), want)
	}
}

// A bundle with no related image besides the operator is a broken bundle, so
// the command refuses to print an empty list.
func TestTheCommandRefusesAnEmptyRelatedImagesList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "images.yaml")
	doc := "version: 1\nrelease: v26.4.0\nimages:\n  ebs-csi-driver:\n    environment: EKS\n" +
		"    image: public.ecr.aws/ebs-csi-driver/aws-ebs-csi-driver:v1.40.0@sha256:" + strings.Repeat("6", 64) + "\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if err := runTo(t.Context(), []string{"related-images", "--list", path}, &out, &stderr); err == nil {
		t.Errorf("related-images printed %q for a list with nothing on OpenShift", out.String())
	}
}
