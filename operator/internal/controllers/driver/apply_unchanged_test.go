// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether a pass of the driver reconciler's apply reports a change, run against
// a real apiserver: only the apiserver decides whether a server-side apply was a
// no-op, and a fake client cannot tell.

package driver

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Regression: 2026-12-16-driver-noop-logged-as-change. Every resync logged
// that it applied the driver deployment, whether or not any object of the set
// had changed, so the operator log claimed a driver change on every pass of a
// deployment nothing had touched.
func TestApplyReportsNoChangeWhenNothingChanged(t *testing.T) {
	c := apiServer(t)
	ctx := t.Context()

	d := testDriver("simplyblock")
	d.Namespace = "apply-unchanged"
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: d.Namespace}}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	if err := c.Create(ctx, d); err != nil {
		t.Fatalf("create driver: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, d) })

	r := &SimplyblockDriverReconciler{Client: c, Scheme: reconcilerScheme(t), Snapshots: fixedSnapshotAPI{}}

	_, changed, err := r.apply(ctx, d)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if !changed {
		t.Error("the first apply created the deployment but reported no change")
	}

	_, changed, err = r.apply(ctx, d)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if changed {
		t.Error("the second apply wrote the same objects again but reported a change")
	}

	// An object that already exists and does change must still count, or the
	// log would go quiet on the updates it is there to report.
	d.Spec.Image = "quay.io/simplyblock-io/spdkcsi:v26.2.7"
	_, changed, err = r.apply(ctx, d)
	if err != nil {
		t.Fatalf("third apply: %v", err)
	}
	if !changed {
		t.Error("the third apply rolled out a new image but reported no change")
	}
}
