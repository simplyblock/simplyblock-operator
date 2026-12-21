// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/deviceclaim"
)

// refuseClaimedDevices fails the operation when a node of another cluster on
// worker claims part of claim, which node makes on behalf of the operation.
//
// The StorageNodeOps webhook asked the same question when the operation was
// created, and the answer can be overtaken: the devices reach the node's list
// only later, and a node of another cluster created on the worker in between
// passes its own check, because the device is not listed yet. So the operation
// asks again before each point that commits the devices: before the restart
// that binds them, and before the list that keeps them. That narrows the
// window, and it cannot close it, since a check and a write across objects are
// two steps; the nodes are read uncached so the window is not widened by a
// cache that predates the other node.
//
// what names the devices for the message, and consequence says what it means
// for the node that the operation stops here.
func (r *StorageNodeOpsReconciler) refuseClaimedDevices(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, worker string, claim deviceclaim.Claim,
	what, consequence string,
) error {
	conflicts, err := deviceclaim.Conflicts(ctx, r.claimReader(), worker,
		client.ObjectKeyFromObject(node), node.Spec.ClusterRef, claim)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return nil
	}
	return fatalf("%s on worker %s, and another cluster's node there claims them since this "+
		"operation was admitted: %s. A device is claimed by one cluster on a worker. %s",
		what, worker, deviceclaim.Describe(conflicts), consequence)
}

// claimReader reads the storage nodes for refuseClaimedDevices: uncached when
// the workload carries an uncached reader, the ordinary client otherwise.
func (r *StorageNodeOpsReconciler) claimReader() client.Reader {
	if r.Workload != nil && r.Workload.Uncached != nil {
		return r.Workload.Uncached
	}
	return r.Client
}
