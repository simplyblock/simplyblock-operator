// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package test rebuilds a sysfs tree captured from a live node, for tests of
// whatever reads or writes NVMe state through package nvme.
//
// It lives here, beside the resolver that reads such a tree, because both
// consumers replay the same snapshots: atlas's own NVMe-oF tests and the CSI
// driver's node-side loops. The snapshots themselves stay in
// nvmeof/testdata/sysfs, where hack/nvmet/capture-sysfs.sh writes them.
package test

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/simplyblock/atlas/errs/deferrers"
)

// LoadSysfs rebuilds the sysfs tree of the snapshot at path under a temporary
// directory and returns that directory, which stands in for /sys: pass it as
// nvme.SysfsConfig.SysRoot.
//
// A snapshot is "absolute path<TAB>value" per attribute, which is all the
// resolver reads: sysfs has no directory content of its own beyond the
// attribute files and the symlinks, and the resolver walks the class
// directories rather than following links out of them.
func LoadSysfs(t testing.TB, path string) string {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	defer deferrers.Close(f)

	root := t.TempDir()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	n := 0
	for scanner.Scan() {
		attr, value, _ := strings.Cut(scanner.Text(), "\t")
		if !strings.HasPrefix(attr, "/sys/") {
			continue
		}
		dest := SysfsPath(root, attr)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", dest, err)
		}
		if err := os.WriteFile(dest, []byte(value+"\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", dest, err)
		}
		n++
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if n == 0 {
		t.Fatalf("snapshot %s held no attributes", path)
	}
	return root
}

// SysfsPath is where the attribute a live node has at sysPath, such as
// /sys/class/nvme/nvme0/state, sits in a tree LoadSysfs rebuilt under root.
func SysfsPath(root, sysPath string) string {
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(sysPath, "/sys/")))
}
