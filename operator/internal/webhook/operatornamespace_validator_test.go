// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the rule that the kinds whose workloads the operator deploys are
// created in the operator's namespace, the only one where it may write
// DaemonSets, StatefulSets, and the control plane's Deployments (#204).

package webhook

import (
	"context"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func pinRequest(kind, namespace string, op admissionv1.Operation) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: op,
		Kind:      metav1.GroupVersionKind{Group: "storage.simplyblock.io", Version: "v1alpha2", Kind: kind},
		Namespace: namespace,
		Name:      "simplyblock",
	}}
}

func TestOperatorNamespaceValidator(t *testing.T) {
	validator := &OperatorNamespaceValidator{OperatorNamespace: "simplyblock"}

	for _, kind := range []string{"ControlPlane", "SimplyblockDriver", "StorageCluster"} {
		t.Run(kind, func(t *testing.T) {
			if response := validator.Handle(context.Background(),
				pinRequest(kind, "simplyblock", admissionv1.Create)); !response.Allowed {
				t.Errorf("a %s created in the operator's namespace was denied: %s", kind, response.Result.Message)
			}

			response := validator.Handle(context.Background(), pinRequest(kind, "tenant-a", admissionv1.Create))
			if response.Allowed {
				t.Fatalf("a %s created in namespace tenant-a was admitted, where the operator cannot write its workloads", kind)
			}
			// The message is what the person who wrote the object reads, so it
			// says what was refused, where it has to go instead, and why.
			for _, want := range []string{kind, `"tenant-a"`, `"simplyblock"`, "operator"} {
				if !strings.Contains(response.Result.Message, want) {
					t.Errorf("the denial does not name %s: %s", want, response.Result.Message)
				}
			}

			// An object that is already there is not refused on update or
			// delete: the operator removes its finalizer with an update, and an
			// upgraded install must be able to clean up what predates the rule.
			for _, op := range []admissionv1.Operation{admissionv1.Update, admissionv1.Delete} {
				if response := validator.Handle(context.Background(), pinRequest(kind, "tenant-a", op)); !response.Allowed {
					t.Errorf("%s of a %s in namespace tenant-a was denied: %s", op, kind, response.Result.Message)
				}
			}
		})
	}

	t.Run("a kind the rule does not cover", func(t *testing.T) {
		// An ObjectStore deploys its gateway in its own namespace, so it is
		// admitted anywhere.
		if response := validator.Handle(context.Background(),
			pinRequest("ObjectStore", "tenant-a", admissionv1.Create)); !response.Allowed {
			t.Errorf("an ObjectStore in namespace tenant-a was denied: %s", response.Result.Message)
		}
	})
}
