// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that a drill carries the source PV's mount options onto the bubble PV.
// The operator writes the bubble PV itself, so nothing else copies them.

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

var testBubbleMountOptions = []string{"noatime", "discard"}

// resolveSourceWithMountOptions drives ResolvingSource to its end with a source
// PV that has mount options, and returns the clone slots it recorded.
func resolveSourceWithMountOptions(
	t *testing.T, r *TestFailoverReconciler, cl client.Client, tf *simplyblockv1alpha2.TestFailover,
) []simplyblockv1alpha2.TestFailoverClone {
	t.Helper()
	ctx := context.Background()
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, testFailoverRequest(tf)); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	reconcile()
	setViewResult(t, cl, getView(t, cl, tf.Spec.SourceCluster, testFailoverViewName(tf, "src-pvc")),
		map[string]interface{}{"spec": map[string]interface{}{"volumeName": "pv-1"}})
	reconcile()
	setViewResult(t, cl, getView(t, cl, tf.Spec.SourceCluster, testFailoverViewName(tf, "src-pv")),
		map[string]interface{}{"spec": map[string]interface{}{
			"mountOptions": []interface{}{"noatime", "discard"},
			"csi":          map[string]interface{}{"volumeHandle": testSourceHandle},
		}})
	reconcile()

	var got simplyblockv1alpha2.TestFailover
	if err := cl.Get(ctx, testFailoverRequest(tf).NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	return got.Status.Clones
}

func expectClonesCarryMountOptions(t *testing.T, clones []simplyblockv1alpha2.TestFailoverClone, want int) {
	t.Helper()
	if len(clones) != want {
		t.Fatalf("clones = %+v, want %d", clones, want)
	}
	for _, c := range clones {
		if !slices.Equal(c.SourceMountOptions, testBubbleMountOptions) {
			t.Errorf("clone %q sourceMountOptions = %v, want the source PV's %v",
				c.SourceRef, c.SourceMountOptions, testBubbleMountOptions)
		}
	}
}

// Regression: #1216. The source PV was read, but its mount options were dropped.
func TestFailoverResolvingSourceCapturesMountOptions(t *testing.T) {
	tf := atResolvingSource()
	r, cl := newTestFailoverReconciler(t, tf)

	expectClonesCarryMountOptions(t, resolveSourceWithMountOptions(t, r, cl, tf), 1)
}

// Regression: #1216. A group drill reads its source separately and had the same gap.
func TestFailoverResolvingSourceGroupCapturesMountOptions(t *testing.T) {
	tf := atResolvingSource()
	tf.Spec.Scope = simplyblockv1alpha2.TestFailoverScopeGroup
	tf.Spec.SourceRef = "cg"
	tf.Spec.SourceCluster = testSourceCluster
	sc := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "local-sc", Namespace: tf.Namespace},
		Status:     simplyblockv1alpha2.StorageClusterStatus{UUID: "C"},
	}
	r, cl := newTestFailoverReconciler(t, tf, sc)

	srv := newAPIServer(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := req.URL.Path
		switch {
		case strings.HasSuffix(p, "/consistency-groups/"):
			_, _ = w.Write([]byte(`[{"id":"g1","name":"cg"}]`))
		case strings.HasSuffix(p, "/consistency-groups/g1/members"):
			_, _ = w.Write([]byte(`[{"lvol_id":"lvol-a"},{"lvol_id":"lvol-b"}]`))
		case strings.HasSuffix(p, "/storage-pools/"):
			_, _ = w.Write([]byte(`[{"id":"pool-1"}]`))
		case strings.HasSuffix(p, "/storage-pools/pool-1/volumes"):
			_, _ = w.Write([]byte(`[{"id":"lvol-a","pvc_name":"app/data-1","size":1073741824},` +
				`{"id":"lvol-b","pvc_name":"app/data-2","size":1073741824}]`))
		default:
			t.Errorf("unexpected request %s %s", req.Method, p)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	t.Setenv("SIMPLYBLOCK_WEBAPI_BASE_URL", srv.URL)

	expectClonesCarryMountOptions(t, resolveSourceWithMountOptions(t, r, cl, tf), 2)
}

// Regression: #1216. The bubble PV was written without mount options, so the
// rehearsed volume mounted differently from the one it stands in for.
func TestFailoverBubblePVCarriesMountOptions(t *testing.T) {
	tf := atPlacing()
	tf.Status.Clones[0].SourceMountOptions = testBubbleMountOptions
	r, cl := newTestFailoverReconciler(t, tf)

	if _, err := r.Reconcile(context.Background(), testFailoverRequest(tf)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	mw := getManifestWork(t, cl, tf.Spec.BubbleCluster, testFailoverManifestWorkName(tf))
	var pv corev1.PersistentVolume
	if err := json.Unmarshal(mw.Spec.Workload.Manifests[0].Raw, &pv); err != nil {
		t.Fatalf("decode bubble PV manifest: %v", err)
	}
	if !slices.Equal(pv.Spec.MountOptions, testBubbleMountOptions) {
		t.Errorf("bubble PV mountOptions = %v, want the source's %v", pv.Spec.MountOptions, testBubbleMountOptions)
	}
}
