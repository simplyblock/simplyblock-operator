// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the class of a pool whose volumeDefaults.filesystem is pnfs: that
// it selects the pnfs fstype, which is what makes its volumes pNFS exports,
// and that a pool for S3 buckets gets the Immediate binding it states, since
// no pod ever mounts a bucket's claim.

package pool

import (
	"testing"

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

// A pool for S3 buckets is a pNFS pool whose class binds Immediate.
func TestAPNFSPoolForBucketsGetsAPNFSClassBindingImmediate(t *testing.T) {
	cp, rec := newControlPlane(t), &recorder{}
	pool := newPool("tenant-a", func(p *simplyblockv1alpha2.StoragePool) {
		p.Status.UUID = testPoolUUID
		p.Spec.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{Filesystem: fsTypePNFS}
		p.Spec.StorageClass = &simplyblockv1alpha2.PoolStorageClass{
			VolumeBindingMode: storagev1.VolumeBindingImmediate,
		}
	})
	r := newReconciler(t, cp, rec, newCluster(testClusterUUID), pool)

	reconcileSettled(t, r, "tenant-a")

	class := readClass(t, r, tenantAClassName())
	if got := class.Parameters[fsTypeKey]; got != fsTypePNFS {
		t.Errorf("%s = %q, want pnfs", fsTypeKey, got)
	}
	if got := ptr.From(class.VolumeBindingMode, ""); got != storagev1.VolumeBindingImmediate {
		t.Errorf("volumeBindingMode = %q, want Immediate", got)
	}
}
