// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The pre-join live migration (docs/consistency-group-colocation.md §5, in
// sbcli): a volume whose PVC gets the consistency-group label while it lives
// off the group's pinned node/LVS is moved there first, then joined. The
// watcher takes this path only with the JoinConsistencyGroup operation turned
// off (SPDKCSI_CG_JOIN_OPERATION); the operation migrates on its own.
//
// The move is requested as a PersistentVolumeOps with action Migrate, not made
// against the control plane directly: a live migration needs the consumer host
// attached to the target's paths before the backend moves the data, and
// attaching them is the operator's job. The CSI driver only asks for the move
// and reads how it went, through a dynamic client, so it does not depend on the
// operator's API types.
package controller

import (
	"context"
	"fmt"
	"os"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var storageNodesGVR = schema.GroupVersionResource{
	Group: "storage.simplyblock.io", Version: "v1alpha2", Resource: "storagenodes",
}

// preJoinPurposeLabel marks the operations the watcher creates, so they are
// told apart from the rebalancer's and an operator's own.
const preJoinPurposeLabel = "storage.simplyblock.io/purpose"

// targetNodeLabel carries the backend UUID of the node a move goes to, as the
// operator's own moves carry it.
const targetNodeLabel = "storage.simplyblock.io/target-node"

// volumeMigrations creates the pre-join Migrate operations. The operations are
// cluster-scoped; namespace is where the StorageNodes are looked up.
type volumeMigrations struct {
	client    dynamic.Interface
	namespace string
}

func newVolumeMigrations(client dynamic.Interface) *volumeMigrations {
	ns := strings.TrimSpace(os.Getenv("POD_NAMESPACE"))
	if ns == "" {
		ns = "simplyblock"
	}
	return &volumeMigrations{client: client, namespace: ns}
}

// Ensure creates the named Migrate operation when it does not exist and returns
// its status.phase. An existing one is never rewritten: a request for another
// target (the group re-pinned meanwhile) waits until the old one is deleted.
func (m *volumeMigrations) Ensure(ctx context.Context, name, pvName, targetNodeUUID string) (string, error) {
	res := m.client.Resource(persistentVolumeOpsGVR)
	obj, err := res.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		node, nerr := m.nodeReporting(ctx, targetNodeUUID)
		if nerr != nil {
			return "", nerr
		}
		obj = &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "storage.simplyblock.io/v1alpha2",
			"kind":       "PersistentVolumeOps",
			"metadata": map[string]any{
				"name": name,
				"labels": map[string]any{
					preJoinPurposeLabel:            "consistency-group-join",
					targetNodeLabel:                targetNodeUUID,
					"app.kubernetes.io/managed-by": "spdkcsi",
				},
			},
			"spec": map[string]any{
				"persistentVolumeName": pvName,
				"action":               "Migrate",
				"migrate": map[string]any{
					"targetNodeRef": map[string]any{"namespace": m.namespace, "name": node},
				},
			},
		}}
		created, cerr := res.Create(ctx, obj, metav1.CreateOptions{})
		if cerr != nil && !apierrors.IsAlreadyExists(cerr) {
			return "", fmt.Errorf("create PersistentVolumeOps %s: %w", name, cerr)
		}
		if cerr == nil {
			obj = created
		} else if obj, err = res.Get(ctx, name, metav1.GetOptions{}); err != nil {
			return "", fmt.Errorf("read PersistentVolumeOps %s: %w", name, err)
		}
	} else if err != nil {
		return "", fmt.Errorf("read PersistentVolumeOps %s: %w", name, err)
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	return phase, nil
}

// nodeReporting names the StorageNode whose status reports a backend UUID. A
// node only the peer site of a stretched cluster reports is refused, as the
// operator refuses a move to the other site.
func (m *volumeMigrations) nodeReporting(ctx context.Context, uuid string) (string, error) {
	nodes, err := m.client.Resource(storageNodesGVR).Namespace(m.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list the storage nodes of namespace %s: %w", m.namespace, err)
	}
	for _, node := range nodes.Items {
		reported, _, _ := unstructured.NestedString(node.Object, "status", "uuid")
		if reported != uuid {
			continue
		}
		if remote, _, _ := unstructured.NestedBool(node.Object, "spec", "stretched", "remote"); remote {
			return "", fmt.Errorf("node %s is StorageNode %s/%s on the peer site of a stretched cluster",
				uuid, m.namespace, node.GetName())
		}
		return node.GetName(), nil
	}
	return "", fmt.Errorf("no StorageNode in namespace %s reports node %s", m.namespace, uuid)
}

// watcherOptions reads the co-location switches from the environment:
// SPDKCSI_CG_PREJOIN_MIGRATION (default true), SPDKCSI_CG_COLOCATE (default
// false) and SPDKCSI_CG_CLIENT_SWAP_READY (default false).
func watcherOptions() (preJoin, colocate, swapReady bool) {
	flag := func(name string, def bool) bool {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		default:
			return def
		}
	}
	return flag("SPDKCSI_CG_PREJOIN_MIGRATION", true),
		flag("SPDKCSI_CG_COLOCATE", false),
		flag("SPDKCSI_CG_CLIENT_SWAP_READY", false)
}
