// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The cluster activation's task runner (sbcli#1880): a container of its own in
// the tasks pod, sized for an activation, that idles on an image from before it.
// The operator is upgraded before the control plane, so for a while it renders
// the runner over an image that does not ship the module.

package controlplane

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
)

// tasksContainer is the named container of the tasks pod.
func tasksContainer(t *testing.T, name string) corev1.Container {
	t.Helper()
	d := findDeployment(t, managementAPIObjects(localControlPlane()), ComponentTasks)
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the tasks pod runs no %s", name)
	return corev1.Container{}
}

// A 16-node activation added up to 1.3 GB to its process, over the shared 1 Gi.
func TestTheActivationRunnerHasRoomForAnActivation(t *testing.T) {
	limits := tasksContainer(t, "tasks-runner-cluster-activate").Resources.Limits

	if got := limits[corev1.ResourceMemory]; got.Cmp(resource.MustParse("4Gi")) < 0 {
		t.Errorf("the activation runner's memory limit is %s, want at least 4Gi", got.String())
	}
	if got := limits[corev1.ResourceCPU]; got.Cmp(resource.MustParse("2")) < 0 {
		t.Errorf("the activation runner's CPU limit is %s, want at least 2", got.String())
	}
}

// The other runners keep the shared envelope: the activation's is its own.
func TestOnlyTheActivationRunnerLeavesTheSharedEnvelope(t *testing.T) {
	shared := serviceResources()
	for _, s := range taskServices() {
		if s.name == "tasks-runner-cluster-activate" {
			continue
		}
		// Requests and limits, CPU and memory: a runner that drifts from the
		// shared envelope in any of them is caught, not only in its memory limit.
		got := tasksContainer(t, s.name).Resources
		if !apiequality.Semantic.DeepEqual(got, shared) {
			t.Errorf("%s has resources %v, want the shared %v", s.name, got, shared)
		}
	}
}

// Without the variable, an image that runs activations as tasks serves them in
// the cluster-expand runner, inside the shared envelope.
func TestTheClusterExpandRunnerLeavesActivationsToTheirRunner(t *testing.T) {
	for _, env := range tasksContainer(t, "tasks-runner-cluster-expand").Env {
		if env.Name == "SB_ACTIVATION_RUNNER_DEDICATED" {
			if env.Value != "true" {
				t.Errorf("SB_ACTIVATION_RUNNER_DEDICATED is %q, want \"true\"", env.Value)
			}
			return
		}
	}
	t.Error("the cluster-expand runner is not told the activation runner exists")
}

// runWithStubs runs the command in workdir with python3 and sleep stubbed to
// print what they were asked to run, and returns what it printed.
func runWithStubs(t *testing.T, workdir string, command []string) string {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no shell to run the command in")
	}
	bin := t.TempDir()
	for _, name := range []string{"python3", "sleep"} {
		stub := "#!/bin/sh\necho \"" + name + " $*\"\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(command[0], command[1:]...) //nolint:gosec // the command under test
	cmd.Dir = workdir
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, _ := cmd.CombinedOutput()
	return string(out)
}

// An image that ships the module runs it.
func TestTheActivationRunnerRunsTheModuleOfAnImageThatShipsIt(t *testing.T) {
	workdir := t.TempDir()
	module := filepath.Join(workdir, filepath.FromSlash(clusterActivateModule))
	if err := os.MkdirAll(filepath.Dir(module), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(module, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	command := tasksContainer(t, "tasks-runner-cluster-activate").Command
	if out := runWithStubs(t, workdir, command); !strings.Contains(out, "python3 "+clusterActivateModule) {
		t.Errorf("the activation runner printed %q, want it to run python3 %s", out, clusterActivateModule)
	}
}

// An image from before the runner idles instead of crash-looping, which would
// hold the ControlPlane Degraded through the upgrade that brings the module.
func TestTheActivationRunnerIdlesOnAnImageWithoutTheModule(t *testing.T) {
	command := tasksContainer(t, "tasks-runner-cluster-activate").Command
	out := runWithStubs(t, t.TempDir(), command)
	if strings.Contains(out, "python3 ") || !strings.Contains(out, "sleep infinity") {
		t.Errorf("the activation runner printed %q, want it to sleep rather than run a module", out)
	}
}
