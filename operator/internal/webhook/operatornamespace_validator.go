// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The admission rule that a ControlPlane, a SimplyblockDriver, or a
// StorageCluster is created in the operator's namespace (#204). Each of them
// deploys DaemonSets, StatefulSets, or Deployments in its own namespace, and
// the operator holds write access to those kinds only in the namespace it runs
// in, through a Role rather than its ClusterRole. An object written anywhere
// else would be admitted and then never deployed, so it is refused when it is
// written, with a message that says where it belongs.
//
// One rule over three kinds sits in a file of its own rather than in the three
// validators, because it is about the installation's RBAC and not about any of
// the kinds.

package webhook

import (
	"context"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Two entries share the handler, because the kinds differ in what a first
// install needs. The chart renders a ControlPlane and a SimplyblockDriver
// beside the Deployment that serves this webhook, so their creates arrive
// before the operator answers, and failurePolicy=Ignore keeps a first install
// from failing on them (install_admission_test.go). A StorageCluster is created
// by a person once the operator runs, and fails closed like the rest of the
// StorageCluster validation.
//
// +kubebuilder:webhook:path=/validate-storage-simplyblock-io-v1alpha2-operator-namespace,mutating=false,failurePolicy=ignore,sideEffects=None,groups=storage.simplyblock.io,resources=controlplanes;simplyblockdrivers,verbs=create,versions=v1alpha2,name=voperatornamespace.simplyblock.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-storage-simplyblock-io-v1alpha2-operator-namespace,mutating=false,failurePolicy=fail,sideEffects=None,groups=storage.simplyblock.io,resources=storageclusters,verbs=create,versions=v1alpha2,name=voperatornamespace-storagecluster.simplyblock.io,admissionReviewVersions=v1

// OperatorNamespaceValidator refuses creating a kind whose workloads the
// operator deploys outside the operator's namespace.
//
// It refuses CREATE only. An object that is already elsewhere, on a cluster
// upgraded from a release without this rule, still has to be edited and
// deleted, and the operator removes its finalizers with an update. The release
// check release-workload-owners-in-namespace refuses the upgrade that would
// leave such an object behind.
type OperatorNamespaceValidator struct {
	// OperatorNamespace is the namespace the operator runs in.
	OperatorNamespace string
}

// pinnedKinds are the kinds whose workloads the operator writes in their own
// namespace. An ObjectStore is not one of them: its gateway Deployment is
// written in the ObjectStore's namespace, wherever that is, under the one
// cluster-wide workload grant the manager keeps.
var pinnedKinds = map[string]bool{
	"ControlPlane":      true,
	"SimplyblockDriver": true,
	"StorageCluster":    true,
}

// Handle refuses a create of a pinned kind outside the operator's namespace.
func (v *OperatorNamespaceValidator) Handle(_ context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create || !pinnedKinds[req.Kind.Kind] {
		return admission.Allowed("")
	}
	// An empty OperatorNamespace is a validator built without one, which
	// refuses nothing rather than everything.
	if v.OperatorNamespace == "" || req.Namespace == v.OperatorNamespace {
		return admission.Allowed("")
	}
	return admission.Denied(fmt.Sprintf(
		"a %s is created in the simplyblock operator's namespace %q, not in %q: "+
			"the operator writes the workloads a %s deploys only in its own namespace, "+
			"so one created in %q would never be deployed",
		req.Kind.Kind, v.OperatorNamespace, req.Namespace, req.Kind.Kind, req.Namespace))
}
