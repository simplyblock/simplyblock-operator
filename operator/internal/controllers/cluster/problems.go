package cluster

import (
	"context"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/problems"
)

// setFloorProblem keeps the BelowFloor condition in step with the floors the
// control plane reports the cluster below (design-control-plane-event-bridge
// §6.3). A reading that does not report them, from a control plane that
// predates the field, says nothing about the floors and leaves the condition
// as it is: reading it as "every floor met" would resolve a problem that is
// still there.
func setFloorProblem(
	status *simplyblockv1alpha2.StorageClusterStatus, generation int64,
	reading subscriptions.ClusterDTO, now metav1.Time,
) problems.Change {
	if reading.FloorViolations == nil {
		return problems.Change{}
	}
	violations := *reading.FloorViolations
	p := problems.Problem{Type: problems.BelowFloor, Open: len(violations) > 0}
	if p.Open {
		p.Reason = "ResourceFloor"
		p.Message = "the online resources are below a resource floor, so the cluster is degraded: " +
			strings.Join(violations, "; ")
	} else {
		p.Message = "every resource floor is met again"
	}
	return problems.Set(&status.Conditions, generation, p, now)
}

// problemSources are the objects whose open problems the cluster rolls up: the
// cluster itself, whose conditions are the ones this pass writes, and its
// StorageNodes. A node list that cannot be read leaves the nodes out of this
// pass rather than failing the status sync.
func (r *StorageClusterReconciler) problemSources(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster,
) []problems.Source {
	var nodes simplyblockv1alpha2.StorageNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(cluster.Namespace)); err != nil {
		logf.FromContext(ctx).V(1).Info("the cluster's nodes could not be listed for its open problems",
			"cluster", cluster.Name, "err", err.Error())
		return nil
	}
	sources := make([]problems.Source, 0, len(nodes.Items))
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Spec.ClusterRef != cluster.Name {
			continue
		}
		sources = append(sources, problems.Source{Kind: "StorageNode", Name: node.Name, Conditions: node.Status.Conditions})
	}
	return sources
}

// rollUpProblems sets the cluster's open problems from its own conditions, as
// this write leaves them, and those of its nodes.
func rollUpProblems(
	status *simplyblockv1alpha2.StorageClusterStatus, clusterName string, nodes []problems.Source,
) []simplyblockv1alpha2.OpenProblem {
	sources := append([]problems.Source{{Kind: "StorageCluster", Name: clusterName, Conditions: status.Conditions}}, nodes...)
	rolled := problems.RollUp(sources)
	status.OpenProblems = &rolled
	return problems.Open(sources)
}

// observeProblems publishes the cluster's open problems as gauge series,
// replacing the previous pass's, so a resolved problem's series is gone.
func observeProblems(cluster *simplyblockv1alpha2.StorageCluster, open []simplyblockv1alpha2.OpenProblem) {
	problemOpen.DeletePartialMatch(map[string]string{"namespace": cluster.Namespace, "cluster": cluster.Name})
	for _, p := range open {
		problemOpen.WithLabelValues(cluster.Namespace, cluster.Name, p.Kind, p.Name, p.Type, p.Severity).Set(1)
	}
}
