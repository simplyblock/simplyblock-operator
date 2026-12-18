// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package volumemigration

import (
	"strings"
	"testing"
)

func TestRebalancerImage(t *testing.T) {
	// Regression: 2026-10-20-job-image-main-fallback — the latency benchmark and
	// the injected rebalancer fell back to simplyblock-rebalancer:latest, a
	// release other than the operator's own.
	t.Run("the operator's own image", func(t *testing.T) {
		t.Setenv(operatorImageEnv, releaseOperatorImage)
		t.Setenv(retiredRebalancerImageEnv, "")
		got, err := RebalancerImage()
		if err != nil {
			t.Fatal(err)
		}
		if got != releaseOperatorImage {
			t.Errorf("RebalancerImage = %q, want %q", got, releaseOperatorImage)
		}
	})

	t.Run("the retired deployment override is not read", func(t *testing.T) {
		t.Setenv(operatorImageEnv, releaseOperatorImage)
		t.Setenv(retiredRebalancerImageEnv, "registry.example.com/rebalancer:v9")
		got, err := RebalancerImage()
		if err != nil {
			t.Fatal(err)
		}
		if got != releaseOperatorImage {
			t.Errorf("RebalancerImage = %q, want the operator's own %q", got, releaseOperatorImage)
		}
	})

	// Nothing to name the image from is an error the latency benchmark and the
	// rebalancer injector both read as the rebalancer not being available.
	t.Run("nothing naming an image is an error naming the variable", func(t *testing.T) {
		t.Setenv(operatorImageEnv, "")
		got, err := RebalancerImage()
		if err == nil {
			t.Fatalf("RebalancerImage = %q, want an error", got)
		}
		if !strings.Contains(err.Error(), operatorImageEnv) {
			t.Errorf("error %q does not name %s", err, operatorImageEnv)
		}
	})
}
