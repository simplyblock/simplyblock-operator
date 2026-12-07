// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The two-node event collector's command, run in a shell against a stand-in for
// each control-plane image it meets: the images up to 26.4.0-beta6 ship it as a
// binary, and later ones as a Python module. The operator is upgraded before
// the control plane, so for a while it renders the collector over the older
// image.

package controlplane

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const collectorModule = "simplyblock_core/services/two_node_event_collector.py"

// collectorCommand is the command the monitoring pod runs the collector with.
func collectorCommand(t *testing.T) []string {
	t.Helper()
	d := findDeployment(t, managementAPIObjects(localControlPlane()), ComponentMonitoring)
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name == "two-node-event-collector" {
			return c.Command
		}
	}
	t.Fatal("the monitoring pod runs no two-node-event-collector")
	return nil
}

// runIn runs the command in an image's working directory, with a python3 on
// the PATH that says what it was asked to run, and returns what it printed.
func runIn(t *testing.T, workdir string, command []string) string {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no shell to run the command in")
	}
	bin := t.TempDir()
	stub := "#!/bin/sh\necho \"python3 $*\"\n"
	if err := os.WriteFile(filepath.Join(bin, "python3"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(command[0], command[1:]...) //nolint:gosec // the command under test
	cmd.Dir = workdir
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, _ := cmd.CombinedOutput()
	return string(out)
}

// An image that ships the module runs the module.
func TestTheCollectorRunsTheModuleOfAnImageThatShipsIt(t *testing.T) {
	workdir := t.TempDir()
	module := filepath.Join(workdir, filepath.FromSlash(collectorModule))
	if err := os.MkdirAll(filepath.Dir(module), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(module, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if out := runIn(t, workdir, collectorCommand(t)); !strings.Contains(out, "python3 "+collectorModule) {
		t.Errorf("the collector printed %q, want it to run python3 %s", out, collectorModule)
	}
}

// Regression: once the operator was upgraded past 26.4.0-beta6, the collector
// ran a Python module that the beta6 control-plane image does not ship. It
// crash-looped, the ControlPlane went Degraded, and the control-plane upgrade
// then timed out in Preflight, which starts from Available.
func TestTheCollectorRunsTheBinaryOfAnImageWithoutTheModule(t *testing.T) {
	out := runIn(t, t.TempDir(), collectorCommand(t))
	if strings.Contains(out, "python3 ") || !strings.Contains(out, "/usr/local/bin/sb-event-collector") {
		t.Errorf("the collector printed %q, want it to run /usr/local/bin/sb-event-collector, "+
			"the binary the beta6 image ships", out)
	}
}
