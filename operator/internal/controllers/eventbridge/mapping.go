package eventbridge

import (
	"context"
	"strings"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/lvol"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

// target is the object an entry's event goes on, and the second object
// involved, if any.
type target struct {
	regarding client.Object
	related   client.Object
	// deviceMissing says the entry is about a device whose StorageDevice
	// does not exist (yet), so regarding is its node instead.
	deviceMissing bool
}

// mapper finds the object an entry is about (design-control-plane-event-bridge.md
// §7). It reads the manager's cache, never the API server, and only the
// cluster's own objects are candidates: an id another cluster's object carries
// is not this cluster's.
//
// Whatever it cannot place more precisely goes on the cluster, so an entry is
// never dropped for want of a target.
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
		return target{regarding: node, deviceMissing: true}
	case kindPool:
		if pool := m.pool(ctx, cluster, e.ObjectID); pool != nil {
			return target{regarding: pool}
		}
	case kindVolume:
		if tgt, ok := m.volume(ctx, cluster, e); ok {
			return tgt
		}
	case kindSnapshot:
		if tgt, ok := m.snapshot(ctx, e); ok {
			return tgt
		}
	case kindManagementNode:
		if cp := m.controlPlane(ctx, cluster); cp != nil {
			return target{regarding: cp}
		}
	case "":
		// An entry about no model (a distrib's or journal's own event) names
		// the node that reported it, and a distrib's names the device it is
		// about by its cluster-wide order: a device lost on one node is
		// reported by the others.
		reporter := m.node(ctx, cluster, e.NodeID)
		if e.StorageID != nil {
			if device := m.deviceByOrder(ctx, cluster, *e.StorageID); device != nil {
				tgt := target{regarding: device}
				if reporter != nil {
					tgt.related = reporter
				}
				return tgt
			}
		}
		if reporter != nil {
			return target{regarding: reporter}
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

// volume is where a volume's entry goes: the claim bound to it, with its
// PersistentVolume related, or the PersistentVolume when no claim holds it.
// The volume is found by its CSI handle through the manager's index, which
// keys only simplyblock's volumes.
func (m *mapper) volume(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, e subscriptions.LogEntry,
) (target, bool) {
	if e.ObjectID == "" || e.ObjectPoolID == "" {
		return target{}, false
	}
	handle := lvol.NewVolumeHandle(cluster.Status.UUID, e.ObjectPoolID, e.ObjectID)
	var pvs corev1.PersistentVolumeList
	if err := m.reader.List(ctx, &pvs, client.MatchingFields{kube.IndexPVByVolumeHandle: string(handle)}); err != nil ||
		len(pvs.Items) == 0 {
		return target{}, false
	}
	pv := &pvs.Items[0]
	if ref := pv.Spec.ClaimRef; ref != nil {
		var pvc corev1.PersistentVolumeClaim
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &pvc); err == nil {
			return target{regarding: &pvc, related: pv}, true
		}
	}
	return target{regarding: pv}, true
}

// snapshot is where a snapshot's entry goes: the VolumeSnapshot its content is
// bound to, with the content related, or the content when that is gone. The
// content is the simplyblock one whose snapshot handle ends in the snapshot's
// id, the handle's last segment.
func (m *mapper) snapshot(ctx context.Context, e subscriptions.LogEntry) (target, bool) {
	if e.ObjectID == "" {
		return target{}, false
	}
	var contents snapshotv1.VolumeSnapshotContentList
	if err := m.reader.List(ctx, &contents); err != nil {
		return target{}, false
	}
	for i := range contents.Items {
		content := &contents.Items[i]
		if content.Spec.Driver != kube.DriverName || !snapshotHandleNames(content, e.ObjectID) {
			continue
		}
		ref := content.Spec.VolumeSnapshotRef
		var snap snapshotv1.VolumeSnapshot
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &snap); err == nil {
			return target{regarding: &snap, related: content}, true
		}
		return target{regarding: content}, true
	}
	return target{}, false
}

// snapshotHandleNames reports whether the content's snapshot handle, taken or
// pre-provisioned, ends in the snapshot id.
func snapshotHandleNames(content *snapshotv1.VolumeSnapshotContent, snapshotID string) bool {
	for _, handle := range []*string{statusHandle(content), content.Spec.Source.SnapshotHandle} {
		if handle != nil && strings.HasSuffix(*handle, ":"+snapshotID) {
			return true
		}
	}
	return false
}

func statusHandle(content *snapshotv1.VolumeSnapshotContent) *string {
	if content.Status == nil {
		return nil
	}
	return content.Status.SnapshotHandle
}

// controlPlane is the ControlPlane a management node's entry goes on: the one
// beside the cluster, or else the installation's only one.
func (m *mapper) controlPlane(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster,
) *simplyblockv1alpha2.ControlPlane {
	var planes simplyblockv1alpha2.ControlPlaneList
	if err := m.reader.List(ctx, &planes); err != nil || len(planes.Items) == 0 {
		return nil
	}
	for i := range planes.Items {
		if planes.Items[i].Namespace == cluster.Namespace {
			return &planes.Items[i]
		}
	}
	if len(planes.Items) == 1 {
		return &planes.Items[0]
	}
	return nil
}

// deviceByOrder is the cluster's StorageDevice with the cluster-wide index,
// or nil.
func (m *mapper) deviceByOrder(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, order int,
) *simplyblockv1alpha2.StorageDevice {
	var devices simplyblockv1alpha2.StorageDeviceList
	if err := m.reader.List(ctx, &devices, client.InNamespace(cluster.Namespace)); err != nil {
		return nil
	}
	for i := range devices.Items {
		st := &devices.Items[i].Status
		if st.ClusterID == cluster.Status.UUID && st.ClusterDeviceOrder != nil && int(*st.ClusterDeviceOrder) == order {
			return &devices.Items[i]
		}
	}
	return nil
}
