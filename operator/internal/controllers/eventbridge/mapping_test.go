package eventbridge

// Which object an entry's event goes on (design-control-plane-event-bridge.md
// §7): the cluster, node, device or pool it is about, the node as the related
// object of a device's event, and the cluster whenever nothing more specific
// is found, so no entry is lost for want of a target.

import (
	"context"
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

const (
	ns          = "simplyblock"
	clusterUUID = "11111111-1111-1111-1111-111111111111"
	nodeUUID    = "44444444-4444-4444-4444-444444444444"
	deviceUUID  = "55555555-5555-5555-5555-555555555555"
	poolUUID    = "22222222-2222-2222-2222-222222222222"
	clusterName = "production"
	nodeName    = "node-a"
)

func world() []client.Object {
	cluster := testsupport.Cluster(ns, clusterName, clusterUUID)
	node := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: nodeName},
		Spec: simplyblockv1alpha2.StorageNodeSpec{ClusterRef: "production"}}
	node.Status.UUID = nodeUUID
	device := &simplyblockv1alpha2.StorageDevice{ObjectMeta: metav1.ObjectMeta{Namespace: ns,
		Name: simplyblockv1alpha2.StorageDeviceName(nodeName, deviceUUID)}}
	pool := &simplyblockv1alpha2.StoragePool{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "tenant-a"},
		Spec: simplyblockv1alpha2.StoragePoolSpec{ClusterRef: "production"}}
	pool.Status.UUID = poolUUID
	return []client.Object{cluster, node, device, pool}
}

// newClient is a fake cache with the index the manager's carries: PVs by
// CSI volume handle, registered in cmd/main.go.
func newClient(t *testing.T, status []client.Object, objects ...client.Object) client.Client {
	t.Helper()
	scheme := testsupport.NewScheme(t, corev1.AddToScheme, eventsv1.AddToScheme, snapshotv1.AddToScheme)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithIndex(&corev1.PersistentVolume{}, kube.IndexPVByVolumeHandle, func(o client.Object) []string {
			return kube.VolumeHandleKeys(o.(*corev1.PersistentVolume))
		})
	if len(status) > 0 {
		builder = builder.WithStatusSubresource(status...)
	}
	return builder.Build()
}

func newMapper(t *testing.T, objects ...client.Object) (*mapper, *simplyblockv1alpha2.StorageCluster) {
	t.Helper()
	c := newClient(t, nil, objects...)
	var cluster simplyblockv1alpha2.StorageCluster
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "production"}, &cluster); err != nil {
		t.Fatal(err)
	}
	return &mapper{reader: c}, &cluster
}

func names(tgt target) (string, string) {
	related := ""
	if tgt.related != nil {
		related = tgt.related.GetName()
	}
	return tgt.regarding.GetName(), related
}

func TestEachKindGoesOnItsObject(t *testing.T) {
	deviceName := simplyblockv1alpha2.StorageDeviceName(nodeName, deviceUUID)
	for _, tc := range []struct {
		name               string
		e                  entry
		regarding, related string
	}{
		{"cluster", entry{ObjectKind: "Cluster", ObjectID: clusterUUID}, "production", ""},
		{"node", entry{ObjectKind: "StorageNode", ObjectID: nodeUUID, ObjectNodeID: nodeUUID}, nodeName, ""},
		// node_id is the device itself on a device entry; object_node_id is the node.
		{"device", entry{ObjectKind: "NVMeDevice", ObjectID: deviceUUID, NodeID: deviceUUID, ObjectNodeID: nodeUUID},
			deviceName, nodeName},
		{"journal device", entry{ObjectKind: "JMDevice", ObjectID: deviceUUID, ObjectNodeID: nodeUUID}, deviceName, nodeName},
		{"pool", entry{ObjectKind: "Pool", ObjectID: poolUUID, ObjectPoolID: poolUUID}, "tenant-a", ""},
		// A distrib's own event is about no model, but names its node.
		{"distrib", entry{NodeID: nodeUUID}, nodeName, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, cluster := newMapper(t, world()...)

			regarding, related := names(m.resolve(context.Background(), cluster, tc.e))

			if regarding != tc.regarding || related != tc.related {
				t.Errorf("on %q related %q, want %q and %q", regarding, related, tc.regarding, tc.related)
			}
		})
	}
}

func TestAnEntryWithNoObjectToGoOnGoesOnTheCluster(t *testing.T) {
	for _, tc := range []struct {
		name string
		e    entry
	}{
		{"an unknown node", entry{ObjectKind: "StorageNode", ObjectID: "99999999-9999-9999-9999-999999999999"}},
		{"an unknown pool", entry{ObjectKind: "Pool", ObjectID: "99999999-9999-9999-9999-999999999999"}},
		{"a volume with no PV", entry{ObjectKind: "LVol", ObjectID: "v1", ObjectPoolID: poolUUID}},
		{"a snapshot with no content", entry{ObjectKind: "SnapShot", ObjectID: "s1", ObjectPoolID: poolUUID}},
		{"a kind not mapped", entry{ObjectKind: "JobSchedule", ObjectID: "j1"}},
		{"nothing at all", entry{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, cluster := newMapper(t, world()...)

			if regarding, _ := names(m.resolve(context.Background(), cluster, tc.e)); regarding != "production" {
				t.Errorf("on %q, want the cluster", regarding)
			}
		})
	}
}

// A device whose object does not exist (yet) still has a node to go on.
func TestADeviceWithoutItsObjectGoesOnItsNode(t *testing.T) {
	objects := world()
	m, cluster := newMapper(t, objects[0], objects[1], objects[3])

	regarding, _ := names(m.resolve(context.Background(), cluster,
		entry{ObjectKind: "NVMeDevice", ObjectID: deviceUUID, ObjectNodeID: nodeUUID}))

	if regarding != nodeName {
		t.Errorf("on %q, want the device's node", regarding)
	}
}

// Another cluster's node, even with a matching id, is not this cluster's.
func TestOnlyTheClustersOwnObjectsAreCandidates(t *testing.T) {
	objects := world()
	objects[1].(*simplyblockv1alpha2.StorageNode).Spec.ClusterRef = "another"
	m, cluster := newMapper(t, objects...)

	if regarding, _ := names(m.resolve(context.Background(), cluster,
		entry{ObjectKind: "StorageNode", ObjectID: nodeUUID})); regarding != "production" {
		t.Errorf("on %q, want the cluster", regarding)
	}
}

// The mapper says when a device's own object is missing, so the bridge can
// wait for it rather than settle for the node.
func TestAMissingDeviceIsFlagged(t *testing.T) {
	objects := world()
	m, cluster := newMapper(t, objects[0], objects[1], objects[3])

	tgt := m.resolve(context.Background(), cluster,
		entry{ObjectKind: "NVMeDevice", ObjectID: deviceUUID, ObjectNodeID: nodeUUID})

	if !tgt.deviceMissing {
		t.Error("a device without its object was not flagged")
	}
	if found := (&mapper{reader: newClient(t, nil, world()...)}).resolve(context.Background(), cluster,
		entry{ObjectKind: "NVMeDevice", ObjectID: deviceUUID, ObjectNodeID: nodeUUID}); found.deviceMissing {
		t.Error("a device with its object was flagged")
	}
}
