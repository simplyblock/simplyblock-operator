// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The images subcommand (design-image-list.md §6.6): list without a cluster,
// and the query resolve builds from its flags.

package main

import (
	"bytes"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"

	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

func listed(t *testing.T, args ...string) map[images.Name]images.Resolution {
	t.Helper()
	var out bytes.Buffer
	args = append([]string{"--list", imagestest.BaseFile(), "--operator-image", imagestest.OperatorImage}, args...)
	if err := imagesList(args, &out); err != nil {
		t.Fatalf("images list %v: %v", args, err)
	}
	var got map[images.Name]images.Resolution
	if err := yaml.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("the output is not the resolutions as YAML: %v\n%s", err, out.String())
	}
	return got
}

func TestImagesListResolvesAStatedEnvironment(t *testing.T) { // U-140
	got := listed(t, "--environment", "OpenShift", "--served", "groupsnapshot.storage.k8s.io/v1")
	if res := got[images.CSISnapshotter]; res.Image != "quay.io/simplyblock-io/csi-snapshotter:v8.7.0" {
		t.Errorf("csi-snapshotter = %+v, want v8.7.0 on a cluster serving v1", res)
	}
	if res := got[images.SnapshotController]; !res.Rejected {
		t.Errorf("snapshot-controller = %+v, want rejected on OpenShift", res)
	}
	if _, ok := got[images.EBSCSIDriver]; ok {
		t.Error("an EKS-only entry is listed for OpenShift")
	}
}

func TestImagesListUnderTheCertifiedChannel(t *testing.T) { // U-152
	got := listed(t, "--environment", "OpenShift", "--channel", "OpenShiftCertified")
	for name, res := range got {
		if res.Rejected {
			continue
		}
		if !strings.HasPrefix(res.Image, "registry.connect.redhat.com/") &&
			!strings.HasPrefix(res.Image, "registry.redhat.io/") {
			t.Errorf("%s = %s, on neither Red Hat registry", name, res.Image)
		}
	}
}

func TestImagesListRefusesAnUnknownEnvironment(t *testing.T) {
	var out bytes.Buffer
	if err := imagesList([]string{"--list", imagestest.BaseFile(), "--environment", "Plan9"}, &out); err == nil {
		t.Error("an unknown environment was accepted")
	}
}

func TestImagesResolveReadsObjectsFromStandardInput(t *testing.T) { // U-141
	manifest := `apiVersion: storage.simplyblock.io/v1alpha2
kind: SimplyblockDriver
metadata:
  name: simplyblock
  namespace: simplyblock
spec:
  sidecarImages:
    provisioner: registry.example.com/csi-provisioner:v9
`
	args := []string{"--object-file", "-", "--override", "csi-attacher=registry.example.com/csi-attacher:v9"}
	q, _, err := resolveQuery(args, strings.NewReader(manifest))
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Objects) != 1 || q.Objects[0].GetName() != "simplyblock" {
		t.Fatalf("query objects = %v", q.Objects)
	}
	if q.Overrides[images.CSIAttacher] != "registry.example.com/csi-attacher:v9" {
		t.Errorf("query overrides = %v", q.Overrides)
	}
	r := imagestest.Resolver(t)
	got, err := r.Inspect(t.Context(), emptyReader(t), q)
	if err != nil {
		t.Fatal(err)
	}
	driver := got.Objects["SimplyblockDriver/simplyblock/simplyblock"]
	if res := driver[images.CSIProvisioner]; res.From != images.SourceSpec {
		t.Errorf("the object from standard input: %+v", res)
	}
}

// emptyReader is a client of a cluster holding no object.
func emptyReader(t *testing.T) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := simplyblockv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).Build()
}

func TestImagesResolveReadsListsAndSkipsCommentDocuments(t *testing.T) {
	manifest := `# a comment-only document
---
apiVersion: v1
kind: List
items:
  - apiVersion: storage.simplyblock.io/v1alpha2
    kind: SimplyblockDriver
    metadata: {name: a, namespace: simplyblock}
  - apiVersion: storage.simplyblock.io/v1alpha2
    kind: SimplyblockDriver
    metadata: {name: b, namespace: simplyblock}
---
# another
`
	q, _, err := resolveQuery([]string{"--object-file", "-"}, strings.NewReader(manifest))
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Objects) != 2 {
		t.Errorf("objects = %d, want the two items of the list", len(q.Objects))
	}
}

func TestImagesResolveFillsTheNamespaceAndReadsStandardInputOnce(t *testing.T) {
	manifest := "apiVersion: storage.simplyblock.io/v1alpha2\nkind: SimplyblockDriver\nmetadata: {name: a}\n"
	args := []string{"--namespace", "simplyblock", "--object-file", "-"}
	q, _, err := resolveQuery(args, strings.NewReader(manifest))
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Objects) != 1 || q.Objects[0].GetNamespace() != "simplyblock" {
		t.Errorf("objects = %v, want one in simplyblock", q.Objects)
	}
	twice := []string{"--object-file", "-", "--object-file", "-"}
	if _, _, err := resolveQuery(twice, strings.NewReader(manifest)); err == nil {
		t.Error("standard input was accepted twice")
	}
}

func TestImagesResolveTakesTheOperatorNamespace(t *testing.T) {
	_, ns, err := resolveQuery([]string{"--operator-namespace", "storage-system"}, strings.NewReader(""))
	if err != nil || ns != "storage-system" {
		t.Errorf("namespace = %q, %v", ns, err)
	}
	if _, ns, _ := resolveQuery(nil, strings.NewReader("")); ns == "" {
		t.Error("no namespace without the flag")
	}
}
