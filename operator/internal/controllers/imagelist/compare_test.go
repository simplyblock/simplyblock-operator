// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What ImageDefaultChanged says about a moved default (design-image-list.md
// §8.3).

package imagelist

import (
	"strings"
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/images"
)

func TestTheControlPlanesImageKeepsTheNodeAgent(t *testing.T) {
	msg := compare("release: v1\nimages:\n  node-agent:\n    image: q/na:v1\n",
		defaultsRecord{Release: "v2", Images: map[images.Name]images.Resolution{
			images.Name(images.NodeAgent): {Image: "q/na:v2", Rollout: images.RolloutUpgrade},
		}},
		images.Resolutions{Images: map[images.Name]images.Resolution{
			images.Name(images.NodeAgent): {Image: "q/cp:v9", From: images.SourceControlPlane, Rollout: images.RolloutUpgrade},
		}})
	if len(msg) != 1 || strings.Contains(msg[0], "roll") || !strings.Contains(msg[0], "control plane") {
		t.Errorf("messages = %v, want the control plane's image named as deciding", msg)
	}
}

func TestARemovedEntryRollsNothing(t *testing.T) {
	msg := compare("release: v1\nimages:\n  gone:\n    image: q/gone:v1\n",
		defaultsRecord{Release: "v2", Images: map[images.Name]images.Resolution{}},
		images.Resolutions{Images: map[images.Name]images.Resolution{}})
	if len(msg) != 1 || strings.Contains(msg[0], "roll") {
		t.Errorf("messages = %v, want the removal without a rollout", msg)
	}
}
