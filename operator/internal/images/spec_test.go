// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Spec images: an image the spec of a reconciled object sets, read through the
// generated SpecSource table, and the control plane's image as node-agent's
// default (design-image-list.md §6.4).

package images

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/crdtypes"
	"github.com/simplyblock/atlas/inventory"

	"github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// baseResolver resolves from the repository's base file.
func baseResolver(t *testing.T, cfg Config) *Resolver {
	t.Helper()
	cfg.ListPath = baseFilePath
	return newResolver(t, cfg)
}

func resolveWith(t *testing.T, r *Resolver, name Name, opts ...Option) Resolution {
	t.Helper()
	res, err := r.Resolve(t.Context(), name, opts...)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", name, err)
	}
	return res
}

func driverWith(provisioner string) *v1alpha2.SimplyblockDriver {
	d := &v1alpha2.SimplyblockDriver{ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: "simplyblock"}}
	d.Spec.SidecarImages.Provisioner = crdtypes.ImageReference(provisioner)
	return d
}

func TestASpecImageWinsOverAnOverride(t *testing.T) { // U-32
	r := baseResolver(t, Config{EnvOverrides: map[Name]string{CSIProvisioner: "registry.example.com/csi-provisioner:v6"}})
	res := resolveWith(t, r, CSIProvisioner, For(driverWith("registry.example.com/csi-provisioner:v9.9.9")))
	if res.Image != "registry.example.com/csi-provisioner:v9.9.9" || res.From != SourceSpec {
		t.Errorf("got %+v, want the spec image", res)
	}
}

func TestASpecImageIsDeployedAsWritten(t *testing.T) { // U-108
	r := baseResolver(t, Config{MirrorRegistry: "mirror.example.com"})
	without := resolveWith(t, r, CSIProvisioner)
	if empty := resolveWith(t, r, CSIProvisioner, For(driverWith(""))); empty != without {
		t.Errorf("an empty field changed the resolution: %+v, want %+v", empty, without)
	}
	image := "registry.example.com/csi-provisioner:v9@" + digestA
	res := resolveWith(t, r, CSIProvisioner, For(driverWith(image)))
	if res.Image != image || res.Unmirrored != image || res.Digest != digestA || res.Rollout != RolloutAuto {
		t.Errorf("got %+v, want the field unmirrored with its digest and the entry's rollout", res)
	}
}

func TestTheFirstObjectSettingTheEntryWins(t *testing.T) { // U-110
	r := baseResolver(t, Config{})
	cluster := &v1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "production"},
		Spec: v1alpha2.StorageClusterSpec{StorageNodes: &v1alpha2.StorageNodesSpec{}}}
	node := &v1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "node-1"}}
	key := client.ObjectKeyFromObject(cluster)

	resolveUltra := func() Resolution {
		res, err := r.ResolveForCluster(t.Context(), key, Ultra, For(node), For(cluster))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// The base file is a development build's list, so the default is ultra's
	// development reference.
	if res := resolveUltra(); res.From != SourceDevelopment {
		t.Errorf("neither sets it: %+v", res)
	}
	cluster.Spec.StorageNodes.SpdkImage = "quay.io/simplyblock-io/ultra:cluster"
	if res := resolveUltra(); res.Image != "quay.io/simplyblock-io/ultra:cluster" || res.From != SourceSpec {
		t.Errorf("the cluster sets it: %+v", res)
	}
	node.Spec.Config.SpdkImage = "quay.io/simplyblock-io/ultra:node"
	if res := resolveUltra(); res.Image != "quay.io/simplyblock-io/ultra:node" {
		t.Errorf("both set it: %+v, want the node's", res)
	}
}

func TestForWithAnUndeclaredKindFails(t *testing.T) { // U-111
	r := baseResolver(t, Config{})
	if _, err := r.Resolve(t.Context(), CSIProvisioner, For(&corev1.ConfigMap{})); err == nil {
		t.Error("Resolve accepted a kind the SpecSource table does not declare")
	}
}

func TestARejectionHoldsAgainstASpecImage(t *testing.T) { // U-112
	list := `version: 1
images:
  csi-provisioner:
    image: quay.io/simplyblock-io/csi-provisioner:v5.1.0
    alternatives:
      - environment: OpenShift
        reject: true
`
	r := newResolver(t, Config{ListPath: writeList(t, list), Distribution: inventory.DistributionOpenShift})
	_, err := r.Resolve(t.Context(), CSIProvisioner, For(driverWith("registry.example.com/csi-provisioner:v9")))
	if !errors.Is(err, ErrRejected) {
		t.Errorf("err = %v, want ErrRejected", err)
	}
}

func TestEveryFieldOfTheTableResolvesItsEntry(t *testing.T) { // U-121
	r := baseResolver(t, Config{})
	image := "registry.example.com/any:v1"
	every := crdtypes.ImageReference(image)
	driver := &v1alpha2.SimplyblockDriver{Spec: v1alpha2.SimplyblockDriverSpec{
		Image: every,
		SidecarImages: v1alpha2.SidecarImages{
			Provisioner: every, Attacher: every, Resizer: every, Snapshotter: every,
			HealthMonitor: every, NodeDriverRegistrar: every, CSIAddons: every,
		},
	}}
	driver.Spec.PNFS.MDS = &v1alpha2.DriverPNFSMDS{Image: every}
	objects := []client.Object{
		driver,
		&v1alpha2.ControlPlane{Spec: v1alpha2.ControlPlaneSpec{Source: v1alpha2.ControlPlaneSource{
			Local: &v1alpha2.LocalControlPlane{Image: crdtypes.ImageReference(image)}}}},
		&v1alpha2.StorageCluster{Spec: v1alpha2.StorageClusterSpec{
			StorageNodes:            &v1alpha2.StorageNodesSpec{Image: crdtypes.ImageReference(image), SpdkImage: crdtypes.ImageReference(image)},
			VolumeMigrationSettings: &v1alpha2.VolumeMigrationSettings{RebalancerImage: ptr.To(image)}}},
		&v1alpha2.StorageNode{Spec: v1alpha2.StorageNodeSpec{Config: v1alpha2.StorageNodeConfig{SpdkImage: image}}},
		&v1alpha2.ObjectStore{Spec: v1alpha2.ObjectStoreSpec{Image: crdtypes.ImageReference(image)}},
	}
	for gk, source := range specSources {
		for _, obj := range objects {
			kind := strings.TrimPrefix(fmt.Sprintf("%T", obj), "*v1alpha2.")
			if kind != gk.Kind {
				continue
			}
			for name := range source.Images(obj) {
				res := resolveWith(t, r, name, For(obj))
				if res.Image != image || res.From != SourceSpec {
					t.Errorf("%s sets %s: %+v", gk.Kind, name, res)
				}
			}
		}
	}
	// Every marked field of the API: the seven sidecars, the plugin, and the
	// metadata server of the driver, and one field per other entry.
	resolved := 0
	for _, obj := range objects {
		source, ok := SpecSourceOf(obj)
		if !ok {
			t.Fatalf("%T has no SpecSource", obj)
		}
		resolved += len(source.Images(obj))
	}
	if want := 9 + 1 + 3 + 1 + 1; resolved != want {
		t.Errorf("the table reads %d images from objects setting every field, want %d", resolved, want)
	}
}

func TestTheNodeAgentFollowsTheControlPlaneBelowEveryOverride(t *testing.T) { // U-125, U-126, U-181
	local := &v1alpha2.ControlPlane{Spec: v1alpha2.ControlPlaneSpec{Source: v1alpha2.ControlPlaneSource{
		Local: &v1alpha2.LocalControlPlane{Image: "quay.io/simplyblock-io/simplyblock:local"}}}}
	managed := &v1alpha2.ControlPlane{Spec: v1alpha2.ControlPlaneSpec{Source: v1alpha2.ControlPlaneSource{
		Managed: &v1alpha2.ManagedControlPlane{StorageNodeImage: "quay.io/simplyblock-io/simplyblock:managed"}}}}
	cluster := &v1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "a"},
		Spec: v1alpha2.StorageClusterSpec{StorageNodes: &v1alpha2.StorageNodesSpec{}}}
	key := client.ObjectKeyFromObject(cluster)

	resolveAgent := func(r *Resolver, cp client.Object) Resolution {
		res, err := r.ResolveForCluster(t.Context(), key, NodeAgent, For(cluster), DefaultFrom(cp))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	r := baseResolver(t, Config{})
	if res := resolveAgent(r, local); res.Image != "quay.io/simplyblock-io/simplyblock:local" || res.From != SourceControlPlane {
		t.Errorf("local: %+v", res)
	}
	if res := resolveAgent(r, managed); res.Image != "quay.io/simplyblock-io/simplyblock:managed" || res.From != SourceControlPlane {
		t.Errorf("managed: %+v", res)
	}
	if res := resolveAgent(r, &v1alpha2.ControlPlane{}); res.From != SourceDefault {
		t.Errorf("a control plane naming no image: %+v, want the list's", res)
	}

	overridden := baseResolver(t, Config{EnvOverrides: map[Name]string{Name(NodeAgent): "registry.example.com/simplyblock:pinned"}})
	if res := resolveAgent(overridden, local); res.Image != "registry.example.com/simplyblock:pinned" || res.From != SourceOverride {
		t.Errorf("an override under a local control plane: %+v, want the override", res)
	}

	cluster.Spec.StorageNodes.Image = "quay.io/simplyblock-io/simplyblock:cluster"
	if res := resolveAgent(overridden, local); res.Image != "quay.io/simplyblock-io/simplyblock:cluster" || res.From != SourceSpec {
		t.Errorf("the cluster's field: %+v", res)
	}
}

func TestDefaultFromAppliesToNodeAgentAlone(t *testing.T) {
	// An override of the entry does not hide the misuse.
	r := baseResolver(t, Config{EnvOverrides: map[Name]string{CSIProvisioner: "registry.example.com/csi-provisioner:v9"}})
	local := &v1alpha2.ControlPlane{Spec: v1alpha2.ControlPlaneSpec{Source: v1alpha2.ControlPlaneSource{
		Local: &v1alpha2.LocalControlPlane{Image: "quay.io/simplyblock-io/simplyblock:local"}}}}
	if _, err := r.Resolve(t.Context(), CSIProvisioner, DefaultFrom(local)); err == nil {
		t.Error("DefaultFrom applied to csi-provisioner")
	}
}

// A spec image is deployed as written, even one the reference grammar
// refuses: the CRD admitted it, and the deployment did before the list.
func TestASpecImageThatDoesNotParseIsDeployedAsWritten(t *testing.T) {
	r := baseResolver(t, Config{})
	const odd = "registry.example.com/Team/csi-provisioner:v9"
	res := resolveWith(t, r, CSIProvisioner, For(driverWith(odd)))
	if res.Image != odd || res.From != SourceSpec {
		t.Errorf("got %+v, want %s as written", res, odd)
	}
}

func TestTheObjectStoreGatewayDefault(t *testing.T) { // U-167
	r := baseResolver(t, Config{})
	store := &v1alpha2.ObjectStore{}
	if res := resolveWith(t, r, ObjectStoreGateway, For(store)); res.From != SourceDefault || res.Image == "" {
		t.Errorf("an empty spec.image: %+v", res)
	}
	store.Spec.Image = "registry.example.com/gateway:v2"
	if res := resolveWith(t, r, ObjectStoreGateway, For(store)); res.Image != "registry.example.com/gateway:v2" || res.From != SourceSpec {
		t.Errorf("spec.image set: %+v", res)
	}
}

func TestTheTableKeysEveryScopeByName(t *testing.T) { // U-90 (table)
	gk := schema.GroupKind{Group: v1alpha2.GroupVersion.Group, Kind: "StorageCluster"}
	cluster := &v1alpha2.StorageCluster{Spec: v1alpha2.StorageClusterSpec{
		StorageNodes: &v1alpha2.StorageNodesSpec{SpdkImage: "quay.io/simplyblock-io/ultra:x"}}}
	if got := specSources[gk].Images(cluster)[Name(Ultra)]; got != "quay.io/simplyblock-io/ultra:x" {
		t.Errorf("the table keys ultra as %q", got)
	}
}
