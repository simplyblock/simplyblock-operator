// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The class of the control plane's volumes, chosen from the environment
// allowlist of design-controlplane-storage.md §6.6: the platform's own block
// storage where the environment is listed and its driver serves a class, and
// the control plane's local storage driver everywhere else.

package controlplane

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/inventory"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// classChoice is the class a fresh install records. The zero value means
// nothing is to be chosen: a class is named or recorded already, or the
// database exists and its claims keep the class they were created with.
type classChoice struct {
	// name is the class to record. Empty on the EBS path, whose gp3 class is
	// recorded once the prerequisite installed it.
	name string
	// viaEBS is the EKS path: the EBS CSI driver and a gp3 class are installed as
	// prerequisites when missing.
	viaEBS bool
}

// platform is the block-storage driver an environment provides, and the class
// of it to fall back to when the default class is not the driver's.
type platform struct {
	provisioner string
	fallback    string
}

type environmentKey struct {
	distribution inventory.Distribution
	provider     inventory.Provider
}

// platformClasses is the allowlist. An environment not listed has no platform
// class, whatever its default StorageClass is, and EKS takes the EBS path.
var platformClasses = map[environmentKey]platform{
	{inventory.DistributionGKE, inventory.ProviderGCE}:         {"pd.csi.storage.gke.io", "standard-rwo"},
	{inventory.DistributionAKS, inventory.ProviderAzure}:       {"disk.csi.azure.com", "managed-csi"},
	{inventory.DistributionOKE, inventory.ProviderOCI}:         {"blockvolume.csi.oraclecloud.com", "oci-bv"},
	{inventory.DistributionOpenShift, inventory.ProviderAWS}:   {"ebs.csi.aws.com", "gp3-csi"},
	{inventory.DistributionOpenShift, inventory.ProviderGCE}:   {"pd.csi.storage.gke.io", "standard-csi"},
	{inventory.DistributionOpenShift, inventory.ProviderAzure}: {"disk.csi.azure.com", "managed-csi"},
}

// usesLocalStorage reports whether the control plane's volumes come from its
// local storage driver, which is when the driver's objects are applied.
func usesLocalStorage(cp *simplyblockv1alpha2.ControlPlane) bool {
	return storageClassOf(cp) == LocalStorageClassName
}

// chooseStorageClass decides the class a fresh install records. It decides
// only before the database exists and while no class is named or recorded,
// because a changed claim template replaces every FoundationDB process group
// and fails every later apply of the Prometheus StatefulSet.
func (r *ControlPlaneReconciler) chooseStorageClass(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (classChoice, error) {
	if storageClassOf(cp) != "" {
		return classChoice{}, nil
	}
	exists, err := r.databaseExists(ctx, cp)
	if err != nil || exists {
		return classChoice{}, err
	}

	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return classChoice{}, fmt.Errorf("listing nodes to tell the Kubernetes distribution: %w", err)
	}
	env := inventory.DetectEnvironment(nil, nodes.Items)
	if r.OpenShift {
		env.Distribution = inventory.DistributionOpenShift
	}
	if env.Distribution == inventory.DistributionEKS && env.Provider == inventory.ProviderAWS {
		return classChoice{viaEBS: true}, nil
	}

	p, listed := platformClasses[environmentKey{env.Distribution, env.Provider}]
	if !listed {
		return classChoice{name: LocalStorageClassName}, nil
	}
	var classes storagev1.StorageClassList
	if err := r.List(ctx, &classes); err != nil {
		return classChoice{}, fmt.Errorf("listing StorageClasses: %w", err)
	}
	return classChoice{name: platformClass(p, classes.Items)}, nil
}

// platformClass is the cluster's default class when the platform's driver
// provisions it, else the platform's fallback class when it exists and is the
// driver's, else the local storage driver's.
func platformClass(p platform, classes []storagev1.StorageClass) string {
	if def := defaultClass(classes); def != nil && def.Provisioner == p.provisioner {
		return def.Name
	}
	i := slices.IndexFunc(classes, func(sc storagev1.StorageClass) bool { return sc.Name == p.fallback })
	if i >= 0 && classes[i].Provisioner == p.provisioner {
		return p.fallback
	}
	return LocalStorageClassName
}

// defaultClass is the class Kubernetes gives a claim naming none: of the
// classes marked default, the most recently created, and of those created at
// once, the first by name.
func defaultClass(classes []storagev1.StorageClass) *storagev1.StorageClass {
	var best *storagev1.StorageClass
	for i := range classes {
		sc := &classes[i]
		if sc.Annotations[defaultClassAnnotation] != "true" {
			continue
		}
		if best == nil {
			best = sc
			continue
		}
		newer := sc.CreationTimestamp.After(best.CreationTimestamp.Time)
		same := sc.CreationTimestamp.Equal(&best.CreationTimestamp)
		if newer || (same && sc.Name < best.Name) {
			best = sc
		}
	}
	return best
}

// databaseExists reports whether the FoundationDB cluster exists. On a fresh
// cluster its kind may not be served yet, since the CRDs are themselves a
// prerequisite, and then nothing of it exists.
func (r *ControlPlaneReconciler) databaseExists(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) (bool, error) {
	fdb := &unstructured.Unstructured{}
	fdb.SetGroupVersionKind(fdbClusterGVK)
	err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: ComponentFDBCluster}, fdb)
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return false, nil
	default:
		return false, fmt.Errorf("reading the FoundationDB cluster: %w", err)
	}
}
