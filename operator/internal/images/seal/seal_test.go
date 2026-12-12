// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The seal against an in-process registry (design-image-list.md §5.1–§5.4).

package seal

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// fixture is an in-process registry the tests push to. It answers under two
// names: host, the upstream registry, and cert, the certified channel's, which
// a list requires to differ.
type fixture struct {
	t    *testing.T
	host string
	cert string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)
	_, port, _ := strings.Cut(strings.TrimPrefix(server.URL, "http://"), ":")
	return &fixture{t: t, host: "localhost:" + port, cert: "127.0.0.1:" + port}
}

// index pushes a manifest list covering platforms under repo:tag and returns
// its digest.
func (f *fixture) index(repo, tag string, platforms ...string) string {
	f.t.Helper()
	idx := v1.ImageIndex(empty.Index)
	for _, p := range platforms {
		img, err := random.Image(64, 1)
		if err != nil {
			f.t.Fatal(err)
		}
		system, arch, _ := strings.Cut(p, "/")
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add:        img,
			Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: system, Architecture: arch}},
		})
	}
	ref, err := name.NewTag(f.host + "/" + repo + ":" + tag)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := remote.WriteIndex(ref, idx); err != nil {
		f.t.Fatal(err)
	}
	digest, err := idx.Digest()
	if err != nil {
		f.t.Fatal(err)
	}
	return digest.String()
}

// single pushes a single-platform image under repo:tag and returns its digest.
func (f *fixture) single(repo, tag string) string {
	f.t.Helper()
	img, err := random.Image(64, 1)
	if err != nil {
		f.t.Fatal(err)
	}
	ref, err := name.NewTag(f.host + "/" + repo + ":" + tag)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		f.t.Fatal(err)
	}
	digest, err := img.Digest()
	if err != nil {
		f.t.Fatal(err)
	}
	return digest.String()
}

// both are the platforms every release image covers.
var both = []string{"linux/amd64", "linux/arm64"}

// base is a base file over the fixture registry. Its comments are what a
// reader of the sealed file keeps.
func (f *fixture) base(pinned string) []byte {
	return []byte(strings.NewReplacer("REG", f.host, "CERT", f.cert, "PINNED", pinned).Replace(`# the base file
version: 1

channels:
  Certified:
    environment: OpenShift
    registries: [CERT]
    mirror: false

images:
  # built here
  spdkcsi:
    image: REG/simplyblock-io/spdkcsi:${release}
    repositories:
      Certified: CERT/certified/spdkcsi
  simplyblock:
    image: REG/simplyblock-io/simplyblock:${version}
    repositories:
      Certified: CERT/certified/simplyblock
  csi-snapshotter:
    image: REG/simplyblock-io/csi-snapshotter:v8.2.0
    alternatives:
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        image: REG/simplyblock-io/csi-snapshotter:v8.7.0
    repositories:
      Certified: CERT/certified/csi-snapshotter
  csi-provisioner:
    image: REG/simplyblock-io/csi-provisioner:v5.1.0
    alternatives:
      - channel: Certified
        image: PINNED
  snapshot-controller:
    image: REG/simplyblock-io/snapshot-controller:v8.2.0
    alternatives:
      - environment: OpenShift
        reject: true
    repositories:
      Certified: CERT/certified/snapshot-controller

  ebs-csi-driver:
    environment: EKS
    image: REG/simplyblock-io/aws-ebs-csi-driver:v1.40.0
`))
}

// release pushes every image base names for v26.4.0 and returns their digests
// by reference, and the pinned image's reference.
func (f *fixture) release() (map[string]string, string) {
	digests := map[string]string{}
	for _, ref := range []string{
		"simplyblock-io/spdkcsi:v26.4.0",
		"simplyblock-io/simplyblock:26.4.0",
		"simplyblock-io/csi-snapshotter:v8.2.0",
		"simplyblock-io/csi-snapshotter:v8.7.0",
		"simplyblock-io/csi-provisioner:v5.1.0",
		"simplyblock-io/snapshot-controller:v8.2.0",
		"simplyblock-io/aws-ebs-csi-driver:v1.40.0",
		"redhat/ose-csi-provisioner:v4.22",
	} {
		repo, tag, _ := strings.Cut(ref, ":")
		digests[f.host+"/"+ref] = f.index(repo, tag, both...)
	}
	digests[f.cert+"/redhat/ose-csi-provisioner:v4.22"] = digests[f.host+"/redhat/ose-csi-provisioner:v4.22"]
	pinned := f.cert + "/redhat/ose-csi-provisioner:v4.22@" + digests[f.cert+"/redhat/ose-csi-provisioner:v4.22"]
	return digests, pinned
}

func (f *fixture) seal(base []byte) (Result, error) {
	return Seal(f.t.Context(), base, Options{Release: "v26.4.0"})
}

func TestTheSealResolvesEveryTag(t *testing.T) { // U-154, U-157
	f := newFixture(t)
	digests, pinned := f.release()
	res, err := f.seal(f.base(pinned))
	if err != nil {
		t.Fatal(err)
	}
	list, err := images.Parse(res.Sealed)
	if err != nil {
		t.Fatalf("the sealed file does not parse: %v\n%s", err, res.Sealed)
	}
	if list.Release != "v26.4.0" {
		t.Errorf("release = %q", list.Release)
	}
	want := func(ref string) string { return ref + "@" + digests[ref] }
	for entry, image := range map[images.Name]string{
		"spdkcsi":         want(f.host + "/simplyblock-io/spdkcsi:v26.4.0"),
		"simplyblock":     want(f.host + "/simplyblock-io/simplyblock:26.4.0"),
		"csi-snapshotter": want(f.host + "/simplyblock-io/csi-snapshotter:v8.2.0"),
	} {
		if got := list.Images[entry].Image; got != image {
			t.Errorf("%s = %s, want %s", entry, got, image)
		}
	}
	if alts := list.Images["csi-snapshotter"].Alternatives; alts[0].Image != want(f.host+"/simplyblock-io/csi-snapshotter:v8.7.0") {
		t.Errorf("csi-snapshotter alternatives = %+v", alts)
	}
	if alts := list.Images["csi-provisioner"].Alternatives; alts[0].Image != pinned {
		t.Errorf("an image given with a digest changed: %+v", alts)
	}
	for _, kept := range []string{"# the base file", "# built here"} {
		if !strings.Contains(string(res.Sealed), kept) {
			t.Errorf("the sealed file lost the comment %q", kept)
		}
	}
}

func TestAHotfixTagNamesTheVersionWithADot(t *testing.T) { // U-157
	f := newFixture(t)
	_, pinned := f.release()
	f.index("simplyblock-io/spdkcsi", "v26.4.0-1", both...)
	digest := f.index("simplyblock-io/simplyblock", "26.4.0.1", both...)
	res, err := Seal(t.Context(), f.base(pinned), Options{Release: "v26.4.0-1"})
	if err != nil {
		t.Fatal(err)
	}
	list, err := images.Parse(res.Sealed)
	if err != nil {
		t.Fatal(err)
	}
	if got := list.Images["simplyblock"].Image; got != f.host+"/simplyblock-io/simplyblock:26.4.0.1@"+digest {
		t.Errorf("simplyblock = %s", got)
	}
}

// sealFails seals base and returns the error, failing the test when there is
// none.
func (f *fixture) sealFails(base []byte) string {
	f.t.Helper()
	_, err := f.seal(base)
	if err == nil {
		f.t.Fatal("the seal succeeded")
	}
	return err.Error()
}

func TestATagTheRegistryLacksStopsTheSeal(t *testing.T) { // U-155
	f := newFixture(t)
	_, pinned := f.release()
	base := strings.Replace(string(f.base(pinned)), "csi-snapshotter:v8.7.0", "csi-snapshotter:v8.9.9", 1)
	if msg := f.sealFails([]byte(base)); !strings.Contains(msg, "csi-snapshotter") || !strings.Contains(msg, "v8.9.9") {
		t.Errorf("error %q does not name the entry and the tag", msg)
	}
}

func TestADigestTheRegistryLacksStopsTheSeal(t *testing.T) { // U-156
	f := newFixture(t)
	f.release()
	missing := f.cert + "/redhat/ose-csi-provisioner:v4.22@sha256:" + strings.Repeat("0", 64)
	if msg := f.sealFails(f.base(missing)); !strings.Contains(msg, strings.Repeat("0", 64)) {
		t.Errorf("error %q does not name the digest", msg)
	}
}

func TestASinglePlatformImageStopsTheSeal(t *testing.T) { // U-52
	f := newFixture(t)
	_, pinned := f.release()
	f.single("simplyblock-io/simplyblock", "26.4.0")
	if msg := f.sealFails(f.base(pinned)); !strings.Contains(msg, "simplyblock:26.4.0") || !strings.Contains(msg, "manifest list") {
		t.Errorf("error %q does not name the image and the manifest list", msg)
	}
}

func TestAManifestListMissingAPlatformStopsTheSeal(t *testing.T) { // U-53
	f := newFixture(t)
	_, pinned := f.release()
	f.index("simplyblock-io/spdkcsi", "v26.4.0", "linux/amd64")
	if msg := f.sealFails(f.base(pinned)); !strings.Contains(msg, "linux/arm64") {
		t.Errorf("error %q does not name the missing platform", msg)
	}
}

func TestASealNeedsAReleaseTag(t *testing.T) {
	f := newFixture(t)
	_, pinned := f.release()
	for _, release := range []string{"", "main", "pr.1113"} {
		if _, err := Seal(t.Context(), f.base(pinned), Options{Release: release}); err == nil ||
			!strings.Contains(err.Error(), "release tag") {
			t.Errorf("release %q: err = %v, want one refusing it as a release tag", release, err)
		}
	}
}

// A base file naming a release key, even an empty one, is refused before any
// registry is asked: nothing has been pushed for these images.
func TestABaseFileNamingAReleaseIsRefusedFirst(t *testing.T) {
	f := newFixture(t)
	base := strings.Replace(string(f.base(f.cert+"/x/y:v1@sha256:"+strings.Repeat("0", 64))),
		"version: 1\n", "version: 1\nrelease: \"\"\n", 1)
	if _, err := f.seal([]byte(base)); err == nil || !strings.Contains(err.Error(), "names a release already") {
		t.Errorf("err = %v, want the release key refused before the registry", err)
	}
}

// The sealed file is the base file with the images replaced: its blank lines
// stay, and a header says what it is.
func TestTheSealedFileKeepsTheBaseFilesLayout(t *testing.T) {
	f := newFixture(t)
	_, pinned := f.release()
	res, err := f.seal(f.base(pinned))
	if err != nil {
		t.Fatal(err)
	}
	sealed := string(res.Sealed)
	if !strings.HasPrefix(sealed, "# The sealed image list of v26.4.0") {
		t.Errorf("the sealed file opens with\n%s", sealed[:min(len(sealed), 120)])
	}
	if !strings.Contains(sealed, "\n\nimages:\n") || !strings.Contains(sealed, "version: 1\nrelease: v26.4.0\n") {
		t.Errorf("the layout changed:\n%s", sealed)
	}
}

func TestAnAlreadySealedFileIsRefused(t *testing.T) {
	f := newFixture(t)
	_, pinned := f.release()
	res, err := f.seal(f.base(pinned))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.seal(res.Sealed); err == nil {
		t.Error("a sealed file was sealed again")
	}
}

func TestTheMirrorListHoldsEveryImage(t *testing.T) { // U-54, U-57
	f := newFixture(t)
	digests, pinned := f.release()
	res, err := f.seal(f.base(pinned))
	if err != nil {
		t.Fatal(err)
	}
	// at is the image repo holds at the digest ref resolved to.
	at := func(repo, ref string) string { return repo + "@" + digests[ref] }
	up := func(ref string) string { return f.host + "/simplyblock-io/" + ref }
	want := []string{
		at(up("spdkcsi"), up("spdkcsi:v26.4.0")),
		at(f.cert+"/certified/spdkcsi", up("spdkcsi:v26.4.0")), // the channel's repository
		at(up("simplyblock"), up("simplyblock:26.4.0")),
		at(f.cert+"/certified/simplyblock", up("simplyblock:26.4.0")),
		at(up("csi-snapshotter"), up("csi-snapshotter:v8.2.0")),
		at(up("csi-snapshotter"), up("csi-snapshotter:v8.7.0")),
		at(f.cert+"/certified/csi-snapshotter", up("csi-snapshotter:v8.2.0")), // every alternative moves
		at(f.cert+"/certified/csi-snapshotter", up("csi-snapshotter:v8.7.0")),
		at(up("csi-provisioner"), up("csi-provisioner:v5.1.0")),
		at(f.cert+"/redhat/ose-csi-provisioner", f.cert+"/redhat/ose-csi-provisioner:v4.22"),
		at(up("aws-ebs-csi-driver"), up("aws-ebs-csi-driver:v1.40.0")), // EKS only, still mirrored
		// OpenShift rejects the snapshot controller, so the certified channel,
		// whose environment is OpenShift, has no copy of it.
		at(up("snapshot-controller"), up("snapshot-controller:v8.2.0")),
		// The operator image is not the seal's: the released one is built
		// after it, and the release workflow adds it.
	}
	slices.Sort(want)
	if !slices.Equal(res.Mirror, want) {
		t.Errorf("images.txt =\n%s\nwant\n%s", strings.Join(res.Mirror, "\n"), strings.Join(want, "\n"))
	}
}

// The line rewrite reaches every image the repository's base file writes, and
// changes nothing else a parser reads.
func TestTheRewriteReachesEveryImageOfTheBaseFile(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "images.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := images.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	sealed := map[string]string{}
	for _, e := range list.Images {
		for _, image := range imagesOf(e) {
			ref, err := images.ParseReference(images.Substitute(image, "v26.4.0", "26.4.0"))
			if err != nil {
				t.Fatal(err)
			}
			ref.Digest = "sha256:" + strings.Repeat("e", 64)
			sealed[image] = ref.String()
		}
	}
	out, err := rewrite(base, "v26.4.0", sealed)
	if err != nil {
		t.Fatal(err)
	}
	got, err := images.Parse(out)
	if err != nil {
		t.Fatalf("the rewritten file does not parse: %v", err)
	}
	if err := checkSealed(got); err != nil {
		t.Error(err)
	}
	if len(got.Images) != len(list.Images) || !reflect.DeepEqual(got.Channels, list.Channels) {
		t.Error("the rewrite changed more than the images")
	}
}
