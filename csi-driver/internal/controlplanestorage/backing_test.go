// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Loading the loop module before the probe, and labeling a directory volume
// for SELinux. Scenarios U-98 to U-103 and U-109 of
// test-plan-controlplane-storage.md.

package controlplanestorage

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// unloadLoop removes the fake /sys/module/loop. With appears set, a
// successful modprobe puts it back.
func (h *harness) unloadLoop(t *testing.T, appears bool) {
	t.Helper()
	module := filepath.Join(h.sys, "module", "loop")
	if err := os.RemoveAll(module); err != nil {
		t.Fatal(err)
	}
	if appears {
		h.run.hook["modprobe"] = func() { _ = os.MkdirAll(module, 0o755) }
	}
}

// enforcing writes /sys/fs/selinux/enforce.
func (h *harness) enforcing(t *testing.T, value string) {
	t.Helper()
	dir := filepath.Join(h.sys, "fs", "selinux")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "enforce"), []byte(value), 0o644); err != nil {
		t.Fatal(err)
	}
}

func backingOfCreated(t *testing.T, h *harness) Backing {
	t.Helper()
	return Backing(h.create(t, createReq("pvc-a", gib)).VolumeContext[BackingAttribute])
}

func TestALoadedModuleIsNotLoadedAgain(t *testing.T) { // U-98
	h := newHarness(t, 100*gib)
	if got := backingOfCreated(t, h); got != BackingLoopFile {
		t.Fatalf("backing = %s", got)
	}
	if h.run.count("modprobe") != 0 {
		t.Fatalf("runner calls = %q, want no modprobe", h.run.calls)
	}
}

func TestAnUnloadedModuleIsLoaded(t *testing.T) { // U-99
	h := newHarness(t, 100*gib)
	h.unloadLoop(t, true)
	if got := backingOfCreated(t, h); got != BackingLoopFile {
		t.Fatalf("backing = %s, want LoopFile", got)
	}
	if !slices.Contains(h.run.calls, "modprobe loop") {
		t.Fatalf("runner calls = %q, want modprobe loop", h.run.calls)
	}
}

func TestAModuleThatWillNotLoadGivesADirectory(t *testing.T) { // U-100
	h := newHarness(t, 100*gib)
	h.unloadLoop(t, true)
	h.run.fail["modprobe"] = 1
	if got := backingOfCreated(t, h); got != BackingDirectory {
		t.Fatalf("backing = %s, want Directory", got)
	}
}

func TestAModuleThatDoesNotAppearGivesADirectory(t *testing.T) { // U-101
	h := newHarness(t, 100*gib)
	h.unloadLoop(t, false)
	if got := backingOfCreated(t, h); got != BackingDirectory {
		t.Fatalf("backing = %s, want Directory", got)
	}
	if h.run.count("modprobe") != 1 {
		t.Fatalf("runner calls = %q, want one modprobe", h.run.calls)
	}
}

// modprobe reads the host's /etc/modprobe.d, mounted below the host's /etc,
// so a host that refuses the module is obeyed (U-109).
func TestTheHostsModprobeConfigurationIsObeyed(t *testing.T) {
	h := newHarness(t, 100*gib)
	h.unloadLoop(t, true)
	conf := filepath.Join(h.hostEtc, "modprobe.d")
	if err := os.MkdirAll(conf, 0o755); err != nil {
		t.Fatal(err)
	}
	h.run.fail["modprobe"] = 1 // install loop /bin/false
	if got := backingOfCreated(t, h); got != BackingDirectory {
		t.Fatalf("backing = %s, want Directory", got)
	}
	if want := "modprobe -C " + conf + " loop"; !slices.Contains(h.run.calls, want) {
		t.Fatalf("runner calls = %q, want %q", h.run.calls, want)
	}
}

// A host without /etc/modprobe.d, Talos among them, has no configuration to
// obey, and modprobe runs without one (U-128).
func TestModprobeRunsPlainWithoutAHostConfiguration(t *testing.T) {
	h := newHarness(t, 100*gib)
	h.unloadLoop(t, true)
	if got := backingOfCreated(t, h); got != BackingLoopFile {
		t.Fatalf("backing = %s, want LoopFile", got)
	}
	if !slices.Contains(h.run.calls, "modprobe loop") {
		t.Fatalf("runner calls = %q, want plain modprobe loop", h.run.calls)
	}
}

func TestADirectoryIsLabeledOnAnEnforcingNode(t *testing.T) { // U-102
	for _, tc := range []struct {
		name    string
		enforce string // "" means no /sys/fs/selinux at all
		label   bool
	}{
		{"enforcing", "1", true},
		{"permissive", "0", false},
		{"no SELinux", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 100*gib)
			h.unloadLoop(t, false)
			if tc.enforce != "" {
				h.enforcing(t, tc.enforce)
			}
			backingOfCreated(t, h)
			want := "chcon " + selinuxContext + " " + filepath.Join(h.root, "pvc-a")
			if got := slices.Contains(h.run.calls, want); got != tc.label {
				t.Fatalf("runner calls = %q, label call made %v, want %v", h.run.calls, got, tc.label)
			}
		})
	}
}

func TestALoopFileIsNeverLabeled(t *testing.T) { // U-103
	h := newHarness(t, 100*gib)
	h.enforcing(t, "1")
	backingOfCreated(t, h)
	if h.run.count("chcon") != 0 {
		t.Fatalf("runner calls = %q, want no chcon", h.run.calls)
	}
}
