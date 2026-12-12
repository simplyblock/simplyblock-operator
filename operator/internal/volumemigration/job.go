// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The node-pinned Job every host-side migration mode runs in, and the image it
// runs.
//
// Both live here because both are asked by two controllers that must not answer
// differently. Validation, release, and replication preconnect are the same
// binary reading the same host state, so a Job that differed in its mounts or
// its privileges between them would be deciding about a fabric it cannot see.
// The image is the same question one step earlier: the binary in the Job has to
// be the one the cluster pinned.

package volumemigration

import (
	"context"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// JobParams holds the caller-specific knobs for BuildJob.
type JobParams struct {
	Name          string
	Namespace     string
	OwnerRef      metav1.OwnerReference
	Hostname      string
	Image         string
	ContainerName string
	Mode          string
	Env           []corev1.EnvVar
	BackoffLimit  int32
	TTL           int32
	Deadline      int64

	// Tolerations are what the Job tolerates on the node it is pinned to.
	//
	// It is pinned by nodeSelector, which asks the scheduler for that node and
	// does not excuse the Job from its taints. On a fleet that dedicates
	// machines to storage the node it has to run on is tainted, and a Job
	// tolerating nothing stays Pending until its deadline kills it, which for a
	// validation Job leaves the paths it was to check connected and nothing to
	// disconnect them. JobPlacement reads the cluster's own tolerations, which
	// are the taints this deployment was told about.
	Tolerations []corev1.Toleration

	// TerminationMessagePath is where the container writes the result the
	// operator reads back, and empty for a mode that reports none.
	TerminationMessagePath string
}

// JobPlacement is what the cluster says about running a Job against one of its
// nodes: which image, and what the node's taints require.
//
// The two travel together because they come from one object and a caller needs
// both to build a Job that runs. Reading them separately listed the clusters
// twice for one answer.
type JobPlacement struct {
	// Image is the simplyblock-rebalancer image RebalancerImage resolves for
	// the cluster.
	Image string

	// Tolerations are the cluster's storage-node tolerations.
	Tolerations []corev1.Toleration
}

// BuildJob creates a node-pinned privileged Job running simplyblock-rebalancer.
//
// The owner reference is optional: a cluster-scoped operation cannot own a
// namespaced Job, so a caller that has no owner to name passes none and cleans
// its Jobs up itself.
func BuildJob(p JobParams) *batchv1.Job {
	readOnly := true
	var owners []metav1.OwnerReference
	if p.OwnerRef.Name != "" {
		owners = []metav1.OwnerReference{p.OwnerRef}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            p.Name,
			Namespace:       p.Namespace,
			OwnerReferences: owners,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &p.BackoffLimit,
			TTLSecondsAfterFinished: &p.TTL,
			ActiveDeadlineSeconds:   &p.Deadline,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					NodeSelector:  map[string]string{"kubernetes.io/hostname": p.Hostname},
					Tolerations:   pinnedNodeTolerations(p.Tolerations),
					// NVMe connections are made here, and a reconnect leaves a pod's
					// network namespace for the host's.
					HostNetwork: true,
					Volumes: []corev1.Volume{
						{
							Name: "host-dev",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{Path: "/dev"},
							},
						},
						{
							// The subsystem presence check reads the host's NVMe sysfs
							// (/sys/class/nvme-subsystem); the container's own /sys is not.
							Name: "host-sys",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{Path: "/sys"},
							},
						},
					},
					Containers: []corev1.Container{
						{
							Name:                   p.ContainerName,
							Image:                  p.Image,
							ImagePullPolicy:        corev1.PullAlways,
							Command:                []string{"simplyblock-rebalancer", "--mode=" + p.Mode},
							Env:                    p.Env,
							SecurityContext:        PrivilegedAsRoot(),
							TerminationMessagePath: p.TerminationMessagePath,
							VolumeMounts: []corev1.VolumeMount{
								{Name: "host-dev", MountPath: "/dev"},
								{Name: "host-sys", MountPath: "/host/sys", ReadOnly: readOnly},
							},
						},
					},
				},
			},
		},
	}
}

// JobNameID renders a UUID into a DNS-label-safe fragment of a Job's name.
//
// The hyphens go and the result is capped, which is what keeps a Job name
// inside the 63 characters a label allows once a prefix and a node suffix are
// added to it. It is not reversible and does not need to be: what reads a Job
// name back is a human, and what finds a Job again is the record in status.
func JobNameID(uuid string) string {
	s := strings.ReplaceAll(uuid, "-", "")
	if len(s) > 20 {
		s = s[:20]
	}
	return s
}

// RecordVolumeMoved increments status.volumeMoveGeneration on the
// StorageCluster reporting clusterUUID, which records that one more volume has
// moved and a control-plane data realignment is owed.
//
// Both kinds of move call it, because the rebalancer's periodic loop reads the
// counter and compares it against status.realignedGeneration, and a move that
// did not count is a realignment that is never asked for.
//
// A counter rather than a flag, because both quantities matter: how many moves
// are outstanding, so a minimum can batch them, and whether a move landed after
// a realignment was already requested, so it is not silently absorbed by one
// that cannot account for it. The write retries on conflict, since two moves
// finishing at once would otherwise read the same value and one increment would
// vanish — and with batching, a lost increment delays a realignment
// indefinitely rather than by one cycle.
//
// Best effort in the caller's hands: a failure here is a realignment that is
// late rather than lost, because the next move to finish increments again.
func RecordVolumeMoved(
	ctx context.Context, c client.Client, namespace, clusterUUID string,
) (string, error) {
	if clusterUUID == "" {
		return "", nil
	}
	var name string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var clusters simplyblockv1alpha2.StorageClusterList
		if err := c.List(ctx, &clusters, client.InNamespace(namespace)); err != nil {
			return err
		}
		for i := range clusters.Items {
			cluster := &clusters.Items[i]
			if cluster.Status.UUID != clusterUUID {
				continue
			}
			name = cluster.Name
			patch := client.MergeFromWithOptions(
				cluster.DeepCopy(), client.MergeFromWithOptimisticLock{})
			cluster.Status.VolumeMoveGeneration = ptr.To(
				ptr.Int64FromOrZero(cluster.Status.VolumeMoveGeneration) + 1)
			return c.Status().Patch(ctx, cluster, patch)
		}
		return nil
	})
	return name, err
}

// pinnedNodeTolerations adds a toleration of every NoSchedule taint to the
// cluster's own. A Job built here is pinned by hostname to one node, which is a
// node chosen because it already runs the work the Job serves (the consumer of
// a volume, or a storage node), so that node's NoSchedule taints are the
// workload's own. Carrying only the storage nodes' tolerations left preconnect
// and validation Jobs Pending on a tainted client worker, and a cutover then
// proceeded on its timeout with no target path connected. NoExecute is not
// tolerated: it marks a node that is going away.
func pinnedNodeTolerations(cluster []corev1.Toleration) []corev1.Toleration {
	out := append([]corev1.Toleration(nil), cluster...)
	return append(out, corev1.Toleration{
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	})
}

// JobPlacementOf returns what the StorageCluster reporting clusterUUID says
// about running a Job against one of its nodes.
//
// A namespace with no such cluster answers the deployment's image and no
// tolerations, which is what a Job built before any cluster reported itself
// gets. That is a Job that runs on an untainted node and stays Pending on a
// tainted one, and it is the behavior every such Job had before the cluster's
// tolerations were read at all.
func JobPlacementOf(
	ctx context.Context, c client.Client, r *images.Resolver, namespace, clusterUUID string,
) (JobPlacement, error) {
	var clusters simplyblockv1alpha2.StorageClusterList
	if err := c.List(ctx, &clusters, client.InNamespace(namespace)); err != nil {
		return JobPlacement{}, fmt.Errorf("list StorageClusters: %w", err)
	}

	var cluster *simplyblockv1alpha2.StorageCluster
	var placement JobPlacement
	for i := range clusters.Items {
		cr := &clusters.Items[i]
		if cr.Status.UUID != clusterUUID {
			continue
		}
		cluster = cr
		if wl := cr.Spec.StorageNodes; wl != nil {
			placement.Tolerations = wl.Tolerations
		}
		break
	}

	image, err := RebalancerImage(ctx, r, cluster)
	if err != nil {
		return JobPlacement{}, err
	}
	placement.Image = image
	return placement, nil
}

// JobImage is JobPlacementOf's image alone, for a caller that builds no pod.
func JobImage(ctx context.Context, c client.Client, r *images.Resolver, namespace, clusterUUID string) (string, error) {
	placement, err := JobPlacementOf(ctx, c, r, namespace, clusterUUID)
	return placement.Image, err
}

// PrivilegedAsRoot is the security context of every container that runs the
// simplyblock-rebalancer image against the host's kernel: the migration path
// Jobs, the injected sidecar and the latency baseline Job. They are privileged
// (NVMe-fabrics, raw block devices) and run as root, calling nvme-cli and fio
// directly as the CSI node plugin does. The image's default uid 65532 is for
// certification only: a privileged container gains nothing from a non-root
// uid, and the sudo hop it used to need failed PAM account management inside
// a privileged container on GKE's Ubuntu nodes (containerd 2.2, 2026-10-28).
func PrivilegedAsRoot() *corev1.SecurityContext {
	privileged, root := true, int64(0)
	return &corev1.SecurityContext{Privileged: &privileged, RunAsUser: &root, RunAsGroup: &root}
}
