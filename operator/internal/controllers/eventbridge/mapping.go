package eventbridge

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

// target is the object an entry's event goes on, and the second object
// involved, if any.
type target struct {
	regarding client.Object
	related   client.Object
}

// mapper finds the object an entry is about (design-control-plane-event-bridge.md
// §7). It reads the manager's cache, never the API server, and only the
// cluster's own objects are candidates: an id another cluster's object carries
// is not this cluster's.
//
// Whatever it cannot place more precisely goes on the cluster, so an entry is
// never dropped for want of a target. Volume, snapshot and management entries
// go there too until their mappings exist (phase 2).
type mapper struct {
	reader client.Reader
}

func (m *mapper) resolve(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, e subscriptions.LogEntry,
) target {
	onCluster := target{regarding: cluster}
	switch e.ObjectKind {
	case kindCluster:
		return onCluster
	case kindStorageNode:
		if node := m.node(ctx, cluster, e.ObjectID); node != nil {
			return target{regarding: node}
		}
	case kindDevice, kindJMDevice:
		node := m.node(ctx, cluster, e.ObjectNodeID)
		if node == nil {
			return onCluster
		}
		if device := m.device(ctx, node, e.ObjectID); device != nil {
			return target{regarding: device, related: node}
		}
		return target{regarding: node}
	case kindPool:
		if pool := m.pool(ctx, cluster, e.ObjectID); pool != nil {
			return target{regarding: pool}
		}
	case "":
		// An entry about no model (a distrib's or journal's own event) still
		// names the node it came from.
		if node := m.node(ctx, cluster, e.NodeID); node != nil {
			return target{regarding: node}
		}
	}
	return onCluster
}

// node is the cluster's StorageNode with the backend id, or nil.
func (m *mapper) node(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, id string,
) *simplyblockv1alpha2.StorageNode {
	if id == "" {
		return nil
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := m.reader.List(ctx, &nodes, client.InNamespace(cluster.Namespace)); err != nil {
		return nil
	}
	for i := range nodes.Items {
		if n := &nodes.Items[i]; n.Spec.ClusterRef == cluster.Name && n.Status.UUID == id {
			return n
		}
	}
	return nil
}

// device is the node's StorageDevice for the backend device id, or nil. It is
// named after its node, which is how the device controller names it too.
func (m *mapper) device(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, id string,
) *simplyblockv1alpha2.StorageDevice {
	if id == "" {
		return nil
	}
	var device simplyblockv1alpha2.StorageDevice
	key := client.ObjectKey{Namespace: node.Namespace, Name: simplyblockv1alpha2.StorageDeviceName(node.Name, id)}
	if err := m.reader.Get(ctx, key, &device); err != nil {
		return nil
	}
	return &device
}

// pool is the cluster's StoragePool with the backend id, or nil.
func (m *mapper) pool(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, id string,
) *simplyblockv1alpha2.StoragePool {
	if id == "" {
		return nil
	}
	var pools simplyblockv1alpha2.StoragePoolList
	if err := m.reader.List(ctx, &pools, client.InNamespace(cluster.Namespace)); err != nil {
		return nil
	}
	for i := range pools.Items {
		if p := &pools.Items[i]; p.Spec.ClusterRef == cluster.Name && p.Status.UUID == id {
			return p
		}
	}
	return nil
}
