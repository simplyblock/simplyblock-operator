// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The RBAC the two plugins need: a ServiceAccount each, and bindings to the
// ClusterRoles the install ships for them (config/rbac/workload_role.yaml): one
// per sidecar that watches cluster-scoped kinds, bound cluster-wide, and the
// controller replicas' Leases and the csi-addons sidecar's, bound in this
// namespace. The operator writes no role (#183); the roles earlier versions
// wrote are deleted here once nothing binds them.
//
// Specified by operator/docs/designs/crd-redesign/design-simplyblockdriver.md
// §4.1 and §4.3, and operator/docs/designs/design-csi-addons-replication.md §4.1.

package driver

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/workloadrbac"
)

// componentRoles is the shipped role each cluster-wide binding names, keyed by
// the component in the binding's name.
var componentRoles = map[string]string{
	nodeComponent:       workloadrbac.CSINode,
	controllerComponent: workloadrbac.CSIController,
	"provisioner":       workloadrbac.CSIProvisioner,
	"attacher":          workloadrbac.CSIAttacher,
	"resizer":           workloadrbac.CSIResizer,
	"health-monitor":    workloadrbac.CSIHealthMonitor,
}

// clusterRoleRef names a shipped ClusterRole.
// clusterRoleKind is the roleRef kind of every role the driver binds.
const clusterRoleKind = "ClusterRole"

func clusterRoleRef(name string) rbacv1.RoleRef {
	return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: clusterRoleKind, Name: name}
}

// controllerSubject is the controller plugin's account, which its sidecars share.
func controllerSubject(d *simplyblockv1alpha2.SimplyblockDriver) []rbacv1.Subject {
	return []rbacv1.Subject{{
		Kind:      rbacv1.ServiceAccountKind,
		Name:      names(d).controllerServiceAccount,
		Namespace: d.Namespace,
	}}
}

// csiAddonsRoleBinding grants the csi-addons sidecar its CSIAddonsNode and
// Lease in this namespace only.
func csiAddonsRoleBinding(d *simplyblockv1alpha2.SimplyblockDriver) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: names(d).roleBinding(csiAddonsComponent), Namespace: d.Namespace},
		Subjects:   controllerSubject(d),
		RoleRef:    clusterRoleRef(workloadrbac.CSIAddons),
	}
}

// leaderElectionRoleBinding grants the controller replicas their Leases in
// this namespace only (#1136).
func leaderElectionRoleBinding(d *simplyblockv1alpha2.SimplyblockDriver) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: names(d).roleBinding(leaderElectionComponent), Namespace: d.Namespace},
		Subjects:   controllerSubject(d),
		RoleRef:    clusterRoleRef(workloadrbac.CSILeaderElection),
	}
}

// csiAddonsAuthDelegatorBinding grants the controller plugin's account
// tokenreviews.authentication.k8s.io:create through the built-in
// system:auth-delegator. The csi-addons sidecar's gRPC server reviews the
// bearer token of every call from the controller-manager; without it every
// connection fails with "failed to review token."
func csiAddonsAuthDelegatorBinding(d *simplyblockv1alpha2.SimplyblockDriver) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: names(d).clusterRoleBinding("csi-addons-auth-delegator")},
		Subjects:   controllerSubject(d),
		RoleRef:    clusterRoleRef(workloadrbac.AuthDelegator),
	}
}

// serviceAccountFor names the account each role is bound to. The node plugin has
// its own, and the controller plugin's sidecars share one.
func serviceAccountFor(n objectNames, component string) string {
	if component == nodeComponent {
		return n.nodeServiceAccount
	}
	return n.controllerServiceAccount
}

func serviceAccounts(d *simplyblockv1alpha2.SimplyblockDriver) []*corev1.ServiceAccount {
	n := names(d)
	out := make([]*corev1.ServiceAccount, 0, 2)
	for _, name := range []string{n.nodeServiceAccount, n.controllerServiceAccount} {
		out = append(out, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: d.Namespace},
		})
	}
	return out
}

func clusterRoleBindings(d *simplyblockv1alpha2.SimplyblockDriver) []*rbacv1.ClusterRoleBinding {
	n := names(d)
	out := make([]*rbacv1.ClusterRoleBinding, 0, len(clusterRoleComponents))
	for _, component := range clusterRoleComponents {
		out = append(out, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: n.clusterRoleBinding(component)},
			Subjects: []rbacv1.Subject{{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      serviceAccountFor(n, component),
				Namespace: d.Namespace,
			}},
			RoleRef: clusterRoleRef(componentRoles[component]),
		})
	}
	return out
}

// legacyClusterRoles are the ClusterRoles earlier operators wrote for d, which
// the operator may delete only for the chart's driver (workloadrbac.LegacyDriverName).
// The snapshot-metadata client role stays: a backup tool's binding may name it.
func legacyClusterRoles(d *simplyblockv1alpha2.SimplyblockDriver) []client.Object {
	if d.Name != workloadrbac.LegacyDriverName {
		return nil
	}
	n := names(d)
	out := make([]client.Object, 0, len(clusterRoleComponents)+1)
	for _, component := range append(slices.Clone(clusterRoleComponents), snapshotMetadataComponent) {
		out = append(out, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: n.clusterRole(component)}})
	}
	return out
}

// legacyRoleNames are the Roles earlier operators wrote in d's namespace, under
// the same restriction.
func legacyRoleNames(d *simplyblockv1alpha2.SimplyblockDriver) []string {
	if d.Name != workloadrbac.LegacyDriverName {
		return nil
	}
	n := names(d)
	return []string{n.csiAddonsRole, n.leaderElectionRole}
}
