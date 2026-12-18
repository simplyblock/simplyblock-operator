// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// storageNodeGVR is the kind the pre-join request names its target by.
var storageNodeGVR = schema.GroupVersionResource{
	Group: "storage.simplyblock.io", Version: "v1alpha2", Resource: "storagenodes",
}

// storageNode is a StorageNode in the driver's namespace reporting a backend UUID.
func storageNode(name, uuid string, remote bool) *unstructured.Unstructured {
	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.simplyblock.io/v1alpha2",
		"kind":       "StorageNode",
		"metadata":   map[string]any{"name": name, "namespace": "simplyblock"},
		"status":     map[string]any{"uuid": uuid},
	}}
	if remote {
		_ = unstructured.SetNestedField(node.Object, true, "spec", "stretched", "remote")
	}
	return node
}

func newFakeVolumeMigrations(objects ...runtime.Object) (*volumeMigrations, *dynamicfake.FakeDynamicClient) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			persistentVolumeOpsGVR: "PersistentVolumeOpsList",
			storageNodeGVR:         "StorageNodeList",
		}, objects...)
	return &volumeMigrations{client: client, namespace: "simplyblock"}, client
}

// TestEnsureCreatesTheRequestOnceAndReportsItsPhase. The pre-join move is a
// PersistentVolumeOps with action Migrate that names the StorageNode reporting
// the group's node, since the operator no longer runs VolumeMigrations.
//
// Regression: GitHub #269.
func TestEnsureCreatesTheRequestOnceAndReportsItsPhase(t *testing.T) {
	m, client := newFakeVolumeMigrations(
		storageNode("worker-2", "node-other", false), storageNode("worker-3", "node-pin", false))
	phase, err := m.Ensure(context.Background(), "cg-join-v1", "pv-1", "node-pin")
	if err != nil || phase != "" {
		t.Fatalf("first Ensure: phase %q err %v", phase, err)
	}
	got, err := client.Resource(persistentVolumeOpsGVR).Get(context.Background(), "cg-join-v1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the PersistentVolumeOps was not created: %v", err)
	}
	pv, _, _ := unstructured.NestedString(got.Object, "spec", "persistentVolumeName")
	action, _, _ := unstructured.NestedString(got.Object, "spec", "action")
	nodeNamespace, _, _ := unstructured.NestedString(got.Object, "spec", "migrate", "targetNodeRef", "namespace")
	nodeName, _, _ := unstructured.NestedString(got.Object, "spec", "migrate", "targetNodeRef", "name")
	if pv != "pv-1" || action != "Migrate" || nodeNamespace != "simplyblock" || nodeName != "worker-3" {
		t.Fatalf("spec = %s %s -> %s/%s, want Migrate pv-1 -> simplyblock/worker-3", action, pv, nodeNamespace, nodeName)
	}
	if got.GetLabels()[preJoinPurposeLabel] != "consistency-group-join" {
		t.Fatalf("missing the purpose label: %v", got.GetLabels())
	}

	if err := unstructured.SetNestedField(got.Object, "Succeeded", "status", "phase"); err != nil {
		t.Fatal(err)
	}
	ops := client.Resource(persistentVolumeOpsGVR)
	if _, err := ops.Update(context.Background(), got, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	phase, err = m.Ensure(context.Background(), "cg-join-v1", "pv-1", "node-other")
	if err != nil || phase != opsSucceeded {
		t.Fatalf("second Ensure: phase %q err %v", phase, err)
	}
	again, _ := ops.Get(context.Background(), "cg-join-v1", metav1.GetOptions{})
	name, _, _ := unstructured.NestedString(again.Object, "spec", "migrate", "targetNodeRef", "name")
	if name != "worker-3" {
		t.Fatalf("an existing request must never be rewritten, target is now %s", name)
	}
}

// TestEnsureRefusesANodeNoLocalStorageNodeReports. A node nothing reports, or
// only the peer site of a stretched cluster reports, gets no request: the
// operator would refuse it.
func TestEnsureRefusesANodeNoLocalStorageNodeReports(t *testing.T) {
	m, client := newFakeVolumeMigrations(storageNode("peer-1", "node-peer", true))
	for _, uuid := range []string{"node-missing", "node-peer"} {
		if _, err := m.Ensure(context.Background(), "cg-join-"+uuid, "pv-1", uuid); err == nil {
			t.Errorf("Ensure toward %s: no error, want a refusal", uuid)
		}
		if _, err := client.Resource(persistentVolumeOpsGVR).Get(
			context.Background(), "cg-join-"+uuid, metav1.GetOptions{}); err == nil {
			t.Errorf("a request toward %s was created", uuid)
		}
	}
}

func TestWatcherOptionsDefaults(t *testing.T) {
	t.Setenv("SPDKCSI_CG_PREJOIN_MIGRATION", "")
	t.Setenv("SPDKCSI_CG_COLOCATE", "")
	t.Setenv("SPDKCSI_CG_CLIENT_SWAP_READY", "")
	preJoin, colocate, swap := watcherOptions()
	if !preJoin || colocate || swap {
		t.Fatalf("defaults = %v %v %v, want true false false", preJoin, colocate, swap)
	}
	t.Setenv("SPDKCSI_CG_PREJOIN_MIGRATION", "off")
	t.Setenv("SPDKCSI_CG_COLOCATE", "true")
	preJoin, colocate, _ = watcherOptions()
	if preJoin || !colocate {
		t.Fatalf("overrides = %v %v, want false true", preJoin, colocate)
	}
}
