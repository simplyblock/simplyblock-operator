// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which kinds the migration reads, and why each one is in the list.
//
// The set is not every CRD the group serves. It is the kinds §7.2 changes, the
// kinds §16 retires or absorbs, and the objects those two sets own or derive a
// name from. A kind nothing in the migration reads is not discovered, because
// listing it costs an API call per namespace and buys nothing.

package discover

import (
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/retired"
)

// The identities of the discoverers, so a kind that reads another's objects
// names it rather than relying on the order of the list below.
const (
	IDStorageClusters   upgrade.ID = "discover-storage-clusters"
	IDStorageClusterOps upgrade.ID = "discover-storage-cluster-ops"
	IDStorageNodeSets   upgrade.ID = "discover-storage-node-sets"
	IDStorageNodes      upgrade.ID = "discover-storage-nodes"
	IDStorageNodeOps    upgrade.ID = "discover-storage-node-ops"
	IDStoragePools      upgrade.ID = "discover-storage-pools"
	IDControlPlanes     upgrade.ID = "discover-control-planes"
	IDStorageBackups    upgrade.ID = "discover-storage-backups"
	IDBackupPolicies    upgrade.ID = "discover-backup-policies"
	IDBackupRestores    upgrade.ID = "discover-backup-restores"
	IDBackupImports     upgrade.ID = "discover-backup-imports"
	IDVolumeMigrations  upgrade.ID = "discover-volume-migrations"
	IDStorageClasses    upgrade.ID = "discover-storage-classes"
	IDNamespaces        upgrade.ID = "discover-namespaces"
	IDPersistentVolumes upgrade.ID = "discover-persistent-volumes"

	// The snapshots, whose id the CSI controller composes the same way a volume
	// handle is composed, so one written before the v2 API migration carries a
	// pool name in the same place. A cluster with no snapshot CRDs installed
	// serves the kind not at all, which Discover reports and skips.
	IDSnapshotContents upgrade.ID = "discover-volume-snapshot-contents"

	// The workload a StorageNodeSet owns, which §20 reparents onto the cluster.
	IDDaemonSets      upgrade.ID = "discover-daemon-sets"
	IDServices        upgrade.ID = "discover-services"
	IDEndpointSlices  upgrade.ID = "discover-endpoint-slices"
	IDServiceAccounts upgrade.ID = "discover-service-accounts"
	IDConfigMaps      upgrade.ID = "discover-config-maps"
	IDSecrets         upgrade.ID = "discover-secrets"
	IDCertificates    upgrade.ID = "discover-certificates"

	IDClaimsEverywhere upgrade.ID = "discover-persistent-volume-claims"
)

// SimplyblockKinds are the custom resources the migration reads.
//
// Seven of them are the converting kinds of §7.2, whose objects the storage
// rewrite touches and whose names feed the derivations of §19. Five are the
// kinds §16.2 renames, absorbs, or retires. The four replication kinds and
// Task are absent: §7.2 leaves them at v1alpha1 untouched, so nothing in this
// migration has a question to ask about them.
func SimplyblockKinds() []upgrade.Discoverer {
	return []upgrade.Discoverer{
		Kind{
			RuleID:  IDStorageClusters,
			Summary: "reads the StorageCluster objects the installation holds",
			List:    &simplyblockv1alpha1.StorageClusterList{},
		},
		Kind{
			RuleID:  IDStorageClusterOps,
			Summary: "reads the StorageClusterOps objects, so an operation in flight can refuse the migration",
			List:    &simplyblockv1alpha1.StorageClusterOpsList{},
			Needs:   []upgrade.ID{IDStorageClusters},
		},
		Kind{
			RuleID:  IDStorageNodeSets,
			Summary: "reads the StorageNodeSet objects §16.1 retires, and the per-node configuration they are the source of truth for",
			List:    &retired.StorageNodeSetList{},
			Needs:   []upgrade.ID{IDStorageClusters},
		},
		Kind{
			RuleID:  IDStorageNodes,
			Summary: "reads the StorageNode objects §20 reparents onto their cluster",
			List:    &simplyblockv1alpha1.StorageNodeList{},
			Needs:   []upgrade.ID{IDStorageNodeSets},
		},
		Kind{
			RuleID:  IDStorageNodeOps,
			Summary: "reads the StorageNodeOps objects, so an operation in flight can refuse the migration",
			List:    &simplyblockv1alpha1.StorageNodeOpsList{},
			Needs:   []upgrade.ID{IDStorageNodes},
		},
		Kind{
			RuleID:  IDStoragePools,
			Summary: "reads the StoragePool objects, whose names derive a StorageClass name and a node label key",
			List:    &simplyblockv1alpha1.StoragePoolList{},
			Needs:   []upgrade.ID{IDStorageClusters},
		},
		Kind{
			RuleID:  IDControlPlanes,
			Summary: "reads the ControlPlane objects that adopt the control-plane workload",
			List:    &simplyblockv1alpha1.ControlPlaneList{},
		},
		Kind{
			RuleID:  IDStorageBackups,
			Summary: "reads the StorageBackup objects whose status §7.2 regroups",
			List:    &simplyblockv1alpha1.StorageBackupList{},
		},
		Kind{
			RuleID:  IDBackupPolicies,
			Summary: "reads the BackupPolicy objects §16.2 copies to StorageBackupPolicy",
			List:    &retired.BackupPolicyList{},
		},
		Kind{
			RuleID:  IDBackupRestores,
			Summary: "reads the BackupRestore objects §16.2 absorbs into StorageBackupOps",
			List:    &retired.BackupRestoreList{},
		},
		Kind{
			RuleID:  IDBackupImports,
			Summary: "reads the BackupImport objects §16.2 retires",
			List:    &retired.BackupImportList{},
		},
		Kind{
			RuleID:  IDVolumeMigrations,
			Summary: "reads the VolumeMigration objects §16.2 absorbs into the cluster-scoped PersistentVolumeOps",
			List:    &retired.VolumeMigrationList{},
		},
	}
}

// OwnedKinds are the workload objects a StorageNodeSet owns by controller
// reference, and which §20 has to reparent onto the StorageCluster before the
// set can be deleted.
//
// They are read because Kubernetes garbage collection removes exactly this set
// when the set goes. A dependent this list misses is one the preflight cannot
// see, so the migration would delete the set and find out afterward, which is
// the failure §20's ordering exists to prevent.
func OwnedKinds() []upgrade.Discoverer {
	return []upgrade.Discoverer{
		Kind{
			RuleID:  IDDaemonSets,
			Summary: "reads the storage-node DaemonSet a StorageNodeSet owns",
			List:    &appsv1.DaemonSetList{},
			Needs:   []upgrade.ID{IDStorageNodeSets},
			Where:   Occupied,
		},
		Kind{
			RuleID:  IDServices,
			Summary: "reads the storage-node API and SPDK proxy Services a StorageNodeSet owns",
			List:    &corev1.ServiceList{},
			Needs:   []upgrade.ID{IDStorageNodeSets},
			Where:   Occupied,
		},
		Kind{
			RuleID:  IDEndpointSlices,
			Summary: "reads the EndpointSlices that publish a set's API pods",
			List:    &discoveryv1.EndpointSliceList{},
			Needs:   []upgrade.ID{IDStorageNodeSets},
			Where:   Occupied,
		},
		Kind{
			RuleID:  IDServiceAccounts,
			Summary: "reads the ServiceAccount the storage-node DaemonSet runs as",
			List:    &corev1.ServiceAccountList{},
			Needs:   []upgrade.ID{IDStorageNodeSets},
			Where:   Occupied,
		},
		Kind{
			RuleID:  IDConfigMaps,
			Summary: "reads the per-node ConfigMaps a StorageNodeSet owns",
			List:    &corev1.ConfigMapList{},
			Needs:   []upgrade.ID{IDStorageNodeSets},
			Where:   Occupied,
		},
		Kind{
			RuleID:  IDSecrets,
			Summary: "reads the Secrets in the installation, including the serving certificates' own",
			List:    &corev1.SecretList{},
			Needs:   []upgrade.ID{IDStorageNodeSets},
			Where:   Occupied,
		},
		Kind{
			RuleID: IDCertificates,
			Summary: "reads the cert-manager Certificates a StorageNodeSet owns, where cert-manager " +
				"is the TLS provider and the kind is served at all",
			List:  certificateList(),
			Needs: []upgrade.ID{IDStorageNodeSets},
			Where: Occupied,
		},
	}
}

// certificateList is the list prototype for cert-manager's Certificate, which
// this repository has no Go type for: internal/utils builds one as an
// unstructured object. A cluster whose TLS provider is not cert-manager does
// not serve the kind at all, which the discoverer reports and skips.
func certificateList() *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "cert-manager.io",
		Version: "v1",
		Kind:    "CertificateList",
	})
	return list
}

// CoreKinds are the Kubernetes objects the migration reads that belong to no
// simplyblock API version.
//
// Each is here because a check needs it rather than because it is nearby. The
// namespaces are what §19.2's derived names are built from and what §19.10's
// fifth check compares across. The StorageClasses are what a pool derives and
// what a collision would already have produced. The PersistentVolumes carry
// the volume handles of §16.4.
func CoreKinds() []upgrade.Discoverer {
	return []upgrade.Discoverer{
		Kind{
			RuleID:  IDNamespaces,
			Summary: "reads the namespaces a derived name is built from, and that a cluster-scoped kind loses",
			List:    &corev1.NamespaceList{},
		},
		Kind{
			RuleID:  IDStorageClasses,
			Summary: "reads the StorageClass objects a StoragePool derives, so a name collision is visible before it is created",
			List:    &storagev1.StorageClassList{},
		},
		Kind{
			RuleID:  IDPersistentVolumes,
			Summary: "reads the PersistentVolume objects whose volume handles §16.4 normalizes",
			List:    &corev1.PersistentVolumeList{},
		},
		Kind{
			RuleID:  IDSnapshotContents,
			Summary: "reads the VolumeSnapshotContent objects whose snapshot handles §16.4 normalizes too",
			List:    &snapshotv1.VolumeSnapshotContentList{},
		},
	}
}

// ClaimKinds are the PersistentVolumeClaims, which are read separately because
// they are the one kind this migration reads that belongs to a workload rather
// than to the installation.
//
// They are read across the whole cluster and not only where the custom
// resources are. A claim lives in the namespace of the pod that mounts it,
// which is any namespace at all, and §16.3's annotation keys sit on them.
func ClaimKinds() []upgrade.Discoverer {
	return []upgrade.Discoverer{
		Kind{
			RuleID: IDClaimsEverywhere,
			Summary: "reads the PersistentVolumeClaim objects of every namespace, because §16.3's " +
				"annotation keys sit on them and a claim lives where its workload does",
			List: &corev1.PersistentVolumeClaimList{},
		},
	}
}
