// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// What a 16-node activation was measured at, and the least a container it runs
// in may be limited to: below these the activation is killed or throttled.
var (
	activationMemoryFloor = resource.MustParse("4Gi")
	activationCPUFloor    = resource.MustParse("2")
)

func assertRoomForAnActivation(t *testing.T, c corev1.Container) {
	t.Helper()
	if got := c.Resources.Limits[corev1.ResourceMemory]; got.Cmp(activationMemoryFloor) < 0 {
		t.Errorf("%s: memory limit %s, want at least %s", c.Name, got.String(), activationMemoryFloor.String())
	}
	if got := c.Resources.Limits[corev1.ResourceCPU]; got.Cmp(activationCPUFloor) < 0 {
		t.Errorf("%s: CPU limit %s, want at least %s", c.Name, got.String(), activationCPUFloor.String())
	}
}

// U-662
func TestTheManagementAPIHasRoomForAnActivation(t *testing.T) {
	c := webAPIDeployment(aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})).Spec.Template.Spec.Containers[0]
	assertRoomForAnActivation(t, c)
	if got, want := c.Resources.Requests[corev1.ResourceMemory], resource.MustParse("512Mi"); got.Cmp(want) != 0 {
		t.Errorf("memory request %s, want %s: the room is a limit, not a reservation", got.String(), want.String())
	}
}

// U-663
func TestResourcesInTheSpecStillReplaceTheManagementAPIDefault(t *testing.T) {
	cp := aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})
	cp.Spec.Source.Local.Resources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}
	c := webAPIDeployment(cp).Spec.Template.Spec.Containers[0]
	if got := c.Resources.Limits[corev1.ResourceMemory]; got.Cmp(resource.MustParse("1Gi")) != 0 {
		t.Errorf("memory limit %s, want the spec's 1Gi", got.String())
	}
	if _, set := c.Resources.Limits[corev1.ResourceCPU]; set {
		t.Error("a CPU limit was added to resources the spec states in full")
	}
}

// U-664
func TestOnlyTheRunnerServingActivationsLeavesTheSharedEnvelope(t *testing.T) {
	shared := serviceResources()
	var found bool
	for _, c := range tasksDeployment(aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})).Spec.Template.Spec.Containers {
		if c.Name == "tasks-runner-cluster-expand" {
			found = true
			assertRoomForAnActivation(t, c)
			if got, want := c.Resources.Requests[corev1.ResourceMemory], shared.Requests[corev1.ResourceMemory]; got.Cmp(want) != 0 {
				t.Errorf("%s: memory request %s, want the shared %s", c.Name, got.String(), want.String())
			}
			continue
		}
		if got, want := c.Resources.Limits[corev1.ResourceMemory], shared.Limits[corev1.ResourceMemory]; got.Cmp(want) != 0 {
			t.Errorf("%s: memory limit %s, want the shared %s", c.Name, got.String(), want.String())
		}
	}
	if !found {
		t.Fatal("no tasks-runner-cluster-expand container in the tasks Deployment")
	}
}
