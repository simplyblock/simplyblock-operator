package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/simplyblock/atlas/kube"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// migrateTargetRebootBudget is how long a target the migration has put into
// the storage plane may stay not Ready. On OpenShift the label moves the worker
// into the storage nodes' machine-config pool, which reboots it.
const migrateTargetRebootBudget = 45 * time.Minute

// The annotations the OpenShift machine-config daemon keeps on a Node: the
// rendered configuration the node runs, the one it is meant to run, and
// whether it has finished getting there.
const (
	machineConfigCurrent = "machineconfiguration.openshift.io/currentConfig"
	machineConfigDesired = "machineconfiguration.openshift.io/desiredConfig"
	machineConfigState   = "machineconfiguration.openshift.io/state"
	machineConfigDone    = "Done"
)

// hostnameLabel is the first DNS label of a worker's name.
func hostnameLabel(name string) string {
	label, _, _ := strings.Cut(name, ".")
	return label
}

// workerSharingAHostname names a worker of workers, other than target, whose
// name has target's first DNS label, or is empty when there is none.
//
// Where a relocated node landed is read from the host name the control plane
// reports when its management address is not one Kubernetes lists (onWorker),
// and that name is the first label of the worker's. A target sharing it with a
// worker of the cluster cannot be told from that worker.
func workerSharingAHostname(target string, workers []string) string {
	label := hostnameLabel(target)
	var others []string
	for _, worker := range workers {
		if worker != "" && worker != target && strings.EqualFold(hostnameLabel(worker), label) {
			others = append(others, worker)
		}
	}
	if len(others) == 0 {
		return ""
	}
	slices.Sort(others)
	return others[0]
}

// migrateTargetCheck is what Preparing decides about the target before it
// touches it: empty when the migration may go on, otherwise why it stops
// (fatal) or waits.
type migrateTargetCheck struct {
	fatal string
	wait  string
}

// checkMigrateTarget decides whether the target can take the node. workers are
// the workers of the cluster, the one the node leaves included.
//
// A target that is not Ready is waited on only when it is one this migration
// has put into the storage plane, which on OpenShift reboots it, and for no
// longer than migrateTargetRebootBudget. A worker that already hosts a node of
// the cluster carries the label as well and is not being prepared: it is down.
func checkMigrateTarget(
	ops *simplyblockv1alpha1.StorageNodeOps,
	sns *simplyblockv1alpha1.StorageNodeSet,
	target *corev1.Node,
	workers []string,
	now time.Time,
) migrateTargetCheck {
	if other := workerSharingAHostname(target.Name, workers); other != "" {
		return migrateTargetCheck{fatal: fmt.Sprintf("target worker %s and worker %s of this cluster "+
			"share the first label of their names, which is the name the control plane knows a host "+
			"by: give the Kubernetes nodes names that differ before the first dot", target.Name, other)}
	}
	if isNodeReady(target) {
		return migrateTargetCheck{}
	}
	if slices.Contains(sns.Spec.WorkerNodes, target.Name) {
		return migrateTargetCheck{fatal: fmt.Sprintf(
			"target worker node %q is not Ready, and it already hosts a node of this cluster", target.Name)}
	}
	if target.Labels[kube.LabelStorageNodeSet] != sns.Name {
		return migrateTargetCheck{fatal: fmt.Sprintf("target worker node %q is not Ready", target.Name)}
	}
	if ops.Status.StartedAt != nil && now.Sub(ops.Status.StartedAt.Time) > migrateTargetRebootBudget {
		return migrateTargetCheck{fatal: fmt.Sprintf("target worker node %q has not been Ready for %s "+
			"since it was put into the storage plane", target.Name, migrateTargetRebootBudget)}
	}
	return migrateTargetCheck{wait: fmt.Sprintf(
		"waiting for target worker %s to be Ready again after it joined the storage plane", target.Name)}
}

// targetConfigured reports whether the target worker runs the machine
// configuration the cluster's other storage workers run, and has finished
// taking it.
//
// A worker with no such annotations is not on OpenShift, and there is nothing
// to wait for. Settled is not enough by itself: in the seconds after the
// label, the target is still settled on the configuration it had, which is why
// it is compared with the workers that already host a node of the cluster.
// With none of those to compare with, a settled target is taken at its word.
//
// The agent pod is Ready and in DNS well before that reboot, and a restart sent
// then finds no isolated cores, fails, and leaves the control plane to bring the
// node back on the host it was on (GCP, 2026-12-15).
func (r *StorageNodeOpsReconciler) targetConfigured(
	ctx context.Context, sns *simplyblockv1alpha1.StorageNodeSet, target *corev1.Node,
) (bool, error) {
	current := target.Annotations[machineConfigCurrent]
	desired := target.Annotations[machineConfigDesired]
	if current == "" && desired == "" {
		return true, nil
	}
	if current != desired || target.Annotations[machineConfigState] != machineConfigDone {
		return false, nil
	}
	compared := false
	for _, name := range sns.Spec.WorkerNodes {
		if name == target.Name {
			continue
		}
		var worker corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &worker); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, fmt.Errorf("read worker %s: %w", name, err)
		}
		config := worker.Annotations[machineConfigCurrent]
		if config == "" {
			continue
		}
		if config == current {
			return true, nil
		}
		compared = true
	}
	return !compared, nil
}

// nodePlacement is where the control plane has a node: its status, management
// address and host name.
type nodePlacement struct {
	Status       string `json:"status"`
	ManagementIP string `json:"mgmt_ip"`
	Hostname     string `json:"hostname"`
}

func getNodePlacement(
	ctx context.Context, apiClient *webapi.Client, clusterUUID, nodeUUID string,
) (nodePlacement, error) {
	endpoint := fmt.Sprintf("/api/v2/clusters/%s/storage-nodes/%s", clusterUUID, nodeUUID)
	body, status, err := apiClient.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nodePlacement{}, fmt.Errorf("read node %s: %w", nodeUUID, err)
	}
	if status >= 300 {
		return nodePlacement{}, fmt.Errorf("read node %s: status %d", nodeUUID, status)
	}
	var placement nodePlacement
	if err := json.Unmarshal(body, &placement); err != nil {
		return nodePlacement{}, fmt.Errorf("read node %s: %w", nodeUUID, err)
	}
	return placement, nil
}

// onWorker reports whether the control plane's reading of a node places it on
// the given worker.
//
// The control plane records the worker's address as the node's management
// address and the worker's host name as its hostname (sometimes with the
// node's port after an underscore). Either one naming the worker is taken,
// because a storage plane on a network of its own reports an address
// Kubernetes does not list, and a worker whose Kubernetes name is fully
// qualified reports the short one. Preparing refuses a target whose first
// label another worker of the cluster shares, so the name cannot match the
// wrong one.
func onWorker(placement nodePlacement, worker *corev1.Node) bool {
	if placement.ManagementIP != "" {
		for _, address := range worker.Status.Addresses {
			if address.Address == placement.ManagementIP {
				return true
			}
		}
	}
	host := placement.Hostname
	if cut := strings.LastIndex(host, "_"); cut > 0 {
		host = host[:cut]
	}
	if host == "" {
		return false
	}
	for _, name := range []string{worker.Name, worker.Labels[corev1.LabelHostname]} {
		if name != "" && strings.EqualFold(hostnameLabel(name), hostnameLabel(host)) {
			return true
		}
	}
	return false
}
