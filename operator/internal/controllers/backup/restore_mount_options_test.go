// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that a restored PersistentVolume carries its StorageClass's mount
// options. The operator writes the restored PV itself, so the copy the external
// provisioner makes for a provisioned volume never happens unless restore does it.

package backup

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/lvol"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

var testMountOptions = []string{"noatime", "discard"}

// mountOptionsClass is the target pool's class, with mount options set.
func mountOptionsClass() *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:   metav1.ObjectMeta{Name: testStorageClass},
		Provisioner:  utils.CSIProvisioner,
		MountOptions: testMountOptions,
	}
}

// expectMountOptions checks the volume a claim names against the class's options.
func expectMountOptions(t *testing.T, r *StorageBackupOpsReconciler, claim corev1.PersistentVolumeClaim) {
	t.Helper()
	var volume corev1.PersistentVolume
	if err := r.Get(context.Background(), client.ObjectKey{Name: claim.Spec.VolumeName}, &volume); err != nil {
		t.Fatalf("the restore produced no volume for claim %s: %v", claim.Name, err)
	}
	if !slices.Equal(volume.Spec.MountOptions, testMountOptions) {
		t.Errorf("volume %s mountOptions = %v, want the class's %v",
			volume.Name, volume.Spec.MountOptions, testMountOptions)
	}
}

// Regression: #314. A restored volume ignored its class's mount options, so it
// mounted without them while a provisioned volume of the same class had them.
func TestRestoredVolumeCarriesTheClassMountOptions(t *testing.T) {
	r := opsReconciler(t, singleRestoreAPI(),
		testClusterObject(), testPoolObject(), mountOptionsClass(),
		availableBackup(), restoreOps(testOpsName))

	claims := restoreUntilClaimed(t, r, "restored-claim")

	expectMountOptions(t, r, claims[0])
}

// Regression: #314. The group path writes its own volumes and had the same gap.
func TestGroupRestoredVolumesCarryTheClassMountOptions(t *testing.T) {
	const lvolDB = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const lvolData = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	handleDB := lvol.NewVolumeHandle(testClusterID, testPoolID, lvolDB)
	handleData := lvol.NewVolumeHandle(testClusterID, testPoolID, lvolData)
	api := &fakeControlPlane{
		restoredGroupID: testClusterID + "/restored-cg",
		restoredGroupMembers: []controlplane.RestoredGroupMember{
			{LvolID: lvolDB, MemberName: "db"},
			{LvolID: lvolData, MemberName: "data"},
		},
		volumes: map[string]lvol.Volume{
			string(handleDB):   {Status: cpVolumeOnline},
			string(handleData): {Status: cpVolumeOnline},
		},
		connection: lvol.Connection{
			NQN:       "nqn.2023-01.io.simplyblock:lvol",
			Endpoints: []lvol.Endpoint{{Transport: "tcp", Address: "10.0.0.1", Port: 4420}},
		},
	}
	members := []*simplyblockv1alpha2.StorageBackup{
		groupMemberBackup("member-db", "db"),
		groupMemberBackup("member-data", "data"),
	}
	r := opsReconciler(t, api,
		testClusterObject(), testPoolObject(), mountOptionsClass(),
		members[0], members[1], groupRestoreOps(testOpsName))

	for _, claim := range restoreUntilClaimed(t, r, "restored-claim-db", "restored-claim-data") {
		expectMountOptions(t, r, claim)
	}
}
