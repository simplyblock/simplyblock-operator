// Tests for the class of a pool with spec.enableS3: that it is written without
// a spec.storageClass block, that it selects the pnfs fstype in place of the
// pool's filesystem, and that it binds Immediate, since no pod ever mounts a
// bucket's claim and WaitForFirstConsumer would leave every bucket Pending.

package pool

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// fsTypeKey is the class parameter the CSI driver reads the fstype from, and
// fsTypePNFS the value that selects a pNFS export, both spelled out here
// rather than taken from the code under test.
const (
	fsTypeKey  = "csi.storage.k8s.io/fstype"
	fsTypePNFS = "pnfs"
)

// An S3 pool gets a class without asking for one, and the class provisions
// pNFS exports that bind as soon as the bucket's claim is written.
func TestAnS3PoolGetsAPNFSClassWithoutAskingForOne(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	pool := newPool("tenant-a", func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Spec.EnableS3 = true
		p.Spec.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{Filesystem: "xfs"}
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), pool)

	p, _ := reconcileSettled(t, r, "tenant-a")

	name := tenantAClassName()
	if p.Status.DefaultStorageClassName != name {
		t.Fatalf("status.defaultStorageClassName = %q, want %q", p.Status.DefaultStorageClassName, name)
	}
	class := readClass(t, r, name)
	if got := class.Parameters[fsTypeKey]; got != fsTypePNFS {
		t.Errorf("%s = %q, want pnfs", fsTypeKey, got)
	}
	if got := ptr.From(class.VolumeBindingMode, ""); got != storagev1.VolumeBindingImmediate {
		t.Errorf("volumeBindingMode = %q, want Immediate", got)
	}
}

// An S3 pool that also sets spec.storageClass keeps the settings it states,
// and still binds Immediate when it names no binding mode.
func TestAnS3PoolsClassKeepsItsOtherSettings(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	pool := newPool("tenant-a", func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Spec.EnableS3 = true
		p.Spec.StorageClass = &simplyblockv1alpha2.PoolStorageClass{
			ReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
			MountOptions:  []string{"nconnect=4"},
		}
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), pool)

	reconcileSettled(t, r, "tenant-a")

	class := readClass(t, r, tenantAClassName())
	if got := ptr.From(class.ReclaimPolicy, ""); got != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("reclaimPolicy = %q, want Retain", got)
	}
	if got := ptr.From(class.VolumeBindingMode, ""); got != storagev1.VolumeBindingImmediate {
		t.Errorf("volumeBindingMode = %q, want Immediate", got)
	}
	if len(class.MountOptions) != 1 || class.MountOptions[0] != "nconnect=4" {
		t.Errorf("mountOptions = %v, want [nconnect=4]", class.MountOptions)
	}
	if got := class.Parameters[fsTypeKey]; got != fsTypePNFS {
		t.Errorf("%s = %q, want pnfs", fsTypeKey, got)
	}
}

// An authored class for an S3 pool takes its parameters from ClassParameters
// too, so the mapping itself has to select pnfs.
func TestTheParametersOfAnS3PoolSelectPNFS(t *testing.T) {
	pool := newPool("tenant-a", func(p *simplyblockv1alpha2.StoragePool) {
		p.Spec.EnableS3 = true
		p.Spec.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{Filesystem: "ext4"}
	})

	params := ClassParameters(pool, testClusterUUID)

	if got := params[fsTypeKey]; got != fsTypePNFS {
		t.Errorf("%s = %q, want pnfs", fsTypeKey, got)
	}
}
