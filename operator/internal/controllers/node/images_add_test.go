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
