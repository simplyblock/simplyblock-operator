// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The installation's and the deployment documents' overrides
// (design-image-list.md §8.4, §8.7): parsing, validation, and precedence.

package images

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/atlas/crdtypes"
	"github.com/simplyblock/atlas/inventory"

	"github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// staticOverrides is an OverrideReader over fixed ConfigMap data.
type staticOverrides OverrideData

func (s staticOverrides) Read(context.Context) (OverrideData, error) { return OverrideData(s), nil }

// withOverrides builds a resolver over the test list whose overrides are the
// given keys of simplyblock-image-overrides, and of simplyblock-images.
func withOverrides(t *testing.T, cfg Config, overrides, documents map[string]string) *Resolver {
	t.Helper()
	cfg.Overrides = staticOverrides{OverridesPresent: overrides != nil, Overrides: overrides, Images: documents}
	return newResolver(t, cfg)
}

func overridesYAML(lines ...string) string {
	return "images:\n" + strings.Join(lines, "\n") + "\n"
}

var (
	production = client.ObjectKey{Namespace: "storage", Name: "production"}
	staging    = client.ObjectKey{Namespace: "storage", Name: "staging"}
)

func TestAnOverrideAppliesOverTheRelease(t *testing.T) { // U-26, U-27, U-40
	for _, d := range []inventory.Distribution{inventory.DistributionVanilla, inventory.DistributionOpenShift} {
		r := withOverrides(t, Config{Distribution: d}, map[string]string{
			OverridesKey: overridesYAML("  csi-provisioner: registry.example.com/csi-provisioner:v9@" + digestA),
		}, nil)
		res := resolveWith(t, r, CSIProvisioner)
		if res.From != SourceOverride || res.Image != "registry.example.com/csi-provisioner:v9@"+digestA {
			t.Errorf("%s: %+v, want the override", d, res)
		}
		if issues := r.OverrideIssues(t.Context()); len(issues) != 0 {
			t.Errorf("%s: issues %v for a valid override with a digest", d, issues)
		}
	}
}

func TestAnOverrideWithoutADigestAppliesWithAWarning(t *testing.T) { // U-41
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey: overridesYAML("  csi-provisioner: registry.example.com/csi-provisioner:v9"),
	}, nil)
	if res := resolveWith(t, r, CSIProvisioner); res.From != SourceOverride {
		t.Errorf("%+v, want the override applied", res)
	}
	issues := r.OverrideIssues(t.Context())
	if len(issues) != 1 || issues[0].Reason != IssueUnpinned || issues[0].Entry != CSIProvisioner {
		t.Errorf("issues = %+v, want one unpinned warning", issues)
	}
}

func TestInvalidOverridesAreIgnoredOneByOne(t *testing.T) { // U-42, U-43, U-46
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey: overridesYAML(
			"  no-such-entry: registry.example.com/x:v1@"+digestA,
			"  csi-snapshotter: Not A Reference",
			"  csi-provisioner: registry.example.com/csi-provisioner:v9@"+digestA),
	}, nil)
	if res := resolveWith(t, r, CSIProvisioner); res.From != SourceOverride {
		t.Errorf("the valid override: %+v", res)
	}
	if res := resolveWith(t, r, CSISnapshotter); res.From == SourceOverride {
		t.Errorf("the override that does not parse applied: %+v", res)
	}
	reasons := map[Name]IssueReason{}
	for _, i := range r.OverrideIssues(t.Context()) {
		reasons[i.Entry] = i.Reason
	}
	if reasons["no-such-entry"] != IssueNoEntry || reasons[CSISnapshotter] != IssueInvalidReference {
		t.Errorf("issues = %v", reasons)
	}
}

func TestAnOverridesKeyThatIsNotYAMLAppliesNothing(t *testing.T) { // U-44, U-45
	for _, data := range []string{"images: [not, a, map", "images: {}\n", ""} {
		r := withOverrides(t, Config{}, map[string]string{OverridesKey: data}, nil)
		if res := resolveWith(t, r, CSIProvisioner); res.From == SourceOverride {
			t.Errorf("%q: an override applied: %+v", data, res)
		}
	}
	r := withOverrides(t, Config{}, map[string]string{OverridesKey: "images: [not, a, map"}, nil)
	if issues := r.OverrideIssues(t.Context()); len(issues) != 1 || issues[0].Reason != IssueInvalidKey {
		t.Errorf("issues = %+v, want the key reported once", issues)
	}
}

func TestAClusterKeyDecidesForItsClusterAlone(t *testing.T) { // U-82, U-83, U-84
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey:                        overridesYAML("  ultra: quay.io/simplyblock-io/ultra:26.4.1@" + digestA),
		"storage.production-overrides.yaml": overridesYAML("  ultra: quay.io/simplyblock-io/ultra:26.4.2@" + digestB),
	}, nil)
	if res := resolveUltra(t, r, production); res.From != SourceClusterOverride || res.Digest != digestB {
		t.Errorf("production: %+v, want its key", res)
	}
	if res := resolveUltra(t, r, staging); res.From != SourceOverride || res.Digest != digestA {
		t.Errorf("staging: %+v, want overrides.yaml", res)
	}
	if res := resolveWith(t, r, Name(Ultra)); res.From != SourceOverride {
		t.Errorf("the installation's resolution: %+v, want overrides.yaml", res)
	}
	plain := withOverrides(t, Config{}, map[string]string{}, nil)
	if res := resolveUltra(t, plain, staging); res.From != SourceDefault {
		t.Errorf("no override at all: %+v, want the release's", res)
	}
}

func TestClustersOfOneNameInTwoNamespacesAreIndependent(t *testing.T) { // U-85
	r := withOverrides(t, Config{}, map[string]string{
		"a.production-overrides.yaml": overridesYAML("  ultra: quay.io/simplyblock-io/ultra:a@" + digestA),
		"b.production-overrides.yaml": overridesYAML("  ultra: quay.io/simplyblock-io/ultra:b@" + digestB),
	}, nil)
	a := resolveUltra(t, r, client.ObjectKey{Namespace: "a", Name: "production"})
	b := resolveUltra(t, r, client.ObjectKey{Namespace: "b", Name: "production"})
	if a.Digest != digestA || b.Digest != digestB {
		t.Errorf("a = %+v, b = %+v", a, b)
	}
}

func TestClusterKeyNames(t *testing.T) { // U-86, U-87
	for key, want := range map[string]string{
		"a.b.c-overrides.yaml":         "a/b.c",
		"a.x-overrides-overrides.yaml": "a/x-overrides",
		"x-overrides.yaml":             "",
		"a.-overrides.yaml":            "",
		".x-overrides.yaml":            "",
		"a.x.yaml":                     "",
	} {
		got, ok := ParseClusterKey(key)
		if (want == "") == ok || (ok && got.String() != want) {
			t.Errorf("ParseClusterKey(%q) = %v, %v, want %q", key, got, ok, want)
		}
	}
	if got := ClusterKey(production); got != "storage.production-overrides.yaml" {
		t.Errorf("ClusterKey = %q", got)
	}
}

func TestAClusterKeyNamingAnInstallationEntryIsIgnored(t *testing.T) { // U-88
	r := withOverrides(t, Config{}, map[string]string{
		"storage.production-overrides.yaml": overridesYAML("  csi-provisioner: registry.example.com/x:v1@" + digestA),
		"not-a-cluster-key.yaml":            overridesYAML("  ultra: registry.example.com/x:v1@" + digestA),
	}, nil)
	reasons := map[IssueReason]bool{}
	for _, i := range r.OverrideIssues(t.Context()) {
		reasons[i.Reason] = true
	}
	if !reasons[IssueInstallationEntry] || !reasons[IssueUnknownKey] {
		t.Errorf("issues = %v, want the installation entry and the unknown key", reasons)
	}
	if res := resolveWith(t, r, CSIProvisioner); res.From != SourceDefault {
		t.Errorf("csi-provisioner = %+v, want the installation's resolution", res)
	}
}

func TestTheInstallationsKeyDecidesBeforeADocumentsKey(t *testing.T) { // U-120, I-54 (resolver half)
	r := withOverrides(t, Config{}, map[string]string{
		"storage.production-overrides.yaml": overridesYAML("  ultra: quay.io/simplyblock-io/ultra:mine@" + digestA),
	}, map[string]string{
		"storage.production-overrides.yaml": "writtenBy: ClusterDeploymentConfig/storage/production\n" +
			overridesYAML("  ultra: quay.io/simplyblock-io/ultra:doc@"+digestB),
		"storage.staging-overrides.yaml": "writtenBy: ClusterDeploymentConfig/storage/staging\n" +
			overridesYAML("  ultra: quay.io/simplyblock-io/ultra:doc@"+digestB),
		DefaultsKey: "release: v26.4.0\n",
	})
	if res := resolveUltra(t, r, production); res.Digest != digestA {
		t.Errorf("production: %+v, want the installation's key", res)
	}
	if res := resolveUltra(t, r, staging); res.From != SourceClusterOverride || res.Digest != digestB {
		t.Errorf("staging: %+v, want the document's key", res)
	}
	if issues := r.OverrideIssues(t.Context()); len(issues) != 0 {
		t.Errorf("writtenBy or the operator's own keys were reported: %v", issues)
	}
}

func TestTheEnvironmentOverridesApplyOnlyWithoutTheConfigMap(t *testing.T) { // U-130
	env := map[Name]string{NUMAPlugin: "registry.example.com/numa:v9@" + digestA}
	without := withOverrides(t, Config{EnvOverrides: env}, nil, nil)
	if res := resolveWith(t, without, NUMAPlugin); res.From != SourceOverride {
		t.Errorf("no ConfigMap: %+v, want the variable", res)
	}
	with := withOverrides(t, Config{EnvOverrides: env}, map[string]string{}, nil)
	if res := resolveWith(t, with, NUMAPlugin); res.From != SourceDefault {
		t.Errorf("with the ConfigMap: %+v, want the variable unread", res)
	}
}

// resolveUltra resolves ultra, the test list's one entry of scope
// StorageCluster, for a cluster.
func resolveUltra(t *testing.T, r *Resolver, key client.ObjectKey) Resolution {
	t.Helper()
	res, err := r.ResolveForCluster(t.Context(), key, Ultra)
	if err != nil {
		t.Fatalf("ResolveForCluster(%s): %v", key, err)
	}
	return res
}

// aCluster is a StorageCluster, pinning ultra in its own spec when an SPDK image is given.
func aCluster(key client.ObjectKey, spdk string) *v1alpha2.StorageCluster {
	sc := &v1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	if spdk != "" {
		sc.Spec.StorageNodes = &v1alpha2.StorageNodesSpec{SpdkImage: crdtypes.ImageReference(spdk)}
	}
	return sc
}

func TestAStorageClustersOwnFieldBeatsItsKey(t *testing.T) { // U-89
	r := withOverrides(t, Config{}, map[string]string{
		"storage.production-overrides.yaml": overridesYAML("  ultra: quay.io/simplyblock-io/ultra:key@" + digestA),
	}, nil)
	res, err := r.ResolveForCluster(t.Context(), production, Ultra,
		For(aCluster(production, "quay.io/simplyblock-io/ultra:own@"+digestB)))
	if err != nil {
		t.Fatal(err)
	}
	if res.From != SourceSpec || res.Digest != digestB {
		t.Errorf("%+v, want the cluster's own field", res)
	}
}

func TestAllListsAClusterOnlyForWhatItsKeyChanges(t *testing.T) { // U-91
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey:                        overridesYAML("  ultra: quay.io/simplyblock-io/ultra:all@" + digestA),
		"storage.production-overrides.yaml": overridesYAML("  ultra: quay.io/simplyblock-io/ultra:prod@" + digestB),
		"storage.staging-overrides.yaml":    overridesYAML("  ultra: quay.io/simplyblock-io/ultra:all@" + digestA),
	}, nil)
	all, err := r.All(t.Context(), liveClient(t, aCluster(production, ""), aCluster(staging, "")))
	if err != nil {
		t.Fatal(err)
	}
	if res := all.Clusters["storage/production"][Name(Ultra)]; res.From != SourceClusterOverride || res.Digest != digestB {
		t.Errorf("production: %+v", all.Clusters["storage/production"])
	}
	if _, ok := all.Clusters["storage/staging"]; ok {
		t.Errorf("staging, whose key repeats the installation's image, is listed: %v", all.Clusters["storage/staging"])
	}
}

func TestInspectReportsTheConfigMapsIgnoredOverrides(t *testing.T) {
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey: overridesYAML("  no-such-entry: registry.example.com/x:v1@" + digestA),
	}, nil)
	all, err := r.All(t.Context(), liveClient(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Ignored) != 1 || !strings.Contains(all.Ignored[0], "no-such-entry") {
		t.Errorf("ignored = %v", all.Ignored)
	}
}

// notStarted is a reader whose cache has not started.
type notStarted struct{ client.Reader }

func (notStarted) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return &cache.ErrCacheNotStarted{}
}

func overridesConfigMap(namespace string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: OverridesConfigMap}, Data: data}
}

func TestTheConfigMapReader(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	data, err := (&ConfigMapOverrides{Reader: empty, Namespace: "simplyblock"}).Read(t.Context())
	if err != nil || data.OverridesPresent || data.Version == "" {
		t.Errorf("no ConfigMaps: %+v, %v", data, err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		overridesConfigMap("simplyblock", map[string]string{OverridesKey: "images: {}"}),
		overridesConfigMap("elsewhere", map[string]string{OverridesKey: "images: {ultra: x}"}),
	).Build()
	source := &ConfigMapOverrides{Reader: c, Namespace: "simplyblock"}
	data, err = source.Read(t.Context())
	if err != nil || !data.OverridesPresent || data.Overrides[OverridesKey] != "images: {}" {
		t.Errorf("the operator's namespace: %+v, %v", data, err)
	}
	before := data.Version
	cm := &corev1.ConfigMap{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "simplyblock", Name: OverridesConfigMap}, cm); err != nil {
		t.Fatal(err)
	}
	cm.Data[OverridesKey] = "images: {ultra: y}"
	if err := c.Update(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	if data, _ = source.Read(t.Context()); data.Version == before {
		t.Error("an update left the version unchanged")
	}

	fallback := &ConfigMapOverrides{Reader: notStarted{}, Fallback: c, Namespace: "simplyblock"}
	if data, err := fallback.Read(t.Context()); err != nil || !data.OverridesPresent {
		t.Errorf("before the cache starts: %+v, %v", data, err)
	}
}

// An override bypasses every alternative, the channel's and the served
// group version's.
func TestAnOverrideBypassesEveryAlternative(t *testing.T) { // U-27
	override := "registry.example.com/x:v9@" + digestA
	r := withOverrides(t, Config{
		Channel: "OpenShiftCertified", Distribution: inventory.DistributionOpenShift,
		Newest: serving("groupsnapshot.storage.k8s.io/v1beta2").newest,
	}, map[string]string{
		OverridesKey: overridesYAML("  csi-provisioner: "+override, "  csi-snapshotter: "+override),
	}, nil)
	for _, name := range []Name{CSIProvisioner, CSISnapshotter} {
		if res := resolveWith(t, r, name); res.From != SourceOverride || res.Image != override {
			t.Errorf("%s = %+v, want the override over its matching alternative", name, res)
		}
	}
}

// A query override stands in for overrides.yaml, so a cluster's key still
// decides for its cluster (§6.6, §8.7).
func TestAQueryOverrideRanksBelowAClustersKey(t *testing.T) {
	r := withOverrides(t, Config{}, map[string]string{
		"storage.production-overrides.yaml": overridesYAML("  ultra: quay.io/simplyblock-io/ultra:prod@" + digestB),
	}, nil)
	got, err := r.Inspect(t.Context(), liveClient(t, aCluster(production, "")), Query{
		Overrides: map[Name]string{Name(Ultra): "quay.io/simplyblock-io/ultra:query@" + digestA},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := got.Clusters["storage/production"][Name(Ultra)]; res.Digest != digestB {
		t.Errorf("production = %+v, want its key over the query's override", got.Clusters["storage/production"])
	}
}

// Clusters lists what a cluster's keys change, and a cluster's own spec image
// only under objects.
func TestClustersListsKeysNotSpecImages(t *testing.T) { // U-91
	r := withOverrides(t, Config{}, map[string]string{}, nil)
	all, err := r.All(t.Context(), liveClient(t, aCluster(production, "quay.io/simplyblock-io/ultra:own@"+digestA)))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := all.Clusters["storage/production"]; ok {
		t.Errorf("clusters lists a spec image: %v", all.Clusters)
	}
	if _, ok := all.Objects["StorageCluster/storage/production"]; !ok {
		t.Error("the cluster's spec image is not under objects")
	}
}

func TestUnknownFieldsInAKeyAreReported(t *testing.T) {
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey: "csi-provisioner: registry.example.com/x:v1@" + digestA + "\n",
	}, nil)
	if issues := r.OverrideIssues(t.Context()); len(issues) != 1 || issues[0].Reason != IssueInvalidKey {
		t.Errorf("issues = %+v, want the key reported", issues)
	}
}

// failingOverrides is a reader that cannot read the ConfigMaps.
type failingOverrides struct{}

func (failingOverrides) Read(context.Context) (OverrideData, error) {
	return OverrideData{}, errors.New("forbidden")
}

func TestAFailedReadIsReportedAsOne(t *testing.T) {
	r := newResolver(t, Config{Overrides: failingOverrides{}})
	issues := r.OverrideIssues(t.Context())
	if len(issues) != 1 || issues[0].Reason != IssueReadFailed || strings.Contains(issues[0].String(), "YAML") {
		t.Errorf("issues = %+v", issues)
	}
}

func TestEnvironmentIssuesAreReportedOnlyWhileTheVariablesAreRead(t *testing.T) { // U-130
	env := map[Name]string{NUMAPlugin: "Not A Reference"}
	read := withOverrides(t, Config{EnvOverrides: env}, nil, nil)
	if all, _ := read.All(t.Context(), liveClient(t)); len(all.Ignored) != 1 {
		t.Errorf("without the ConfigMap: ignored = %v, want the variable's error", all.Ignored)
	}
	unread := withOverrides(t, Config{EnvOverrides: env}, map[string]string{}, nil)
	if all, _ := unread.All(t.Context(), liveClient(t)); len(all.Ignored) != 0 {
		t.Errorf("with the ConfigMap: ignored = %v, want nothing from the unread variable", all.Ignored)
	}
}

func TestMisnamedKeysAreReported(t *testing.T) { // U-86
	r := withOverrides(t, Config{}, map[string]string{
		"x-overrides.yaml":  overridesYAML("  ultra: registry.example.com/u:v1@" + digestA),
		"a.-overrides.yaml": overridesYAML("  ultra: registry.example.com/u:v1@" + digestA),
	}, nil)
	n := 0
	for _, i := range r.OverrideIssues(t.Context()) {
		if i.Reason == IssueUnknownKey {
			n++
		}
	}
	if n != 2 {
		t.Errorf("%d unknown keys reported, want both", n)
	}
}

func TestWrittenByInOverridesYAMLIsIgnored(t *testing.T) { // U-120
	r := withOverrides(t, Config{}, map[string]string{
		OverridesKey: "writtenBy: ClusterDeploymentConfig/storage/production\n" +
			overridesYAML("  csi-provisioner: registry.example.com/x:v9@"+digestA),
	}, nil)
	if res := resolveWith(t, r, CSIProvisioner); res.From != SourceOverride {
		t.Errorf("%+v, want the override applied", res)
	}
	if issues := r.OverrideIssues(t.Context()); len(issues) != 0 {
		t.Errorf("writtenBy was reported: %v", issues)
	}
}

// node-agent per cluster takes the control plane's image as the installation's
// does, so a cluster is listed only where its keys change the agent.
func TestTheClusterViewOfTheNodeAgentFollowsTheControlPlane(t *testing.T) {
	r := baseResolver(t, Config{})
	cp := &v1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: "simplyblock"}}
	cp.Spec.Source.Local = &v1alpha2.LocalControlPlane{Image: "registry.example.com/simplyblock:9.9.9"}
	all, err := r.All(t.Context(), liveClient(t, cp, aCluster(production, "")))
	if err != nil {
		t.Fatal(err)
	}
	if res, ok := all.Clusters["storage/production"][Name(NodeAgent)]; ok {
		t.Errorf("production lists node-agent %+v, which only the control plane decides", res)
	}
}
