// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that every container running the control plane's image learns its own
// namespace. They walk every workload the controller builds rather than naming
// them, so a workload added later is covered without a new case.

package controlplane

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// podSpecs is the pod template of every workload kind among objects.
func podSpecs(objects []client.Object) map[string]corev1.PodSpec {
	out := map[string]corev1.PodSpec{}
	for _, obj := range objects {
		switch o := obj.(type) {
		case *appsv1.Deployment:
			out["Deployment/"+o.Name] = o.Spec.Template.Spec
		case *appsv1.StatefulSet:
			out["StatefulSet/"+o.Name] = o.Spec.Template.Spec
		case *appsv1.DaemonSet:
			out["DaemonSet/"+o.Name] = o.Spec.Template.Spec
		case *batchv1.Job:
			out["Job/"+o.Name] = o.Spec.Template.Spec
		}
	}
	return out
}

// Regression: 2026-12-09-tasks-runner-k8s-namespace. The tasks and monitoring
// pools ran without K8S_NAMESPACE, so the control plane's code fell back to the
// namespace named simplyblock. In any other namespace, the direct teardown of an
// aborted add's SPDK pod and Service was refused with a 403, and the pod leaked
// with the host's hugepages whenever the node agent was unreachable too.
func TestEveryControlPlaneContainerKnowsItsNamespace(t *testing.T) {
	cp := monitoredControlPlane()
	cp.Namespace = "elsewhere"
	image := localImage(cp)

	objects := append(managementAPIObjects(cp), foundationDBObjects(cp, fdbSpread{})...)
	objects = append(objects, prometheusObjects(cp)...)
	objects = append(objects, indexJob(cp))

	checked := 0
	for workload, spec := range podSpecs(objects) {
		for _, c := range append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...) {
			if c.Image != image {
				continue
			}
			checked++
			if !hasOwnNamespace(c.Env) {
				t.Errorf("%s container %s has no K8S_NAMESPACE from metadata.namespace, "+
					"so it addresses the namespace \"simplyblock\" instead of %q", workload, c.Name, cp.Namespace)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no container runs the control plane's image")
	}
}

func hasOwnNamespace(env []corev1.EnvVar) bool {
	for _, e := range env {
		if e.Name == "K8S_NAMESPACE" && e.ValueFrom != nil && e.ValueFrom.FieldRef != nil &&
			e.ValueFrom.FieldRef.FieldPath == "metadata.namespace" {
			return true
		}
	}
	return false
}
