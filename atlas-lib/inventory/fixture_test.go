// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The sysfs and procfs trees the inventory tests read.
//
// A fixture is a real tree on disk rather than an injected interface, because
// every reader in this package is a path walk: what breaks is a missing
// attribute, an unexpected symlink, or a directory that is present but empty,
// and none of those three can be expressed by a map of stubbed answers. The
// trees below are transcripts of hosts a storage node has run on.

package inventory

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/simplyblock/atlas/nvme"
)

// fixture builds a tree under a temporary root from a map of relative path to
// file contents, plus a map of relative path to symlink target. The kernel
// terminates every attribute with a newline, so the writer adds one: a reader
// that forgot to trim would pass against a fixture that did not.
type fixture struct {
	files map[string]string
	links map[string]string
	dirs  []string
}

// syntheticHost reads the tree at root and nothing else.
//
// The address, link, and machine readers all have to be named, because none of
// their answers is in a tree: the defaults read this process's own network
// namespace and its own kernel. The format reader is named for the same reason:
// the default sends an Identify to whatever /dev/nvmeN the machine running the
// test has. A test that left them out would assert a
// fixture against whatever the machine running it happens to be, and it would
// do so silently — the fixture's interface names are the ordinary ones, so any
// host with an `eth0` or a `lo` of its own fills them in.
func syntheticHost(root string) Config {
	return Config{
		SysfsRoot:          root,
		ProcRoot:           root,
		HostRoot:           root,
		InterfaceAddresses: func() (map[string][]string, error) { return nil, nil },
		InterfaceLinks:     func() (map[string]LinkIdentity, error) { return nil, nil },
		Machine:            staticMachine("x86_64"),
		NVMeFormats:        noFormats,
	}
}

// noFormats answers every Identify Namespace with no formats.
func noFormats(_ string, nsid nvme.NamespaceID) (nvme.NamespaceFormats, error) {
	return nvme.NamespaceFormats{NSID: nsid, InUse: -1}, nil
}

// write materializes the fixture and returns its root.
func (f fixture) write(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, rel := range f.dirs {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for rel, content := range f.files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for rel, target := range f.links {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
