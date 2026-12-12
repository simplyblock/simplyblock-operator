// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Image references: parsing, the forms they are written in, the repository
// move of a channel, and the mirror rewrite.

package images

import "testing"

func TestParseReference(t *testing.T) {
	digest := "sha256:" + hex64("a")
	for in, want := range map[string]Reference{
		"quay.io/simplyblock-io/busybox:1.37.0":           {Repository: "quay.io/simplyblock-io/busybox", Tag: "1.37.0"},
		"quay.io/simplyblock-io/busybox:1.37.0@" + digest: {Repository: "quay.io/simplyblock-io/busybox", Tag: "1.37.0", Digest: digest},
		"quay.io/simplyblock-io/busybox@" + digest:        {Repository: "quay.io/simplyblock-io/busybox", Digest: digest},
		"localhost:5000/simplyblock/busybox:v1":           {Repository: "localhost:5000/simplyblock/busybox", Tag: "v1"},
		"registry.example.com:5000/a/b/c:v1-rc.1_x":       {Repository: "registry.example.com:5000/a/b/c", Tag: "v1-rc.1_x"},
		"busybox:1.37.0": {Repository: "busybox", Tag: "1.37.0"},
	} {
		got, err := ParseReference(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("%s: got %+v, want %+v", in, got, want)
		}
		if got.String() != in {
			t.Errorf("%s: String() = %s", in, got.String())
		}
	}
	// A reference without a tag or a digest is one Kubernetes pulls as
	// latest, and a registry may be an IPv6 literal.
	for in, want := range map[string]Reference{
		"registry.example.com/team/rebalancer":   {Repository: "registry.example.com/team/rebalancer"},
		"[fd00::10]:5000/simplyblock/spdkcsi:v1": {Repository: "[fd00::10]:5000/simplyblock/spdkcsi", Tag: "v1"},
	} {
		got, err := ParseReference(in)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v, want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "quay.io/x/y:", "quay.io/x/y@sha256:abc", "quay.io/X/y:v1", "quay.io/x/y:v1 ", "quay.io//y:v1"} {
		if _, err := ParseReference(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestMirrorKeepsEverythingAfterTheHost(t *testing.T) { // U-33
	digest := "sha256:" + hex64("b")
	ref, _ := ParseReference("quay.io/simplyblock-io/csi-provisioner:v5.1.0@" + digest)
	got := ref.Mirror("mirror.example.com:5000/")
	if got.String() != "mirror.example.com:5000/simplyblock-io/csi-provisioner:v5.1.0@"+digest {
		t.Errorf("got %s", got)
	}
	if ref.Mirror("").String() != ref.String() {
		t.Error("an empty mirror changed the reference")
	}
}

// A Docker Hub short name is library/<name> on the registry, which is where a
// mirror holds it too.
func TestMirrorKeepsTheLibraryOfADockerHubShortName(t *testing.T) {
	for in, want := range map[string]string{
		"busybox:1":                "mirror.example.com/library/busybox:1",
		"simplyblock-io/busybox:1": "mirror.example.com/simplyblock-io/busybox:1",
	} {
		ref, err := ParseReference(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := ref.Mirror("mirror.example.com").String(); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestMoveToARepositoryKeepsTheDigest(t *testing.T) {
	digest := "sha256:" + hex64("c")
	sealed, _ := ParseReference("quay.io/simplyblock-io/spdkcsi:v26.4.0@" + digest)
	if got := sealed.MoveTo("registry.connect.redhat.com/simplyblock/csi-driver").String(); got !=
		"registry.connect.redhat.com/simplyblock/csi-driver@"+digest {
		t.Errorf("sealed: got %s", got)
	}
	unsealed, _ := ParseReference("quay.io/simplyblock-io/spdkcsi:v26.4.0")
	if got := unsealed.MoveTo("registry.connect.redhat.com/simplyblock/csi-driver").String(); got !=
		"registry.connect.redhat.com/simplyblock/csi-driver:v26.4.0" {
		t.Errorf("unsealed: got %s", got)
	}
}

func TestRegistry(t *testing.T) {
	for in, want := range map[string]string{
		"quay.io/a/b:v1":           "quay.io",
		"localhost:5000/a:v1":      "localhost:5000",
		"[fd00::10]:5000/a:v1":     "[fd00::10]:5000",
		"busybox:1":                "docker.io",
		"simplyblock-io/busybox:1": "docker.io",
	} {
		ref, err := ParseReference(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := ref.Registry(); got != want {
			t.Errorf("%s: registry %s, want %s", in, got, want)
		}
	}
}
