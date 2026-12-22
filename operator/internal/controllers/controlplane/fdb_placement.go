// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether the database's log and storage processes may share a worker with
// another of their class.
//
// The fault domain is the worker (spec.faultDomain.key is the hostname), so two
// log or two storage processes on one worker are one FoundationDB zone: losing
// the worker loses both, and double redundancy does not survive that. A
// preferred anti-affinity let it happen whenever the scheduler had no other
// choice, which is every drain on a cluster whose volumes keep a pod in its
// zone (EBS, 2026-11-18: three drains stacked a class on one worker, the third
// took every remaining log and storage process down at once, and the database
// was unavailable for two minutes). A pod left Pending is one process missing,
// which the redundancy mode is there for.
//
// The rule is required where it can be met and preferred where it cannot. A
// storage class needs a worker per process. A log class needs one more: the
// FoundationDB operator's default podUpdateStrategy (ReplaceTransactionSystem)
// replaces a log pod whose template changed by creating the new process group
// before removing the old, so with no spare worker every new log pod is Pending
// beside the old ones, and the old ones go one at a time, each after five
// minutes of missing processes and with the redundancy one log short. Storage
// pods are recreated in place. The choice is written into the pod template, and the
// FoundationDB operator replaces pods whose template changed, so it is made to
// change as rarely as possible: a class that is required stays required, and
// workers that are cordoned or NotReady still count, so no drain or node
// update flips it.

package controlplane

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// The labels the FoundationDB operator puts on the database's pods, as the
// cluster's spec.labels tells it to.
const (
	fdbClusterNameLabel  = utils.LabelFDBClusterName
	fdbProcessClassLabel = "foundationdb.org/fdb-process-class"
)

// fdbSpread is, per class, whether no two of its pods may share a worker. The
// zero value is the preferred rule on both.
type fdbSpread struct {
	log     bool
	storage bool
}

// required reports the choice for a class.
func (s fdbSpread) required(class string) bool {
	switch class {
	case "log":
		return s.log
	case "storage":
		return s.storage
	default:
		return false
	}
}

// transientTaintPrefix marks the taints Kubernetes sets for a Node's condition
// (cordoned, NotReady, unreachable, under pressure). They pass, and a worker
// carrying one is still where the database will run again.
const transientTaintPrefix = "node.kubernetes.io/"

// decideFDBSpread chooses the rule for each class from the cluster as it is,
// for a database of the given coordinator count. The count is the one the
// cluster is written with, not the spec's: while a change of count is held
// (scaling.go) the two differ, and sizing the rule by the spec would rewrite
// the pod templates, and have the FoundationDB operator replace every log pod,
// for a change that was not handed over.
func decideFDBSpread(
	ctx context.Context, c client.Reader, cp *simplyblockv1alpha2.ControlPlane, processes int64,
) (fdbSpread, error) {
	live, err := liveFDBSpread(ctx, c, cp.Namespace)
	if err != nil {
		return fdbSpread{}, err
	}
	eligible, err := eligibleFDBWorkers(ctx, c, cp)
	if err != nil {
		return fdbSpread{}, err
	}
	stacked, err := stackedFDBClasses(ctx, c, cp.Namespace)
	if err != nil {
		return fdbSpread{}, err
	}

	needed := map[string]int64{"log": processes + 1, "storage": processes}
	choose := func(class string) bool {
		if live.required(class) {
			return true
		}
		return int64(eligible) >= needed[class] && !stacked[class]
	}
	return fdbSpread{log: choose("log"), storage: choose("storage")}, nil
}

// liveFDBSpread is the rule the applied cluster carries. A cluster not created
// yet carries none.
func liveFDBSpread(ctx context.Context, c client.Reader, namespace string) (fdbSpread, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(fdbClusterGVK)
	key := client.ObjectKey{Namespace: namespace, Name: ComponentFDBCluster}
	if err := c.Get(ctx, key, obj); err != nil {
		if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return fdbSpread{}, nil
		}
		return fdbSpread{}, fmt.Errorf("read FoundationDBCluster %s: %w", ComponentFDBCluster, err)
	}
	isRequired := func(class string) bool {
		_, found, _ := unstructured.NestedSlice(obj.Object, "spec", "processes", class,
			"podTemplate", "spec", "affinity", "podAntiAffinity",
			"requiredDuringSchedulingIgnoredDuringExecution")
		return found
	}
	return fdbSpread{log: isRequired("log"), storage: isRequired("storage")}, nil
}

// eligibleFDBWorkers counts the Nodes the database may be placed on: those its
// node selector matches whose taints it tolerates, a condition taint aside.
func eligibleFDBWorkers(
	ctx context.Context, c client.Reader, cp *simplyblockv1alpha2.ControlPlane,
) (int, error) {
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes, client.MatchingLabels(foundationDBNodeSelector(cp))); err != nil {
		return 0, fmt.Errorf("list the nodes the database may run on: %w", err)
	}
	tolerations := foundationDBTolerations(cp)
	count := 0
	for i := range nodes.Items {
		if toleratesNode(nodes.Items[i].Spec.Taints, tolerations) {
			count++
		}
	}
	return count, nil
}

// toleratesNode reports whether every taint that keeps a pod off the Node is
// tolerated.
func toleratesNode(taints []corev1.Taint, tolerations []corev1.Toleration) bool {
	for i := range taints {
		taint := &taints[i]
		if taint.Effect == corev1.TaintEffectPreferNoSchedule ||
			strings.HasPrefix(taint.Key, transientTaintPrefix) {
			continue
		}
		tolerated := false
		for j := range tolerations {
			// Lt and Gt are behind a scheduler feature gate; a toleration
			// that needs them is not counted on, which can only keep the rule
			// preferred.
			if tolerations[j].ToleratesTaint(klog.Background(), taint, false) {
				tolerated = true
				break
			}
		}
		if !tolerated {
			return false
		}
	}
	return true
}

// stackedFDBClasses are the classes two of whose placed pods share a worker.
// The FoundationDB operator recreates a storage pod in place when its template
// changes, and its volume binds it to the worker, so a required rule there
// would leave it Pending: such a class keeps the preferred rule.
func stackedFDBClasses(ctx context.Context, c client.Reader, namespace string) (map[string]bool, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace),
		client.MatchingLabels{fdbClusterNameLabel: ComponentFDBCluster}); err != nil {
		return nil, fmt.Errorf("list the database's pods: %w", err)
	}
	seen := map[string]map[string]bool{}
	stacked := map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		class, node := pod.Labels[fdbProcessClassLabel], pod.Spec.NodeName
		if class == "" || node == "" {
			continue
		}
		if seen[class] == nil {
			seen[class] = map[string]bool{}
		}
		if seen[class][node] {
			stacked[class] = true
		}
		seen[class][node] = true
	}
	return stacked, nil
}

// fdbAntiAffinity is a class template's pod anti-affinity. The preferred rule
// is the one clusters carried before the choice existed, unchanged, so a
// cluster that keeps it sees no template change.
func fdbAntiAffinity(class string, required bool) map[string]any {
	if !required {
		return map[string]any{
			"preferredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
				"weight": int64(100),
				"podAffinityTerm": map[string]any{
					"labelSelector": map[string]any{
						"matchLabels": map[string]any{fdbProcessClassLabel: class},
					},
					"topologyKey": "kubernetes.io/hostname",
				},
			}},
		}
	}
	return map[string]any{
		"requiredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
			"labelSelector": map[string]any{
				"matchLabels": map[string]any{
					fdbClusterNameLabel:  ComponentFDBCluster,
					fdbProcessClassLabel: class,
				},
			},
			"topologyKey": "kubernetes.io/hostname",
		}},
	}
}
