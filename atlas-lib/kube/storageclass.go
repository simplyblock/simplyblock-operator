// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"

	"github.com/simplyblock/atlas/errs"
)

// QoSLimits are the per-volume quality-of-service caps a StorageClass may set.
// A zero field means "unset" (no limit).
type QoSLimits struct {
	// RWIOPS caps combined read+write IOPS (qos_rw_iops).
	RWIOPS int
	// RWMBytes caps combined read+write throughput in MiB/s (qos_rw_mbytes).
	RWMBytes int
	// RMBytes caps read throughput in MiB/s (qos_r_mbytes).
	RMBytes int
	// WMBytes caps write throughput in MiB/s (qos_w_mbytes).
	WMBytes int
}

// Properties are the provisioning parameters parsed from a StorageClass: the
// full set the CSI controller reads at CreateVolume, in typed form. It is the
// control-plane-side view of how a volume was provisioned, available to any
// component with StorageClass access (e.g., the operator's rebalancer), as
// opposed to the host sysfs view exposed by the `nvme` package.
type Properties struct {
	// Pool is the storage pool the volume is created in (pool_name).
	Pool string
	// Fabric is the transport fabric (`fabric`), e.g., `tcp`.
	Fabric string
	// ClusterID pins provisioning to a specific storage cluster (`cluster_id`),
	// and is empty when the class does not target one explicitly.
	ClusterID string
	// MaxSize caps volume growth (`max_size`), and is empty when unset. Kept as the raw
	// string because the control plane accepts size suffixes (e.g., "10G").
	MaxSize string
	// MaxNamespacePerSubsys is how many NVMe namespaces may share one subsystem
	// (max_namespace_per_subsys). A value > 1 makes volumes of this class
	// "namespaced": they share a subsystem with siblings. See IsMultiNamespace.
	MaxNamespacePerSubsys int
	// Encryption enables volume encryption (encryption).
	Encryption bool
	// ClientCompression enables client-side (VDO) compression (client_compression),
	// independent of the server-side Compression concept and of
	// ClientDeduplication.
	ClientCompression bool
	// ClientDeduplication enables client-side (VDO) deduplication
	// (client_deduplication), independent of ClientCompression.
	ClientDeduplication bool
	// QoS holds the quality-of-service caps.
	QoS QoSLimits
}

// WantsVDO reports whether either client-side parameter is set, which is the
// one answer the capability check, the topology gate, and the node's VDO
// device management all key off (ParamClientCompression/ParamClientDeduplication
// are independent parameters, but both need a working VDO stack to run at all).
func (p Properties) WantsVDO() bool { return p.ClientCompression || p.ClientDeduplication }

// IsMultiNamespace reports whether volumes provisioned by this class share an
// NVMe subsystem with sibling volumes (max_namespace_per_subsys > 1). Such a
// volume cannot be migrated or rebalanced on its own, because moving it would
// disturb every other volume sharing the subsystem.
//
// This is the StorageClass-based counterpart to nvme.Subsystem.IsMultiNamespace:
// same question, answered from the provisioning parameters the operator can read
// centrally, rather than from host sysfs it cannot.
func (p Properties) IsMultiNamespace() bool {
	return p.MaxNamespacePerSubsys > 1
}

// PropertiesFromStorageClass parses the atlas-recognized provisioning parameters
// from sc. It returns errs.ErrUnsupported if sc is nil or not provisioned by this
// driver. A present-but-malformed numeric parameter yields an error (a
// misconfigured StorageClass should surface, not be silently defaulted).
func PropertiesFromStorageClass(sc *storagev1.StorageClass) (Properties, error) {
	if sc == nil || sc.Provisioner != DriverName {
		return Properties{}, fmt.Errorf("storageclass: %w", errs.ErrUnsupported)
	}
	p := sc.Parameters

	maxNS, err := IntParam(p, ParamMaxNamespacePerSubsys, 1)
	if err != nil {
		return Properties{}, err
	}
	encryption, err := BoolParam(p, ParamEncryption, false)
	if err != nil {
		return Properties{}, err
	}
	clientCompression, err := BoolParam(p, ParamClientCompression, false)
	if err != nil {
		return Properties{}, err
	}
	clientDeduplication, err := BoolParam(p, ParamClientDeduplication, false)
	if err != nil {
		return Properties{}, err
	}
	qos, err := qosFromParams(p)
	if err != nil {
		return Properties{}, err
	}

	return Properties{
		Pool:                  StringParam(p, ParamPool, ""),
		Fabric:                StringParam(p, ParamFabric, ""),
		ClusterID:             StringParam(p, ParamClusterID, ""),
		MaxSize:               StringParam(p, ParamMaxSize, ""),
		MaxNamespacePerSubsys: maxNS,
		Encryption:            encryption,
		ClientCompression:     clientCompression,
		ClientDeduplication:   clientDeduplication,
		QoS:                   qos,
	}, nil
}

// qosFromParams reads the four ceilings through the generation-aware resolver in
// qos.go, so a class written under either vocabulary parses the same. Which key
// carried the value is not recorded: a Properties describes how a volume was
// provisioned, and the spelling the class happened to use is not part of that.
func qosFromParams(p map[string]string) (QoSLimits, error) {
	rwIOPS, err := qosCeilingFromParams(p, CeilingIOPS)
	if err != nil {
		return QoSLimits{}, err
	}
	rwMB, err := qosCeilingFromParams(p, CeilingMBytesPerSec)
	if err != nil {
		return QoSLimits{}, err
	}
	rMB, err := qosCeilingFromParams(p, CeilingReadMBytesPerSec)
	if err != nil {
		return QoSLimits{}, err
	}
	wMB, err := qosCeilingFromParams(p, CeilingWriteMBytesPerSec)
	if err != nil {
		return QoSLimits{}, err
	}
	return QoSLimits{RWIOPS: rwIOPS, RWMBytes: rwMB, RMBytes: rMB, WMBytes: wMB}, nil
}

// qosCeilingFromParams parses one ceiling, naming the key the value actually
// came from in an error. Reporting the newest spelling for a value that was
// written under the oldest would send somebody to a key their class does not
// have.
func qosCeilingFromParams(p map[string]string, ceiling QoSCeiling) (int, error) {
	for _, key := range qosParamKeys[ceiling] {
		if v, ok := p[key]; ok && v != "" {
			return IntParam(p, key, 0)
		}
	}
	return 0, nil
}

// StorageClassNameFromPV returns the name of the StorageClass that provisioned
// pv, and whether one is set. It reads Spec.StorageClassName, falling back to
// the legacy beta annotation for PVs created before it was promoted.
func StorageClassNameFromPV(pv *corev1.PersistentVolume) (string, bool) {
	if pv == nil {
		return "", false
	}
	if name := pv.Spec.StorageClassName; name != "" {
		return name, true
	}
	if name := pv.Annotations["volume.beta.kubernetes.io/storage-class"]; name != "" {
		return name, true
	}
	return "", false
}

// ResolvePropertiesForPV resolves the StorageClass that provisioned pv via r and
// returns its parsed Properties. It returns errs.ErrUnsupported if pv is not a
// volume managed by this driver, and errs.ErrNotFound if pv names no
// StorageClass.
// Only StorageClassByName is used, so r can be any type implementing that method.
func ResolvePropertiesForPV(ctx context.Context, r Resolver, pv *corev1.PersistentVolume) (Properties, error) {
	if !IsManaged(pv) {
		return Properties{}, fmt.Errorf("pv %q: %w", pvName(pv), errs.ErrUnsupported)
	}
	name, ok := StorageClassNameFromPV(pv)
	if !ok {
		return Properties{}, fmt.Errorf("pv %q: no storage class: %w", pvName(pv), errs.ErrNotFound)
	}
	sc, err := r.StorageClassByName(ctx, name)
	if err != nil {
		return Properties{}, fmt.Errorf("pv %q: storage class %q: %w", pvName(pv), name, err)
	}
	props, err := PropertiesFromStorageClass(sc)
	if err != nil {
		return Properties{}, fmt.Errorf("pv %q: storage class %q: %w", pvName(pv), name, err)
	}
	return props, nil
}
