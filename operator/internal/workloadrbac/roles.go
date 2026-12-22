// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The names of the ClusterRoles the install ships for the workloads the
// operator deploys (config/rbac/workload_role.yaml). The operator binds these
// roles and never writes them, so it holds no escalate and binds by name only
// (#183). They live in one package because the controllers that bind them and
// the manifest checks in config/rbac must agree on the list.

package workloadrbac

import (
	"context"
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// rbac-justified: bind is checked against the name of the role a binding
// references, so naming the roles caps what the operator can hand out at them
// and at what it holds. Escalate is not granted: a holder that may rewrite a
// role it may bind holds every permission.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=simplyblock-operator-csi-node;simplyblock-operator-csi-controller;simplyblock-operator-csi-provisioner;simplyblock-operator-csi-attacher;simplyblock-operator-csi-resizer;simplyblock-operator-csi-health-monitor;simplyblock-operator-csi-leader-election;simplyblock-operator-csi-addons;simplyblock-operator-csi-snapshot-metadata;simplyblock-operator-control-plane;simplyblock-operator-control-plane-pod-teardown;simplyblock-operator-service-reader;simplyblock-operator-prometheus-metrics-reader;simplyblock-operator-prometheus;simplyblock-operator-fdb-manager;simplyblock-operator-fdb-manager-nodes;simplyblock-operator-fdb-cluster-pods;simplyblock-operator-storage-node;simplyblock-operator-objectstore-gateway;simplyblock-operator-node-probe;"system:auth-delegator";"system:openshift:scc:hostnetwork-v2"
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;clusterroles,verbs=get;list;watch

// rbac-justified: the controllers apply the bindings of what they deploy, and
// delete one to repoint it. A binding grants only a role named in bind above.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings;clusterrolebindings,verbs=get;list;watch;create;update;patch;delete

// rbac-justified: deleting, by name, the roles earlier operators wrote; delete
// cannot grant anything. The CSI names are the chart's driver's, simplyblock.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=delete,resourceNames=simplyblock-role;simplyblock-service-reader;simplyblock-prometheus-metrics-reader;simplyblock-fdb-manager-role;simplyblock-fdb-manager-clusterrole;simplyblock-storage-node-role;simplyblock-csi-node-role;simplyblock-csi-controller-role;simplyblock-csi-provisioner-role;simplyblock-csi-attacher-role;simplyblock-csi-resizer-role;simplyblock-csi-health-monitor-role;simplyblock-csi-snapshot-metadata-role
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=delete,resourceNames=simplyblock-pod-teardown;simplyblock-fdb-cluster-pods;simplyblock-prometheus;simplyblock-csi-csi-addons-role;simplyblock-csi-leader-election-role

// Prefix is the Kustomize namePrefix, which the chart sync applies as well.
const Prefix = "simplyblock-operator-"

const prefix = Prefix

// The CSI driver's roles. Every driver binds the same ones.
const (
	CSINode                   = prefix + "csi-node"
	CSIController             = prefix + "csi-controller"
	CSIProvisioner            = prefix + "csi-provisioner"
	CSIAttacher               = prefix + "csi-attacher"
	CSIResizer                = prefix + "csi-resizer"
	CSIHealthMonitor          = prefix + "csi-health-monitor"
	CSILeaderElection         = prefix + "csi-leader-election"
	CSIAddons                 = prefix + "csi-addons"
	CSISnapshotMetadata       = prefix + "csi-snapshot-metadata"
	CSISnapshotMetadataClient = prefix + "csi-snapshot-metadata-client"
)

// The control plane's roles, its Prometheus's, and the FoundationDB operator's.
const (
	ControlPlane            = prefix + "control-plane"
	ControlPlanePodTeardown = prefix + "control-plane-pod-teardown"
	ServiceReader           = prefix + "service-reader"
	PrometheusMetricsReader = prefix + "prometheus-metrics-reader"
	Prometheus              = prefix + "prometheus"
	FDBManager              = prefix + "fdb-manager"
	FDBManagerNodes         = prefix + "fdb-manager-nodes"
	FDBClusterPods          = prefix + "fdb-cluster-pods"
)

// The storage node agent's, the ObjectStore gateway's, and the node probe's.
const (
	StorageNode        = prefix + "storage-node"
	ObjectStoreGateway = prefix + "objectstore-gateway"
	NodeProbe          = prefix + "node-probe"
)

// Roles Kubernetes or OpenShift ship that the operator binds.
const (
	AuthDelegator  = "system:auth-delegator"
	HostNetworkSCC = "system:openshift:scc:hostnetwork-v2"
)

// bound is every shipped role the operator binds.
func bound() []string {
	return []string{
		CSINode, CSIController, CSIProvisioner, CSIAttacher, CSIResizer,
		CSIHealthMonitor, CSILeaderElection, CSIAddons, CSISnapshotMetadata,
		ControlPlane, ControlPlanePodTeardown, ServiceReader, PrometheusMetricsReader,
		Prometheus, FDBManager, FDBManagerNodes, FDBClusterPods,
		StorageNode, ObjectStoreGateway, NodeProbe,
	}
}

// Shipped is every ClusterRole in workload_role.yaml. The snapshot-metadata
// client role is there for a backup tool's installation to bind, not the
// operator.
func Shipped() []string {
	return append(bound(), CSISnapshotMetadataClient)
}

// Bindable is every role the operator may bind.
func Bindable() []string {
	return append(bound(), AuthDelegator, HostNetworkSCC)
}

// LegacyDriverName is the driver whose earlier roles the operator may delete:
// the one the chart creates. A driver named otherwise keeps its earlier roles,
// unbound.
const LegacyDriverName = "simplyblock"

// LegacyClusterRoles are the ClusterRoles earlier operators wrote and this one
// deletes, keyed by the role that replaces each. The snapshot-metadata client
// role is not among them: a backup tool's binding may name it.
var LegacyClusterRoles = map[string]string{
	ControlPlane:            "simplyblock-role",
	ServiceReader:           "simplyblock-service-reader",
	PrometheusMetricsReader: "simplyblock-prometheus-metrics-reader",
	FDBManager:              "simplyblock-fdb-manager-role",
	FDBManagerNodes:         "simplyblock-fdb-manager-clusterrole",
	StorageNode:             "simplyblock-storage-node-role",
}

// LegacyRoles are the namespaced Roles earlier operators wrote, keyed the
// same way. The CSI driver's are derived from its name in its own package.
var LegacyRoles = map[string]string{
	ControlPlanePodTeardown: "simplyblock-pod-teardown",
	FDBClusterPods:          "simplyblock-fdb-cluster-pods",
	Prometheus:              "simplyblock-prometheus",
}

// ReadDeleter is the part of a client DeleteStaleBinding uses.
type ReadDeleter interface {
	client.Reader
	Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error
}

// DeleteStaleBinding deletes the live binding of obj's name when it references
// another role than obj does. A binding's roleRef cannot change, so a binding
// an earlier operator pointed at its own role is replaced: the caller's apply
// creates it anew. Any other object is left alone.
func DeleteStaleBinding(ctx context.Context, c ReadDeleter, obj client.Object) error {
	var live client.Object
	switch obj.(type) {
	case *rbacv1.RoleBinding:
		live = &rbacv1.RoleBinding{}
	case *rbacv1.ClusterRoleBinding:
		live = &rbacv1.ClusterRoleBinding{}
	default:
		return nil
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
		return client.IgnoreNotFound(err)
	}
	want := roleRef(obj)
	if roleRef(live) == want {
		return nil
	}
	if err := c.Delete(ctx, live); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %T %s to point it at %s: %w", obj, obj.GetName(), want.Name, err)
	}
	return nil
}

func roleRef(binding client.Object) rbacv1.RoleRef {
	switch b := binding.(type) {
	case *rbacv1.RoleBinding:
		return b.RoleRef
	case *rbacv1.ClusterRoleBinding:
		return b.RoleRef
	}
	return rbacv1.RoleRef{}
}
