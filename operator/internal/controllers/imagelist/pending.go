// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which rollout: Upgrade entries wait for the upgrade operation
// (design-image-list.md §8.5). An entry of rollout: Upgrade is pending where
// its resolution is not the image its workloads run: for ultra, the SPDK image
// the cluster's storage nodes report; for node-agent, the images the pods of
// the cluster's storage-node DaemonSet run. A runtime's image ID is not read,
// since it may name a platform manifest rather than the manifest list the
// release pins: a pod's spec names the reference it was started from.

package imagelist

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlaskube "github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// observed is what one StorageCluster's workloads run.
type observed struct {
	// cluster is the StorageCluster as `<namespace>/<name>`.
	cluster string
	// nodeSpdk are the SPDK images its storage nodes report, of the nodes
	// that follow the cluster's resolution rather than a field of their own.
	nodeSpdk []string
	// agentPods are, per pod of its storage-node DaemonSet, the images of the
	// pod's containers.
	agentPods [][]string
}

// pendingKey is one pending entry, for the installation where cluster is
// empty.
type pendingKey struct {
	name    images.Name
	cluster string
}

// markPending sets Pending on every rollout: Upgrade resolution a cluster's
// workloads do not run yet, under the cluster where its keys resolve the entry
// apart and on the installation's resolution otherwise, and returns the
// pending entries, sorted.
func markPending(all *images.Resolutions, clusters []observed) []pendingKey {
	set := map[pendingKey]bool{}
	for _, obs := range clusters {
		check := func(name images.Name, runs func(images.Resolution) bool) {
			res, own := all.Clusters[obs.cluster][name]
			if !own {
				res = all.Images[name]
			}
			if res.Rollout != images.RolloutUpgrade || res.Rejected || res.Image == "" || runs(res) {
				return
			}
			key := pendingKey{name: name}
			if own {
				key.cluster = obs.cluster
			}
			set[key] = true
		}
		check(images.Name(images.Ultra), func(res images.Resolution) bool {
			return !slices.ContainsFunc(obs.nodeSpdk, func(reported string) bool {
				return reported != "" && !res.SameImage(resolutionOf(reported))
			})
		})
		check(images.Name(images.NodeAgent), func(res images.Resolution) bool {
			return !slices.ContainsFunc(obs.agentPods, func(pod []string) bool {
				return !slices.ContainsFunc(pod, func(image string) bool { return res.SameImage(resolutionOf(image)) })
			})
		})
	}

	out := make([]pendingKey, 0, len(set))
	for key := range set {
		out = append(out, key)
		if key.cluster == "" {
			res := all.Images[key.name]
			res.Pending = true
			all.Images[key.name] = res
			continue
		}
		res := all.Clusters[key.cluster][key.name]
		res.Pending = true
		all.Clusters[key.cluster][key.name] = res
	}
	slices.SortFunc(out, func(a, b pendingKey) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.cluster, b.cluster))
	})
	return out
}

// resolutionOf is a reported reference as a resolution, carrying its digest
// where it names one.
func resolutionOf(image string) images.Resolution {
	res := images.Resolution{Image: image}
	if ref, err := images.ParseReference(image); err == nil {
		res.Digest = ref.Digest
	}
	return res
}

// observe reads what every StorageCluster's workloads run: the SPDK image each
// of its nodes reports, of the nodes without an image of their own, and the
// images of its storage-node pods.
//
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters;storagenodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
func (r *Reconciler) observe(ctx context.Context) ([]observed, error) {
	var clusters simplyblockv1alpha2.StorageClusterList
	if err := r.List(ctx, &clusters); err != nil {
		return nil, fmt.Errorf("list StorageClusters: %w", err)
	}
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("list StorageNodes: %w", err)
	}
	out := make([]observed, 0, len(clusters.Items))
	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		obs := observed{cluster: client.ObjectKeyFromObject(cluster).String()}
		for j := range nodes.Items {
			node := &nodes.Items[j]
			if node.Namespace == cluster.Namespace && node.Spec.ClusterRef == cluster.Name &&
				node.Spec.Config.SpdkImage == "" {
				obs.nodeSpdk = append(obs.nodeSpdk, node.Status.SpdkImage)
			}
		}
		pods, err := r.agentPods(ctx, cluster)
		if err != nil {
			return nil, err
		}
		obs.agentPods = pods
		out = append(out, obs)
	}
	return out, nil
}

// agentPods lists, per pod of a cluster's storage-node DaemonSet, the images
// of the pod's containers, its init containers included.
func (r *Reconciler) agentPods(ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster) ([][]string, error) {
	var ds appsv1.DaemonSet
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: atlaskube.StorageNodeSetDaemonSetName(cluster.Name)}
	if err := r.Get(ctx, key, &ds); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read DaemonSet %s: %w", key, err)
	}
	if ds.Spec.Selector == nil {
		return nil, nil
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(cluster.Namespace),
		client.MatchingLabels(ds.Spec.Selector.MatchLabels)); err != nil {
		return nil, fmt.Errorf("list the pods of DaemonSet %s: %w", key, err)
	}
	out := make([][]string, 0, len(pods.Items))
	for i := range pods.Items {
		var running []string
		for _, c := range append(slices.Clone(pods.Items[i].Spec.InitContainers), pods.Items[i].Spec.Containers...) {
			running = append(running, c.Image)
		}
		out = append(out, running)
	}
	return out, nil
}
