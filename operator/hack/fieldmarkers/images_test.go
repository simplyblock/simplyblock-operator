// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the image table the generator writes from the +simplyblock:image
// markers (design-image-list.md §6.4): the fields it reaches, the refusals,
// and the committed file against the API.

package main

import (
	"bytes"
	"os"
	"reflect"
	"strings"
	"testing"
)

const fixtureList = "testdata/imagefields/images.yaml"

func TestTheImageTableReachesEveryMarkedField(t *testing.T) { // U-162
	src, err := renderImages(fixtureList, "./testdata/imagefields/...")
	if err != nil {
		t.Fatalf("renderImages: %v", err)
	}
	text := strings.Join(strings.Fields(string(src)), " ")
	for _, want := range []string{
		`{Group: "fixture.simplyblock.io", Kind: "Gadget"}`,
		`return &v1.GadgetList{}`,
		`set(out, string(o.Spec.Image), "spdkcsi")`,
		`set(out, string(o.Spec.ControlImage), "simplyblock", "node-agent")`,
		`set(out, string(o.Spec.Base.SpdkImage), "ultra")`,
		`set(out, string(p1.Provisioner), "csi-provisioner")`,
		`set(out, string(*p1), "rebalancer")`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the table lacks %q:\n%s", want, src)
		}
	}
	for _, unwanted := range []string{"Slots", "Status"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("the table reads %s:\n%s", unwanted, src)
		}
	}
}

func TestAMarkerNamingNoEntryFails(t *testing.T) { // U-163
	_, err := renderImages(fixtureList, "./testdata/imageunknown/...")
	if err == nil || !strings.Contains(err.Error(), "spdk-csi") {
		t.Fatalf("err = %v, want one naming the unknown entry", err)
	}
}

func TestAnUnmarkedSpecImageFieldFails(t *testing.T) { // U-164
	_, err := renderImages(fixtureList, "./testdata/imageunmarked/...")
	if err == nil || !strings.Contains(err.Error(), "spec.pluginImage") {
		t.Fatalf("err = %v, want one naming spec.pluginImage", err)
	}
	// A field of the image reference type is an image field whatever its
	// name, as the sidecars of SimplyblockDriver are.
	if !strings.Contains(err.Error(), "spec.liveness") {
		t.Errorf("err = %v, want one naming spec.liveness too", err)
	}
}

func TestAMarkedFieldBelowAListFails(t *testing.T) {
	_, err := renderImages(fixtureList, "./testdata/imagelisted/...")
	if err == nil || !strings.Contains(err.Error(), "spec.nodes.spdkImage") {
		t.Fatalf("err = %v, want one naming spec.nodes.spdkImage", err)
	}
}

// The committed table is what the API's markers produce, so a marker or an
// image field changed without regenerating fails here and in CI's drift check.
func TestTheCommittedImageTableMatchesTheAPI(t *testing.T) { // U-165, U-166
	t.Chdir("../..")
	want, err := renderImages("../images.yaml", "./api/v1alpha2/...")
	if err != nil {
		t.Fatalf("renderImages: %v", err)
	}
	got, err := os.ReadFile("internal/images/zz_generated.spec.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("internal/images/zz_generated.spec.go is stale: run `make -C operator generate`")
	}
	for _, exempt := range []string{"DeploymentImages", "Upgrade", "Status"} {
		if strings.Contains(string(want), exempt) {
			t.Errorf("the table reads %s, which carries +simplyblock:image=- or is status", exempt)
		}
	}
}

// The annotation pass reads past the image markers: they are no CRD
// annotation, and a package carrying them still yields its other markers.
func TestTheAnnotationPassIgnoresImageMarkers(t *testing.T) {
	kinds, managed, err := collect("./testdata/imagefields/...")
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(managed) != 0 {
		t.Errorf("image markers became operator-managed fields: %v", managed)
	}
	want := Kinds{"fixture.simplyblock.io/Gadget": {markerInvisible: {"v1": {"spec.image"}}}}
	if !reflect.DeepEqual(kinds, want) {
		t.Errorf("annotations = %v, want only the invisible marker beside the image marker", kinds)
	}
}
