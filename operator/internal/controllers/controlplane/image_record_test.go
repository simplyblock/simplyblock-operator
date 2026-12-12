// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image the control plane runs (design-image-list.md §8.5): the resolved
// simplyblock at the first install, recorded in status.image, and moved only
// by a ControlPlaneOps upgrade, since the entry is rollout: Upgrade.

package controlplane

import (
	"context"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

const overriddenControlPlane = "registry.example.com/simplyblock:override"

func resolverOverriding(t *testing.T, image string) *images.Resolver {
	return imagestest.Resolver(t, func(c *images.Config) {
		c.EnvOverrides = map[images.Name]string{images.Simplyblock: image}
	})
}

// A ControlPlane naming no image runs the resolved simplyblock, and records it.
func TestAControlPlaneWithoutAnImageRunsTheResolvedImage(t *testing.T) {
	cp := localControlPlane()
	cp.Spec.Source.Local.Image = ""
	c := newClient(t, cp)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Images: resolverOverriding(t, overriddenControlPlane)}

	if err := r.recordImage(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	if cp.Status.Image != overriddenControlPlane || localImage(cp) != overriddenControlPlane {
		t.Errorf("status.image = %q, deployed %q, want the resolved %q", cp.Status.Image, localImage(cp), overriddenControlPlane)
	}
}

// Once recorded, a changed resolution moves nothing: it is pending until an
// upgrade operation applies it.
func TestALaterResolutionDoesNotMoveTheRecordedImage(t *testing.T) {
	cp := localControlPlane()
	cp.Spec.Source.Local.Image = ""
	cp.Status.Image = testImage
	c := newClient(t, cp)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Images: resolverOverriding(t, overriddenControlPlane)}

	if err := r.recordImage(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	if localImage(cp) != testImage {
		t.Errorf("deployed %q, want the recorded %q until an upgrade", localImage(cp), testImage)
	}
}

// An upgrade naming no image moves the control plane onto the resolved one,
// and records it, leaving a spec that names no image as it is.
func TestAnUpgradeWithoutAnImageMovesToTheResolvedImage(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	cp.Spec.Source.Local.Image = ""
	cp.Status.Image = testImage
	ops := opsFor(simplyblockv1alpha2.ControlPlaneOpsActionUpgrade)
	ops.Spec.Upgrade = &simplyblockv1alpha2.UpgradeSpec{}
	c := newClient(t, cp, ops)
	r := &ControlPlaneOpsReconciler{Client: c, Scheme: testScheme(t), Images: resolverOverriding(t, overriddenControlPlane)}

	if _, _, err := r.applyUpgrade(ctx, ops, cp); err != nil {
		t.Fatalf("applyUpgrade: %v", err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := c.Get(ctx, client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.Image != overriddenControlPlane || after.Spec.Source.Local.Image != "" {
		t.Errorf("status.image = %q, spec image = %q, want %q recorded and the spec untouched",
			after.Status.Image, after.Spec.Source.Local.Image, overriddenControlPlane)
	}
}

// node-agent and spdk-proxy follow the image the control plane runs.
func TestTheStorageNodeImagesFollowTheRecordedImage(t *testing.T) {
	cp := localControlPlane()
	cp.Status.Image = overriddenControlPlane
	r := imagestest.Resolver(t)
	res, err := r.ResolveForCluster(context.Background(), client.ObjectKey{Namespace: "storage", Name: "c"},
		images.NodeAgent, images.DefaultFrom(cp))
	if err != nil {
		t.Fatal(err)
	}
	if res.Image != overriddenControlPlane {
		t.Errorf("node-agent = %s, want the image the control plane runs, %s", res.Image, overriddenControlPlane)
	}
}

// Preflight records the image an Upgrade naming none moves to, and the later
// steps use that record: an override edited mid-operation changes nothing, and
// the rollout is verified against the recorded image even from a stale read of
// the ControlPlane.
func TestAnUpgradeKeepsTheTargetPreflightRecorded(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	cp.Spec.Source.Local.Image = ""
	cp.Status.Image = testImage
	cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseAvailable
	ops := opsFor(simplyblockv1alpha2.ControlPlaneOpsActionUpgrade)
	ops.Spec.Upgrade = &simplyblockv1alpha2.UpgradeSpec{}
	c := newClient(t, cp, ops)
	r := &ControlPlaneOpsReconciler{Client: c, Scheme: testScheme(t), Images: resolverOverriding(t, overriddenControlPlane)}

	if ok, held, err := r.preflight(ctx, ops, cp); err != nil || !ok {
		t.Fatalf("preflight = %v, %q, %v", ok, held, err)
	}
	if ops.Status.UpgradeImage != overriddenControlPlane {
		t.Fatalf("status.upgradeImage = %q, want %q recorded at preflight", ops.Status.UpgradeImage, overriddenControlPlane)
	}

	r.Images = resolverOverriding(t, "registry.example.com/simplyblock:edited")
	stale := cp.DeepCopy()
	if _, _, err := r.applyUpgrade(ctx, ops, cp); err != nil {
		t.Fatalf("applyUpgrade: %v", err)
	}
	if cp.Status.Image != overriddenControlPlane {
		t.Errorf("applied %q, want the target preflight recorded, %q", cp.Status.Image, overriddenControlPlane)
	}
	if got := rolloutImage(ops, stale); got != overriddenControlPlane {
		t.Errorf("the rollout is verified against %q, want the recorded %q", got, overriddenControlPlane)
	}
}
