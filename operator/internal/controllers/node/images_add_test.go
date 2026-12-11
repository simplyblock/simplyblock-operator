// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A storage node starts on the images resolved.yaml records for its cluster,
// never on the defaults the control plane would pick itself: the node-add call
// carries the resolved ultra and spdk-proxy, and they are the node's desired
// images from its first reading.

package node

import (
	"context"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/crdtypes"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

const (
	overriddenUltra   = "registry.example.com/ultra:main-latest"
	controlPlaneImage = "registry.example.com/simplyblock:main"
)

// theControlPlane is the singleton ControlPlane running controlPlaneImage.
func theControlPlane() *simplyblockv1alpha2.ControlPlane {
	cp := &simplyblockv1alpha2.ControlPlane{}
	cp.Namespace, cp.Name = opsNamespace, SingletonControlPlaneName
	cp.Spec.Source.Local = &simplyblockv1alpha2.LocalControlPlane{Image: crdtypes.ImageReference(controlPlaneImage)}
	return cp
}

// Regression: on the Talos lab every node was added without an image, so the
// control plane started registry.simplyblock.ai/ultra:main-latest of its own
// while resolved.yaml named the override, and every node was out of date from
// its first minute.
func TestANodeIsAddedOnTheResolvedImages(t *testing.T) {
	r, _ := aSteadyNode(t, aControlPlane(), theControlPlane())
	r.Images = imagestest.Resolver(t, func(c *images.Config) {
		c.Overrides = staticOverrides{"overrides.yaml": "images:\n  ultra: " + overriddenUltra + "\n"}
	})
	api := r.API.(*scriptedControlPlane)
	cluster := anOpsCluster()
	cluster.Status.DefaultSpdkImage, cluster.Status.DefaultSpdkProxyImage = defaultSpdkImage, defaultProxyImage

	if err := r.postNode(context.Background(), anUnprovisionedNode(stepPosting), cluster); err != nil {
		t.Fatalf("postNode: %v", err)
	}
	if len(api.adds) != 1 {
		t.Fatalf("adds = %d, want one", len(api.adds))
	}
	if got := api.adds[0].SPDKImage; got != overriddenUltra {
		t.Errorf("the add carried SPDK image %q, want the resolved %q", got, overriddenUltra)
	}
	if got := api.adds[0].SPDKProxyImage; got != controlPlaneImage {
		t.Errorf("the add carried SPDK proxy image %q, want the control plane's %q", got, controlPlaneImage)
	}
}

// With a resolver, neither desired image falls back to the control plane's
// reported defaults: the proxy follows the ControlPlane's image.
func TestTheDesiredImagesNeverFallBackToTheControlPlanesDefaults(t *testing.T) {
	r, _ := aSteadyNode(t, aControlPlane(), theControlPlane())
	r.Images = imagestest.Resolver(t, func(c *images.Config) {
		c.Overrides = staticOverrides{"overrides.yaml": "images:\n  ultra: " + overriddenUltra + "\n"}
	})
	cluster := anOpsCluster()
	cluster.Status.DefaultSpdkImage, cluster.Status.DefaultSpdkProxyImage = defaultSpdkImage, defaultProxyImage

	spdk, proxy, err := r.nodeImages(context.Background(), &simplyblockv1alpha2.StorageNode{}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if spdk != overriddenUltra || proxy != controlPlaneImage {
		t.Errorf("desired = %q, %q, want %q, %q", spdk, proxy, overriddenUltra, controlPlaneImage)
	}
}

// The ControlPlane lives in the operator's namespace, not in the cluster's: a
// cluster in another namespace still takes the proxy from it.
func TestTheProxyFollowsTheControlPlaneOfTheOperatorsNamespace(t *testing.T) {
	r, _ := aSteadyNode(t, aControlPlane(), theControlPlane())
	r.Namespace = opsNamespace
	r.Images = imagestest.Resolver(t)
	cluster := anOpsCluster()
	cluster.Namespace = "storage"

	_, proxy, err := r.nodeImages(context.Background(), &simplyblockv1alpha2.StorageNode{}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if proxy != controlPlaneImage {
		t.Errorf("proxy = %q, want the operator namespace's ControlPlane image %q", proxy, controlPlaneImage)
	}
}

// As for the node agent, the list's own entry is never the proxy: it moves
// with every operator release. Without a ControlPlane image the node is not
// started rather than started on the operator's release.
func TestTheProxyNeverFallsToTheListsOwnEntry(t *testing.T) {
	managed := theControlPlane()
	managed.Spec.Source.Local = nil
	managed.Spec.Source.Managed = &simplyblockv1alpha2.ManagedControlPlane{}
	for name, objects := range map[string][]client.Object{
		"no ControlPlane":                      nil,
		"a managed ControlPlane without image": {managed},
	} {
		r, _ := aSteadyNode(t, aControlPlane(), objects...)
		r.Namespace = opsNamespace
		r.Images = imagestest.Resolver(t)
		if _, proxy, err := r.nodeImages(context.Background(), &simplyblockv1alpha2.StorageNode{}, anOpsCluster()); err == nil {
			t.Errorf("%s: proxy = %q, want an error rather than the list's own entry", name, proxy)
		}
	}
}

// A change of the ControlPlane's image changes every node's desired proxy, so
// the ControlPlane singleton wakes every storage node, and another ControlPlane
// wakes none.
func TestTheControlPlaneSingletonWakesEveryNode(t *testing.T) {
	r, _ := aSteadyNode(t, aControlPlane())
	if got := r.nodesForControlPlane(context.Background(), theControlPlane()); len(got) != 1 {
		t.Errorf("requests = %v, want the one storage node", got)
	}
	other := theControlPlane()
	other.Name = "another"
	if got := r.nodesForControlPlane(context.Background(), other); len(got) != 0 {
		t.Errorf("requests = %v, want none for another ControlPlane", got)
	}
}
