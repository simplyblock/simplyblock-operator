// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the prometheus-operator an OpenShift install runs on the platform's
// CRDs: what its manifest may carry, and how it is scoped once relocated.

package prerequisites

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The OpenShift manifest writes nothing the platform owns: no CRD, no
// Namespace, and no object under the platform's prometheus-operator names.
func TestTheOpenShiftPrometheusOperatorWritesNoPlatformObject(t *testing.T) {
	objs, err := PrometheusOperatorOpenShift.Objects()
	if err != nil {
		t.Fatalf("objects: %v", err)
	}
	if len(objs) == 0 {
		t.Fatal("the OpenShift manifest is empty")
	}
	for _, o := range objs {
		switch {
		case o.GetKind() == kindCRD:
			t.Errorf("the manifest carries the CRD %s, which the platform serves or does not support", o.GetName())
		case o.GetKind() == kindNamespace:
			t.Errorf("the manifest carries the Namespace %s", o.GetName())
		case o.GetName() == "prometheus-operator":
			t.Errorf("%s %s takes the name of the platform's own", o.GetKind(), o.GetName())
		}
	}
}

// Its ClusterRole reads what the operator reads cluster-wide, and writes events
// only.
func TestTheOpenShiftPrometheusOperatorClusterRoleWritesOnlyEvents(t *testing.T) {
	objs, err := PrometheusOperatorOpenShift.Objects()
	if err != nil {
		t.Fatalf("objects: %v", err)
	}
	reads := []string{"get", "list", "watch"}
	for _, o := range objs {
		if o.GetKind() != "ClusterRole" {
			continue
		}
		rules, _, _ := unstructured.NestedSlice(o.Object, "rules")
		for _, r := range rules {
			rule := r.(map[string]any)
			if slices.Contains(toStrings(rule["apiGroups"]), "events.k8s.io") {
				continue
			}
			for _, verb := range toStrings(rule["verbs"]) {
				if !slices.Contains(reads, verb) {
					t.Errorf("ClusterRole %s grants %s on %v", o.GetName(), verb, rule["resources"])
				}
			}
		}
	}
}

// Relocated, the operator watches its own namespace alone, under a controller ID
// of its own, and runs as an account bound there.
func TestTheOpenShiftPrometheusOperatorIsScopedToItsNamespace(t *testing.T) {
	const ns = "storage"
	objs, err := PrometheusOperatorOpenShift.objects(InstallOptions{Namespace: ns})
	if err != nil {
		t.Fatalf("objects: %v", err)
	}
	var deployment *unstructured.Unstructured
	for _, o := range objs {
		if o.GetKind() == kindDeployment {
			deployment = o
		}
		if o.GetNamespace() != "" && o.GetNamespace() != ns {
			t.Errorf("%s %s is in %s, want %s", o.GetKind(), o.GetName(), o.GetNamespace(), ns)
		}
		subjects, _, _ := unstructured.NestedSlice(o.Object, "subjects")
		for _, s := range subjects {
			if s.(map[string]any)["namespace"] != ns {
				t.Errorf("%s %s binds %v, want an account in %s", o.GetKind(), o.GetName(), s, ns)
			}
		}
	}
	if deployment == nil {
		t.Fatal("no Deployment")
	}
	containers, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	args := toStrings(containers[0].(map[string]any)["args"])
	for _, want := range []string{
		"--namespaces=" + ns,
		"--controller-id=" + OpenShiftPrometheusControllerID(ns),
		"--feature-gates=StatusForConfigurationResources=false",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("args %v lack %s", args, want)
		}
	}
	for _, a := range args {
		if strings.Contains(a, "=prometheus-operator") {
			t.Errorf("arg %s still names the manifest's namespace", a)
		}
	}
}

func toStrings(v any) []string {
	items := v.([]any)
	out := make([]string, 0, len(items))
	for _, s := range items {
		out = append(out, s.(string))
	}
	return out
}

// The operator runs as non-root under whatever UID the namespace assigns, so
// OpenShift's default restricted-v2 SCC admits it with no grant: a fixed UID
// needs anyuid, which allows no seccomp profile, and so ended in privileged.
func TestTheOpenShiftPrometheusOperatorTakesTheNamespaceUID(t *testing.T) {
	objs, err := PrometheusOperatorOpenShift.Objects()
	if err != nil {
		t.Fatalf("objects: %v", err)
	}
	for _, o := range objs {
		if o.GetKind() != kindDeployment {
			continue
		}
		sc, _, _ := unstructured.NestedMap(o.Object, "spec", "template", "spec", "securityContext")
		if _, pinned := sc["runAsUser"]; pinned {
			t.Errorf("the pod pins runAsUser %v, which restricted-v2 rejects", sc["runAsUser"])
		}
		if sc["runAsNonRoot"] != true {
			t.Errorf("the pod's securityContext %v does not require a non-root user", sc)
		}
	}
}
