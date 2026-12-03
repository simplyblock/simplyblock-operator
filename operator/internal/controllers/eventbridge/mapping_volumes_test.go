package eventbridge

// Phase 2 of the mapping (design-control-plane-event-bridge.md §7): a volume's
// entry goes on the claim bound to it, with its PersistentVolume as the related
// object; a snapshot's on the VolumeSnapshot whose content it is; a management
// node's on the ControlPlane. Each falls back to something less specific, and
// last to the cluster.

import (
	"context"
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	volumeUUID   = "66666666-6666-6666-6666-666666666666"
	snapshotUUID = "77777777-7777-7777-7777-777777777777"
	appNamespace = "app"
)

func volume(bound bool) []client.Object {
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-1234"},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: kube.DriverName,
				VolumeHandle: string(lvol.NewVolumeHandle(clusterUUID, poolUUID, volumeUUID))}}}}
	if !bound {
		return []client.Object{pv}
	}
	pv.Spec.ClaimRef = &corev1.ObjectReference{Namespace: appNamespace, Name: "data"}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "data"}}
	return []client.Object{pv, pvc}
}

func snapshot() []client.Object {
	handle := string(lvol.NewVolumeHandle(clusterUUID, poolUUID, snapshotUUID))
	content := &snapshotv1.VolumeSnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: "snapcontent-1"},
		Spec: snapshotv1.VolumeSnapshotContentSpec{Driver: kube.DriverName,
			VolumeSnapshotRef: corev1.ObjectReference{Namespace: appNamespace, Name: "nightly"}},
		Status: &snapshotv1.VolumeSnapshotContentStatus{SnapshotHandle: &handle}}
	snap := &snapshotv1.VolumeSnapshot{ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "nightly"}}
	return []client.Object{content, snap}
}

func controlPlane() client.Object {
	return &simplyblockv1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "simplyblock"}}
}

func resolveIn(t *testing.T, e entry, extra ...client.Object) (string, string, string) {
	t.Helper()
	return resolveAmong(t, e, append(world(), extra...)...)
}

// resolveAmong resolves among exactly the objects given.
func resolveAmong(t *testing.T, e entry, objects ...client.Object) (string, string, string) {
	t.Helper()
	m, cluster := newMapper(t, objects...)
	tgt := m.resolve(context.Background(), cluster, e)
	regarding, related := names(tgt)
	return regarding, tgt.regarding.GetNamespace(), related
}

var volumeEntry = entry{ObjectKind: "LVol", ObjectID: volumeUUID, ObjectPoolID: poolUUID, ObjectNodeID: nodeUUID}

func TestAVolumeEntryGoesOnItsClaimWithItsVolumeRelated(t *testing.T) {
	regarding, namespace, related := resolveIn(t, volumeEntry, volume(true)...)

	if regarding != "data" || namespace != appNamespace || related != "pvc-1234" {
		t.Errorf("on %s/%s related %q, want app/data and pvc-1234", namespace, regarding, related)
	}
}

func TestAVolumeNoClaimHoldsGoesOnItsVolume(t *testing.T) {
	regarding, _, _ := resolveIn(t, volumeEntry, volume(false)...)

	if regarding != "pvc-1234" {
		t.Errorf("on %q, want the PersistentVolume", regarding)
	}
}

// Another driver's volume with the same handle text is not this volume.
func TestAnotherDriversVolumeIsNotACandidate(t *testing.T) {
	objects := volume(true)
	objects[0].(*corev1.PersistentVolume).Spec.CSI.Driver = "ebs.csi.aws.com"

	if regarding, _, _ := resolveIn(t, volumeEntry, objects...); regarding != clusterName {
		t.Errorf("on %q, want the cluster", regarding)
	}
}

func TestASnapshotEntryGoesOnItsVolumeSnapshot(t *testing.T) {
	regarding, namespace, related := resolveIn(t,
		entry{ObjectKind: "SnapShot", ObjectID: snapshotUUID, ObjectPoolID: poolUUID}, snapshot()...)

	if regarding != "nightly" || namespace != appNamespace || related != "snapcontent-1" {
		t.Errorf("on %s/%s related %q, want app/nightly and snapcontent-1", namespace, regarding, related)
	}
}

func TestASnapshotWhoseVolumeSnapshotIsGoneGoesOnItsContent(t *testing.T) {
	regarding, _, _ := resolveIn(t,
		entry{ObjectKind: "SnapShot", ObjectID: snapshotUUID, ObjectPoolID: poolUUID}, snapshot()[0])

	if regarding != "snapcontent-1" {
		t.Errorf("on %q, want the VolumeSnapshotContent", regarding)
	}
}

func TestAManagementNodeEntryGoesOnTheControlPlane(t *testing.T) {
	regarding, _, _ := resolveIn(t, entry{ObjectKind: "MgmtNode", ObjectID: "m1"}, controlPlane())

	if regarding != "simplyblock" {
		t.Errorf("on %q, want the ControlPlane", regarding)
	}
}

func TestAManagementNodeEntryWithNoControlPlaneGoesOnTheCluster(t *testing.T) {
	if regarding, _, _ := resolveIn(t, entry{ObjectKind: "MgmtNode", ObjectID: "m1"}); regarding != clusterName {
		t.Errorf("on %q, want the cluster", regarding)
	}
}

// Of several contents, only simplyblock's for this very snapshot is the one.
func TestOnlyThisSnapshotsContentIsACandidate(t *testing.T) {
	other := string(lvol.NewVolumeHandle(clusterUUID, poolUUID, "88888888-8888-8888-8888-888888888888"))
	unrelated := &snapshotv1.VolumeSnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: "aaa-other-snapshot"},
		Spec: snapshotv1.VolumeSnapshotContentSpec{Driver: kube.DriverName,
			VolumeSnapshotRef: corev1.ObjectReference{Namespace: appNamespace, Name: "other"}},
		Status: &snapshotv1.VolumeSnapshotContentStatus{SnapshotHandle: &other}}
	same := string(lvol.NewVolumeHandle(clusterUUID, poolUUID, snapshotUUID))
	foreign := &snapshotv1.VolumeSnapshotContent{ObjectMeta: metav1.ObjectMeta{Name: "aab-foreign-driver"},
		Spec: snapshotv1.VolumeSnapshotContentSpec{Driver: "ebs.csi.aws.com",
			VolumeSnapshotRef: corev1.ObjectReference{Namespace: appNamespace, Name: "foreign"}},
		Status: &snapshotv1.VolumeSnapshotContentStatus{SnapshotHandle: &same}}

	regarding, _, _ := resolveIn(t, entry{ObjectKind: "SnapShot", ObjectID: snapshotUUID, ObjectPoolID: poolUUID},
		append(snapshot(), unrelated, foreign)...)

	if regarding != "nightly" {
		t.Errorf("on %q, want the snapshot's own VolumeSnapshot", regarding)
	}
}

// With a ControlPlane per namespace, the one beside the cluster is the one.
func TestTheControlPlaneBesideTheClusterIsChosen(t *testing.T) {
	elsewhere := &simplyblockv1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "aaa-other", Name: "other"}}

	regarding, _, _ := resolveIn(t, entry{ObjectKind: "MgmtNode", ObjectID: "m1"}, elsewhere, controlPlane())

	if regarding != "simplyblock" {
		t.Errorf("on %q, want the ControlPlane beside the cluster", regarding)
	}
}

// A distrib's report names a device by its cluster-wide order (storage_id), on
// whichever node noticed: it goes on that device, with the reporting node
// related, so a device lost on one node is not read as a problem of another.
func TestADistribReportGoesOnTheDeviceItNames(t *testing.T) {
	objects := world()
	device := objects[2].(*simplyblockv1alpha2.StorageDevice)
	device.Status.ClusterID, device.Status.ClusterDeviceOrder = clusterUUID, ptr.To(int32(7))
	reporter := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "node-b"},
		Spec: simplyblockv1alpha2.StorageNodeSpec{ClusterRef: clusterName}}
	reporter.Status.UUID = "99999999-9999-9999-9999-999999999999"
	order := 7

	regarding, _, related := resolveAmong(t, entry{NodeID: reporter.Status.UUID, StorageID: &order},
		append(objects, reporter)...)

	if regarding != device.Name || related != "node-b" {
		t.Errorf("on %q related %q, want the device and the reporting node", regarding, related)
	}
}

// A device of another cluster with the same order is not this one.
func TestADistribReportOnlyMatchesThisClustersDevice(t *testing.T) {
	objects := world()
	device := objects[2].(*simplyblockv1alpha2.StorageDevice)
	device.Status.ClusterID, device.Status.ClusterDeviceOrder = "another-cluster", ptr.To(int32(7))
	order := 7

	regarding, _, _ := resolveAmong(t, entry{NodeID: nodeUUID, StorageID: &order}, objects...)

	if regarding != nodeName {
		t.Errorf("on %q, want the reporting node", regarding)
	}
}
