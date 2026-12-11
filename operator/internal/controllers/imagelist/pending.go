// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which rollout: Upgrade entries wait for the upgrade operation
// (design-image-list.md §8.5). ultra and spdk-proxy are pending where the
// cluster's storage nodes report another SPDK or SPDK proxy image than their
// resolution, and simplyblock where the ControlPlane's rolled-out Deployments
// run another image than its own resolution. node-agent is not: its
// DaemonSet rolls a new image itself, so a difference there is a rollout in
// progress, as for an entry of rollout: Auto.

package imagelist

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/controllers/controlplane"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// observed is what one StorageCluster's workloads run.
type observed struct {
	// cluster is the StorageCluster as `<namespace>/<name>`.
	cluster string
	// nodeSpdk are the SPDK images its storage nodes report, of the nodes
	// that follow the cluster's resolution rather than a field of their own.
	nodeSpdk []string
	// nodeProxy are the SPDK proxy images its storage nodes report, of the
	// nodes without a proxy image of their own.
	nodeProxy []string
}

// pendingKey is one pending entry, for the installation where cluster is
// empty.
type pendingKey struct {
	name    images.Name
	cluster string
	// object is the resolved.yaml key of the object whose own resolution is
	// pending, such as ControlPlane/<namespace>/<name>.
	object string
}

// markPending sets Pending on every rollout: Upgrade resolution a cluster's
// workloads do not run yet, under the cluster where its keys resolve the entry
// apart and on the installation's resolution otherwise, and returns the
// pending entries, sorted.
// controlPlaneRun is what one ControlPlane's Deployments run, once each of
// their rollouts is complete.
type controlPlaneRun struct {
	// key is the ControlPlane as resolved.yaml keys it.
	key string
	// images are the images of every container of its Deployments.
	images []string
}

// controlPlaneDeployments are the Deployments that run the control plane's own
// image. The FoundationDB operator's runs its own.
var controlPlaneDeployments = []string{
	controlplane.ComponentWebAPI, controlplane.ComponentTasks,
	controlplane.ComponentMonitoring, controlplane.ComponentAdminControl,
}

// markControlPlanePending sets Pending on the simplyblock resolution a
// ControlPlane's Deployments do not run: the ControlPlane's own, from its
// spec, where resolved.yaml records one, and the installation's otherwise. The
// installation's default does not decide for a ControlPlane whose spec names
// its image, since nothing deploys it there.
func markControlPlanePending(all *images.Resolutions, runs []controlPlaneRun) []pendingKey {
	var out []pendingKey
	for _, run := range runs {
		res, own := all.Objects[run.key][images.Simplyblock]
		if !own {
			res = all.Images[images.Simplyblock]
		}
		if res.Rollout != images.RolloutUpgrade || res.Rejected || res.Image == "" ||
			!slices.ContainsFunc(run.images, func(image string) bool {
				return !res.SameImage(resolutionOf(image))
			}) {
			continue
		}
		res.Pending = true
		key := pendingKey{name: images.Simplyblock}
		if own {
			key.object = run.key
			all.Objects[run.key][images.Simplyblock] = res
		} else {
			all.Images[images.Simplyblock] = res
		}
		out = append(out, key)
	}
	return out
}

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
		runsAll := func(reports []string) func(images.Resolution) bool {
			return func(res images.Resolution) bool {
				return !slices.ContainsFunc(reports, func(reported string) bool {
					return reported != "" && !res.SameImage(resolutionOf(reported))
				})
			}
		}
		check(images.Name(images.Ultra), runsAll(obs.nodeSpdk))
		check(images.Name(images.SPDKProxy), runsAll(obs.nodeProxy))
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

// observe reads the SPDK and SPDK proxy images each StorageCluster's nodes
// report, of the nodes that neither state an image of their own nor belong to
// a cluster stating one.
//
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters;storagenodes,verbs=get;list;watch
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
		// A cluster stating its own image runs it by its own choice, so its
		// nodes say nothing about the installation's resolution.
		var ownSpdk, ownProxy bool
		if workload := cluster.Spec.StorageNodes; workload != nil {
			ownSpdk, ownProxy = workload.SpdkImage != "", workload.SpdkProxyImage != ""
		}
		for j := range nodes.Items {
			node := &nodes.Items[j]
			if node.Namespace != cluster.Namespace || node.Spec.ClusterRef != cluster.Name {
				continue
			}
			if !ownSpdk && node.Spec.Config.SpdkImage == "" {
				obs.nodeSpdk = append(obs.nodeSpdk, node.Status.SpdkImage)
			}
			if !ownProxy && node.Spec.Config.SpdkProxyImage == "" {
				obs.nodeProxy = append(obs.nodeProxy, node.Status.SpdkProxyImage)
			}
		}
		out = append(out, obs)
	}
	return out, nil
}

// observeControlPlanes reads the images each ControlPlane's Deployments run. A
// ControlPlane whose Deployments are missing or still rolling is left out: a
// rollout in progress is not yet an image the control plane runs.
//
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=controlplanes,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch
func (r *Reconciler) observeControlPlanes(ctx context.Context) ([]controlPlaneRun, error) {
	var list simplyblockv1alpha2.ControlPlaneList
	if err := r.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list ControlPlanes: %w", err)
	}
	var out []controlPlaneRun
	for i := range list.Items {
		cp := &list.Items[i]
		run := controlPlaneRun{key: "ControlPlane/" + cp.Namespace + "/" + cp.Name}
		complete := true
		for _, name := range controlPlaneDeployments {
			var d appsv1.Deployment
			err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: name}, &d)
			if apierrors.IsNotFound(err) {
				complete = false
				break
			}
			if err != nil {
				return nil, fmt.Errorf("read Deployment %s/%s: %w", cp.Namespace, name, err)
			}
			if !rolledOut(&d) {
				complete = false
				break
			}
			for _, c := range d.Spec.Template.Spec.Containers {
				run.images = append(run.images, c.Image)
			}
		}
		if complete {
			out = append(out, run)
		}
	}
	return out, nil
}

// rolledOut reports whether every replica of the Deployment runs its current
// template and is ready and available.
func rolledOut(d *appsv1.Deployment) bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	st := d.Status
	return st.ObservedGeneration >= d.Generation && st.UpdatedReplicas == want &&
		st.ReadyReplicas == want && st.AvailableReplicas == want && st.Replicas == want
}
