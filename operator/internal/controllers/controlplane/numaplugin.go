// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The NUMA device plugin the ControlPlane owns, from the embedded manifest.
//
// It is one DaemonSet for the Kubernetes cluster, in the operator's namespace,
// which is where the singleton ControlPlane lives, so the ControlPlane can own it
// and garbage collection removes it with the ControlPlane. It selects every worker
// a StorageCluster enrolled, so it does not depend on which cluster that is. The
// OpenShift node bootstrap does not look the pods up; it waits for the node's
// numa-align allocatable, which the kubelet reports only while the plugin is registered.

package controlplane

import (
	"bytes"
	"context"
	_ "embed"
	"errors"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// NUMAPluginImageEnv names the image the plugin runs, so a disconnected
// installation points it at a mirror. The image list's resolver reads it as
// the override of the numa-plugin entry.
const NUMAPluginImageEnv = "SB_NUMA_PLUGIN_IMAGE"

// numaPluginSELinuxType is the SELinux type the plugin runs with off OpenShift.
//
// The plugin registers by connecting to the kubelet's socket, and SELinux decides
// that by the type the kubelet runs as. The manifest's container_device_plugin_t
// may connect to OpenShift's kubelet, which runs as kubelet_t. RKE2 runs its
// kubelet as container_runtime_t, which that type may not connect to: the plugin
// logged "failed to connect to kubelet: context deadline exceeded", gave up, and
// the node never advertised numa-align, so no storage pod was scheduled there.
// What a kubelet runs as is the distribution's choice, so off OpenShift the
// plugin takes the type no policy confines. It stays unprivileged, with every
// capability dropped and a read-only root filesystem.
const numaPluginSELinuxType = "spc_t"

// numaPluginManifest is the plugin's ServiceAccount and DaemonSet.
//
//go:embed manifests/numa-resource-plugin.yaml
var numaPluginManifest []byte

// numaPluginObjects decodes the manifest, the account first and the DaemonSet
// second, into the ControlPlane's namespace. Decoding is strict, so a misspelled
// field in the file fails here rather than being dropped.
func (r *ControlPlaneReconciler) numaPluginObjects(
	cp *simplyblockv1alpha2.ControlPlane,
) ([]client.Object, error) {
	docs := bytes.Split(numaPluginManifest, []byte("\n---\n"))
	account, daemonSet := &corev1.ServiceAccount{}, &appsv1.DaemonSet{}
	if len(docs) != 2 ||
		yaml.UnmarshalStrict(docs[0], account) != nil || yaml.UnmarshalStrict(docs[1], daemonSet) != nil ||
		len(daemonSet.Spec.Template.Spec.Containers) == 0 {
		return nil, errors.New("the NUMA plugin manifest is not an account followed by a daemon set")
	}
	account.Namespace, daemonSet.Namespace = cp.Namespace, cp.Namespace
	container := &daemonSet.Spec.Template.Spec.Containers[0]
	container.Image = image(images.NUMAPlugin)
	if !r.OpenShift {
		if container.SecurityContext == nil {
			container.SecurityContext = &corev1.SecurityContext{}
		}
		container.SecurityContext.SELinuxOptions = &corev1.SELinuxOptions{Type: numaPluginSELinuxType}
	}
	return []client.Object{account, daemonSet}, nil
}

// applyNUMAPlugin applies the plugin owned by the ControlPlane. It is applied
// whichever source the ControlPlane names: a remote control plane still has
// storage workers beside it.
func (r *ControlPlaneReconciler) applyNUMAPlugin(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) error {
	objects, err := r.numaPluginObjects(cp)
	if err != nil {
		return err
	}
	return applyAll(ctx, r.Client, cp, r.Scheme, objects)
}
