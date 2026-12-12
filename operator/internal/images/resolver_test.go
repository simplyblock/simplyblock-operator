// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The resolver's precedence, channels, mirror rewrite, and the file it reads
// (design-image-list.md §6.1, §6.2, §11), against fixture files.

package images

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/simplyblock/atlas/inventory"
)

var (
	digestA = "sha256:" + hex64("a")
	digestB = "sha256:" + hex64("b")
)

// resolverList is a base file exercising every source of a resolution.
var resolverList = `version: 1` + certifiedChannel + `images:
  csi-provisioner:
    image: quay.io/simplyblock-io/csi-provisioner:v5.1.0
    alternatives:
      - channel: OpenShiftCertified
        image: registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9:v4.22@` + digestA + `
  csi-snapshotter:
    image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0@` + digestA + `
    alternatives:
      - apiVersion: groupsnapshot.storage.k8s.io/v1beta2
        image: quay.io/simplyblock-io/csi-snapshotter:v8.4.0@` + digestB + `
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-snapshotter
  spdkcsi:
    image: quay.io/simplyblock-io/spdkcsi:${release}
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-driver
  pnfs-mds:
    image: quay.io/simplyblock-io/spdkcsi:pnfs-mds-${release}
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-driver
  ultra:
    image: quay.io/simplyblock-io/ultra:${version}
    rollout: Upgrade
    scope: StorageCluster
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/storage-plane
  numa-plugin:
    image: quay.io/simplyblock-io/numa-resource-plugin:v1.0.0
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/numa-resource-plugin
  foundationdb-exporter:
    image: quay.io/simplyblock-io/foundationdb-exporter:3.1.0
    mirror: false
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/foundationdb-exporter
  prometheus:
    image: quay.io/simplyblock-io/prometheus:v2.51.0
    alternatives:
      - environment: Talos
        image: quay.io/simplyblock-io/prometheus:v2.51.0-talos
        mirror: false
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/prometheus
  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0
    alternatives:
      - environment: OpenShift
        reject: true
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/snapshot-controller
`

// writeList writes a list to a file and returns its path.
func writeList(t *testing.T, doc string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "images.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// newResolver builds a resolver over resolverList, sealed when release is set.
func newResolver(t *testing.T, cfg Config) *Resolver {
	t.Helper()
	if cfg.ListPath == "" {
		cfg.ListPath = writeList(t, resolverList)
	}
	if cfg.Distribution == "" {
		cfg.Distribution = inventory.DistributionVanilla
	}
	if cfg.Newest == nil {
		cfg.Newest = serving().newest
	}
	if cfg.Served == nil {
		// Every resource of a version Newest answers, so the version decides.
		cfg.Served = func(context.Context, schema.GroupVersionResource) (bool, error) { return true, nil }
	}
	if cfg.OperatorImage == "" {
		cfg.OperatorImage = "quay.io/simplyblock-io/simplyblock-operator:v26.4.0"
	}
	r, err := NewResolver(cfg)
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	return r
}

func resolve(t *testing.T, r *Resolver, name Name) Resolution {
	t.Helper()
	res, err := r.Resolve(t.Context(), name)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", name, err)
	}
	return res
}

func TestTheResolverReadsTheFileAtTheListPath(t *testing.T) { // U-158
	sealed := strings.Replace(resolverList, "version: 1", "version: 1\nrelease: v26.4.0", 1)
	sealed = strings.ReplaceAll(sealed, "${release}", "v26.4.0@"+digestB)
	sealed = strings.ReplaceAll(sealed, "${version}", "26.4.0@"+digestB)
	if r := newResolver(t, Config{ListPath: writeList(t, sealed)}); !r.Sealed() {
		t.Error("a file with release is not read as sealed")
	}
	if r := newResolver(t, Config{}); r.Sealed() {
		t.Error("a file without release is read as sealed")
	}
}

func TestNoFileAtTheListPathStopsTheResolver(t *testing.T) { // U-160
	_, err := NewResolver(Config{ListPath: filepath.Join(t.TempDir(), "absent.yaml"), Distribution: inventory.DistributionVanilla, Newest: serving().newest})
	if err == nil {
		t.Fatal("NewResolver succeeded without a file")
	}
}

func TestAnInvalidFileStopsTheResolver(t *testing.T) { // I-14 (unit)
	_, err := NewResolver(Config{ListPath: writeList(t, "version: 1\nimages: [\n"), Distribution: inventory.DistributionVanilla, Newest: serving().newest})
	if err == nil {
		t.Fatal("NewResolver accepted a file that does not parse")
	}
}

func TestAResolverWithoutAServedAnswerIsRefused(t *testing.T) {
	if _, err := NewResolver(Config{ListPath: writeList(t, resolverList), Distribution: inventory.DistributionVanilla}); err == nil {
		t.Error("a resolver that cannot ask which versions are served was built")
	}
}

// The top-level environment states where a component is deployed, which the
// deploying caller decides, as the EBS prerequisites do on their own EKS
// check. Resolve answers wherever it is asked, and the records omit the entry
// where it is not deployed.
func TestResolveAnswersForAnEntryDeployedElsewhere(t *testing.T) {
	list := `version: 1
images:
  ebs-csi-driver:
    image: public.ecr.aws/ebs-csi-driver/aws-ebs-csi-driver:v1.67.1
    environment: EKS
`
	r := newResolver(t, Config{ListPath: writeList(t, list)})
	if res := resolve(t, r, EBSCSIDriver); res.Image != "public.ecr.aws/ebs-csi-driver/aws-ebs-csi-driver:v1.67.1" {
		t.Errorf("ebs-csi-driver on Vanilla: %+v", res)
	}
}

func TestTheChannel(t *testing.T) { // U-151
	for _, raw := range []string{"", "Upstream"} {
		if r := newResolver(t, Config{Channel: raw}); r.Channel() != ChannelUpstream {
			t.Errorf("SB_IMAGE_CHANNEL=%q is channel %s, want Upstream", raw, r.Channel())
		}
	}
	if r := newResolver(t, Config{Channel: "OpenShiftCertified"}); r.Channel() != ChannelOpenShiftCertified {
		t.Errorf("channel %s", r.Channel())
	}
	_, err := NewResolver(Config{ListPath: writeList(t, resolverList), Distribution: inventory.DistributionVanilla, Newest: serving().newest, Channel: "RancherCertified"})
	if err == nil || !strings.Contains(err.Error(), "RancherCertified") {
		t.Errorf("an undeclared channel: err = %v", err)
	}
}

func TestPlaceholdersInTheBaseFileFollowTheOperatorImage(t *testing.T) { // U-159
	r := newResolver(t, Config{OperatorImage: "registry.simplyblock.ai/simplyblock/simplyblock-operator:main"})
	for name, want := range map[Name]string{
		SPDKCSI: "registry.simplyblock.ai/simplyblock/spdkcsi:main",
		PNFSMDS: "registry.simplyblock.ai/simplyblock/spdkcsi:pnfs-mds-main",
	} {
		res := resolve(t, r, name)
		if res.Image != want {
			t.Errorf("%s: %s, want %s", name, res.Image, want)
		}
		if res.Digest != "" {
			t.Errorf("%s: digest %q for an image named by tag", name, res.Digest)
		}
	}
	release := newResolver(t, Config{OperatorImage: "quay.io/simplyblock-io/simplyblock-operator:v26.4.0-1@" + digestA})
	if got := resolve(t, release, SPDKCSI).Image; got != "quay.io/simplyblock-io/spdkcsi:v26.4.0-1" {
		t.Errorf("spdkcsi under a release operator image: %s", got)
	}
	if got := resolve(t, release, "ultra").Image; got != "quay.io/simplyblock-io/ultra:26.4.0.1" {
		t.Errorf("ultra: %s, want the version written as the control plane tags it", got)
	}
}

// The images this repository builds move to the operator image's registry, so
// an operator image naming no registry, or no tag, leaves them unresolved
// rather than guessed.
func TestAnOperatorImageWithoutARegistryOrATagResolvesNoBuiltImage(t *testing.T) {
	for _, operator := range []string{
		"simplyblock-operator:v1",
		"quay.io/simplyblock-io/simplyblock-operator",
		"quay.io/simplyblock-io/simplyblock-operator@" + digestA,
	} {
		r := newResolver(t, Config{OperatorImage: operator})
		if res, err := r.Resolve(t.Context(), SPDKCSI); err == nil {
			t.Errorf("SB_OPERATOR_IMAGE=%s: spdkcsi resolved to %s", operator, res.Image)
		}
	}
}

// A Docker Hub operator image names its registry implicitly, and the images
// built beside it follow it there, as ownimage.Sibling had them.
func TestAnOperatorImageOnDockerHubKeepsItsNamespace(t *testing.T) {
	r := newResolver(t, Config{OperatorImage: "simplyblock/simplyblock-operator:dev"})
	if got := resolve(t, r, SPDKCSI).Image; got != "simplyblock/spdkcsi:dev" {
		t.Errorf("spdkcsi = %s, want simplyblock/spdkcsi:dev", got)
	}
}

func TestAPlaceholderWithoutAnOperatorImageFailsThatEntryAlone(t *testing.T) {
	r, err := NewResolver(Config{ListPath: writeList(t, resolverList), Distribution: inventory.DistributionVanilla, Newest: serving().newest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(t.Context(), SPDKCSI); err == nil {
		t.Error("spdkcsi resolved without an operator image to take its release from")
	}
	if _, err := r.Resolve(t.Context(), CSIProvisioner); err != nil {
		t.Errorf("csi-provisioner: %v", err)
	}
}

func TestEachSourceIsNamed(t *testing.T) { // U-102 (Default, Alternative, Override)
	r := newResolver(t, Config{Distribution: inventory.DistributionOpenShift, Channel: "OpenShiftCertified",
		EnvOverrides: map[Name]string{NUMAPlugin: "registry.example.com/numa-resource-plugin:v1.1.0@" + digestB}})
	if res := resolve(t, r, CSIProvisioner); res.From != SourceAlternative || res.Match != "channel=OpenShiftCertified" {
		t.Errorf("csi-provisioner: %+v", res)
	}
	if res := resolve(t, r, FoundationDBExporter); res.From != SourceDefault || res.Match != "" {
		t.Errorf("foundationdb-exporter: %+v", res)
	}
	if res := resolve(t, r, NUMAPlugin); res.From != SourceOverride || res.Image != "registry.example.com/numa-resource-plugin:v1.1.0@"+digestB {
		t.Errorf("numa-plugin: %+v", res)
	}
	if res := resolve(t, r, "ultra"); res.Rollout != RolloutUpgrade {
		t.Errorf("ultra rollout %q", res.Rollout)
	}
	if res := resolve(t, r, NUMAPlugin); res.Rollout != RolloutAuto {
		t.Errorf("numa-plugin rollout %q, want Auto", res.Rollout)
	}
}

func TestAnEnvironmentOverride(t *testing.T) { // U-128, U-129
	r := newResolver(t, Config{EnvOverrides: map[Name]string{NUMAPlugin: "registry.example.com/numa-resource-plugin:v9"}})
	if res := resolve(t, r, NUMAPlugin); res.Image != "registry.example.com/numa-resource-plugin:v9" || res.From != SourceOverride {
		t.Errorf("override: %+v", res)
	}
	r = newResolver(t, Config{EnvOverrides: map[Name]string{NUMAPlugin: ""}})
	if res := resolve(t, r, NUMAPlugin); res.Image != "quay.io/simplyblock-io/numa-resource-plugin:v1.0.0" || res.From != SourceDefault {
		t.Errorf("empty override: %+v", res)
	}
}

func TestAnOverrideThatDoesNotParseIsIgnored(t *testing.T) { // U-43 (environment overrides)
	r := newResolver(t, Config{EnvOverrides: map[Name]string{NUMAPlugin: "Not A Reference"}})
	if res := resolve(t, r, NUMAPlugin); res.From != SourceDefault {
		t.Errorf("an invalid override applied: %+v", res)
	}
	if len(r.IgnoredOverrides()) != 1 {
		t.Errorf("ignored overrides %v, want the invalid one", r.IgnoredOverrides())
	}
}

func TestServedVersionsAreAskedOnlyForAnEntryThatNamesOne(t *testing.T) { // U-29, U-30
	s := &servedSet{err: errors.New("connection refused")}
	r := newResolver(t, Config{Newest: s.newest})
	if _, err := r.Resolve(t.Context(), CSIProvisioner); err != nil {
		t.Errorf("csi-provisioner needs no served version: %v", err)
	}
	if s.asked != 0 {
		t.Errorf("asked %d times for entries without an apiVersion alternative", s.asked)
	}
	if _, err := r.Resolve(t.Context(), CSISnapshotter); err == nil {
		t.Error("csi-snapshotter resolved although the served versions could not be read")
	}
}

func TestResolveReturnsErrRejected(t *testing.T) { // U-93, U-94, U-109
	r := newResolver(t, Config{Distribution: inventory.DistributionOpenShift,
		EnvOverrides: map[Name]string{SnapshotController: "quay.io/simplyblock-io/snapshot-controller:v9.0.0"}})
	res, err := r.Resolve(t.Context(), SnapshotController)
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("err = %v, want ErrRejected even with an override", err)
	}
	if res.Rejected || res.Image != "" {
		t.Errorf("Resolve returned a rejected resolution: %+v", res)
	}
	r = newResolver(t, Config{})
	if res := resolve(t, r, SnapshotController); res.Rejected || res.Pending {
		t.Errorf("vanilla: %+v", res)
	}
}

func TestTheChannelsRepository(t *testing.T) { // U-144, U-145, U-147
	sealed := strings.Replace(resolverList, "version: 1", "version: 1\nrelease: v26.4.0", 1)
	sealed = strings.ReplaceAll(sealed, "${release}", "v26.4.0@"+digestB)
	sealed = strings.ReplaceAll(sealed, "${version}", "26.4.0@"+digestB)
	r := newResolver(t, Config{ListPath: writeList(t, sealed), Distribution: inventory.DistributionOpenShift,
		Channel: "OpenShiftCertified", Newest: serving("groupsnapshot.storage.k8s.io/v1beta2").newest})
	if res := resolve(t, r, SPDKCSI); res.Image != "registry.connect.redhat.com/simplyblock/csi-driver@"+digestB || res.Digest != digestB {
		t.Errorf("spdkcsi: %+v", res)
	}
	if res := resolve(t, r, CSISnapshotter); res.Image != "registry.connect.redhat.com/simplyblock/csi-snapshotter@"+digestB {
		t.Errorf("csi-snapshotter: %s, want the v1beta2 alternative moved with its digest", res.Image)
	}
	if res := resolve(t, r, CSIProvisioner); !strings.HasPrefix(res.Image, "registry.redhat.io/") {
		t.Errorf("csi-provisioner: %s, want Red Hat's build unmoved", res.Image)
	}
}

func TestTheRepositoryIsNotAppliedOnUpstreamOrToAnOverride(t *testing.T) { // U-146, U-143
	r := newResolver(t, Config{Distribution: inventory.DistributionOpenShift})
	if res := resolve(t, r, CSIProvisioner); res.Image != "quay.io/simplyblock-io/csi-provisioner:v5.1.0" {
		t.Errorf("OpenShift on Upstream: %s", res.Image)
	}
	if res := resolve(t, r, NUMAPlugin); !strings.HasPrefix(res.Image, "quay.io/") {
		t.Errorf("Upstream moved numa-plugin: %s", res.Image)
	}
	r = newResolver(t, Config{Distribution: inventory.DistributionOpenShift, Channel: "OpenShiftCertified",
		EnvOverrides: map[Name]string{NUMAPlugin: "registry.example.com/numa-resource-plugin:v9"}})
	if res := resolve(t, r, NUMAPlugin); res.Image != "registry.example.com/numa-resource-plugin:v9" {
		t.Errorf("an override was moved: %s", res.Image)
	}
}

func TestTheMirrorRewrite(t *testing.T) { // U-33 to U-37, U-103, U-104, U-176
	r := newResolver(t, Config{MirrorRegistry: "mirror.example.com",
		EnvOverrides: map[Name]string{NUMAPlugin: "registry.example.com/numa-resource-plugin:v9"}})
	res := resolve(t, r, CSISnapshotter)
	if res.Image != "mirror.example.com/simplyblock-io/csi-snapshotter:v8.2.0@"+digestA {
		t.Errorf("U-33: %s", res.Image)
	}
	if res.Unmirrored != "quay.io/simplyblock-io/csi-snapshotter:v8.2.0@"+digestA || res.Digest != digestA {
		t.Errorf("U-103: %+v", res)
	}
	if res := resolve(t, r, FoundationDBExporter); res.Image != res.Unmirrored {
		t.Errorf("U-34, U-104: an entry with mirror: false was rewritten: %+v", res)
	}
	talos := newResolver(t, Config{MirrorRegistry: "mirror.example.com", Distribution: inventory.DistributionTalos})
	if res := resolve(t, talos, Prometheus); res.Image != res.Unmirrored {
		t.Errorf("U-35: an alternative with mirror: false was rewritten: %+v", res)
	}
	if res := resolve(t, r, NUMAPlugin); res.Image != "mirror.example.com/numa-resource-plugin:v9" {
		t.Errorf("U-36: the override was not rewritten: %s", res.Image)
	}
	plain := newResolver(t, Config{})
	if res := resolve(t, plain, CSISnapshotter); res.Image != res.Unmirrored {
		t.Errorf("U-37: rewritten without a mirror: %+v", res)
	}
}

func TestAChannelWithoutMirrorIgnoresTheMirror(t *testing.T) { // U-175, U-177
	r := newResolver(t, Config{MirrorRegistry: "mirror.example.com", Distribution: inventory.DistributionOpenShift,
		Channel: "OpenShiftCertified", EnvOverrides: map[Name]string{NUMAPlugin: "registry.example.com/numa-resource-plugin:v9"}})
	if !r.MirrorIgnored() {
		t.Error("the mirror is not reported as ignored")
	}
	for _, name := range []Name{CSIProvisioner, SPDKCSI, NUMAPlugin} {
		if res := resolve(t, r, name); res.Image != res.Unmirrored || strings.HasPrefix(res.Image, "mirror.example.com") {
			t.Errorf("%s: rewritten under a mirror: false channel: %+v", name, res)
		}
	}
	if upstream := newResolver(t, Config{MirrorRegistry: "mirror.example.com"}); upstream.MirrorIgnored() {
		t.Error("the mirror is reported as ignored on Upstream")
	}
}

func TestTheDigestOfAResolution(t *testing.T) { // U-106
	r := newResolver(t, Config{EnvOverrides: map[Name]string{NUMAPlugin: "registry.example.com/numa-resource-plugin:v9"}})
	for _, name := range []Name{SPDKCSI, NUMAPlugin} {
		if res := resolve(t, r, name); res.Digest != "" {
			t.Errorf("%s: digest %q", name, res.Digest)
		}
	}
}

func TestSameImageAndSamePullReference(t *testing.T) { // U-107, U-180
	tagged := Resolution{Image: "quay.io/x/y:v1@" + digestA, Digest: digestA}
	bare := Resolution{Image: "quay.io/x/y@" + digestA, Digest: digestA}
	moved := Resolution{Image: "mirror.example.com/x/y@" + digestA, Digest: digestA}
	other := Resolution{Image: "quay.io/x/y:v1@" + digestB, Digest: digestB}
	byTag := Resolution{Image: "quay.io/x/y:v1"}

	for _, c := range []struct {
		a, b       Resolution
		same, pull bool
	}{
		{tagged, bare, true, true},
		{tagged, moved, true, false},
		{tagged, other, false, false},
		{tagged, byTag, false, false},
		{byTag, byTag, true, true},
	} {
		if got := c.a.SameImage(c.b); got != c.same {
			t.Errorf("SameImage(%s, %s) = %v", c.a.Image, c.b.Image, got)
		}
		if got := c.a.SamePullReference(c.b); got != c.pull {
			t.Errorf("SamePullReference(%s, %s) = %v", c.a.Image, c.b.Image, got)
		}
	}
}

func TestAnEntryTheListDoesNotHold(t *testing.T) {
	r := newResolver(t, Config{})
	if _, err := r.Resolve(t.Context(), "no-such-entry"); err == nil {
		t.Error("an unknown entry resolved")
	}
}
