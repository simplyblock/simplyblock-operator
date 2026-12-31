// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the pNFS client probe. They run against a /proc, /sys, and
// /lib/modules written to a temporary directory, in each of the shapes a host
// offers its kernel's layout client in.

package node

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/simplyblock/atlas/kube"
)

const (
	rhel95Release = "5.14.0-503.11.1.el9_5.x86_64"
	layoutModPath = "kernel/fs/nfs/blocklayout/blocklayoutdriver.ko"
)

// fakeModules is a /proc and /lib/modules under a temporary root.
type fakeModules struct {
	t       *testing.T
	root    string
	release string
}

func newFakeModules(t *testing.T, release string) *fakeModules {
	t.Helper()
	k := &fakeModules{t: t, root: t.TempDir(), release: release}
	k.write("proc/sys/kernel/osrelease", []byte(release+"\n"))
	k.write(filepath.Join("lib/modules", release, "modules.dep"),
		[]byte("kernel/fs/nfs/nfsv4.ko.xz: kernel/fs/nfs/nfs.ko.xz\n"))
	k.write(filepath.Join("lib/modules", release, "modules.builtin"), []byte("kernel/fs/ext4/ext4.ko\n"))
	return k
}

// probePNFSClient is the probe over a host under root.
func probePNFSClient(root string) bool {
	return probePNFSClientIn("node-a", hostUnder(root))
}

func (k *fakeModules) write(rel string, data []byte) {
	k.t.Helper()
	path := filepath.Join(k.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		k.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		k.t.Fatal(err)
	}
}

func (k *fakeModules) appendTo(rel, line string) {
	k.t.Helper()
	f, err := os.OpenFile(filepath.Join(k.root, rel), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		k.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(line + "\n"); err != nil {
		k.t.Fatal(err)
	}
}

// module installs the layout module as one the kernel can load.
func (k *fakeModules) module() {
	k.t.Helper()
	k.write(filepath.Join("lib/modules", k.release, layoutModPath+".xz"), []byte("\x7fELF"))
	k.appendTo(filepath.Join("lib/modules", k.release, "modules.dep"), layoutModPath+".xz: kernel/fs/nfs/nfsv4.ko.xz")
}

// Regression: 2026-11-18-pnfs-rhel95-no-nvme-eui (lab cluster 111). The RHEL
// 9.5 layout client knows wwn-0x and not nvme-eui., and the node links the
// device under both, so a kernel that can load the module can open the device.
func TestALayoutModuleTheKernelCanLoadIsCapable(t *testing.T) {
	k := newFakeModules(t, rhel95Release)
	k.module()
	if !probePNFSClient(k.root) {
		t.Error("loadable blocklayoutdriver: probe = false, want true")
	}
}

// A kernel whose module index lists no layout client, or whose configuration
// leaves it out, has none, and its pNFS I/O cannot leave the metadata server.
func TestAKernelWithoutTheLayoutClientIsNotCapable(t *testing.T) {
	if probePNFSClient(newFakeModules(t, rhel95Release).root) {
		t.Error("module index without blocklayoutdriver: probe = true, want false")
	}

	k := &fakeModules{t: t, root: t.TempDir(), release: "6.12.0-minimal"}
	k.write("proc/sys/kernel/osrelease", []byte(k.release+"\n"))
	var config bytes.Buffer
	w := gzip.NewWriter(&config)
	_, _ = w.Write([]byte("CONFIG_NFS_V4_1=y\n# CONFIG_PNFS_BLOCK is not set\n"))
	_ = w.Close()
	k.write("proc/config.gz", config.Bytes())
	if probePNFSClient(k.root) {
		t.Error("configuration without CONFIG_PNFS_BLOCK: probe = true, want false")
	}
}

// A kernel nothing can be read about is labeled capable: false would keep every
// new pNFS volume's pods off the node on no evidence, while true at worst sends
// its I/O through the metadata server, as every node did before the pin.
func TestAKernelNothingCanBeReadAboutIsCapable(t *testing.T) {
	if !probePNFSClient(t.TempDir()) {
		t.Error("no /proc, /sys, or /lib/modules: probe = false, want true")
	}
}

// A layout client built into the kernel is one the node has.
func TestABuiltInLayoutClientIsCapable(t *testing.T) {
	k := newFakeModules(t, "6.18.5-talos")
	k.appendTo("lib/modules/6.18.5-talos/modules.builtin", layoutModPath)
	if !probePNFSClient(k.root) {
		t.Error("built-in layout client: probe = false, want true")
	}
}

func pnfsClientLabel(t *testing.T, client *kfake.Clientset) (string, bool) {
	t.Helper()
	node, err := client.CoreV1().Nodes().Get(context.Background(), "node-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, managed := node.Annotations[kube.AnnoPNFSClientCapableManagedBy]
	return node.Labels[kube.LabelPNFSClientCapable], managed
}

// The answer is published as the probe's own label, true or false.
func TestAdvertisePNFSClientCapabilityLabelsTheNode(t *testing.T) {
	capable := newFakeModules(t, rhel95Release)
	capable.module()
	client := kfake.NewSimpleClientset(testNode(nil, nil))
	if err := advertisePNFSClientCapability(context.Background(), client, "node-a", capable.root); err != nil {
		t.Fatalf("advertisePNFSClientCapability: %v", err)
	}
	if label, managed := pnfsClientLabel(t, client); label != vdoCapableTrue || !managed {
		t.Errorf("label = %q, managed = %t, want true and managed", label, managed)
	}

	client = kfake.NewSimpleClientset(testNode(nil, nil))
	incapable := newFakeModules(t, rhel95Release).root
	if err := advertisePNFSClientCapability(context.Background(), client, "node-a", incapable); err != nil {
		t.Fatalf("advertisePNFSClientCapability: %v", err)
	}
	if label, _ := pnfsClientLabel(t, client); label != vdoCapableFalse {
		t.Errorf("label = %q without a layout client, want false", label)
	}
}

// Regression: review of #1364. The probe gave up when modules.dep was
// missing, before it read modules.builtin, so a kernel with the layout client
// built in and no module dependency list was labeled false, and the pin then
// kept every new pNFS volume's pods off it.
func TestABuiltInLayoutClientWithoutAModuleDependencyListIsCapable(t *testing.T) {
	k := newFakeModules(t, "6.18.5-talos")
	if err := os.Remove(filepath.Join(k.root, "lib/modules/6.18.5-talos/modules.dep")); err != nil {
		t.Fatal(err)
	}
	k.appendTo("lib/modules/6.18.5-talos/modules.builtin", layoutModPath)
	if !probePNFSClient(k.root) {
		t.Error("built-in layout client without modules.dep: probe = false, want true")
	}
}

// Regression: review of #1364. A kernel whose module directory is not on the
// host at all still says what it was built with, and a layout client built in
// is one the node can use.
func TestAKernelBuiltWithTheLayoutClientIsCapable(t *testing.T) {
	k := &fakeModules{t: t, root: t.TempDir(), release: "6.12.0-minimal"}
	k.write("proc/sys/kernel/osrelease", []byte(k.release+"\n"))
	var config bytes.Buffer
	w := gzip.NewWriter(&config)
	_, _ = w.Write([]byte("CONFIG_NFS_V4_1=y\nCONFIG_PNFS_BLOCK=y\n"))
	_ = w.Close()
	k.write("proc/config.gz", config.Bytes())
	if !probePNFSClient(k.root) {
		t.Error("CONFIG_PNFS_BLOCK=y without a module directory: probe = false, want true")
	}
}

// Regression: review of #1364. A module the running kernel has loaded is a
// layout client the node has, whether or not its file is readable from here.
func TestALoadedLayoutModuleIsCapable(t *testing.T) {
	k := &fakeModules{t: t, root: t.TempDir(), release: rhel95Release}
	k.write("proc/sys/kernel/osrelease", []byte(k.release+"\n"))
	if err := os.MkdirAll(filepath.Join(k.root, "sys/module/blocklayoutdriver"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !probePNFSClient(k.root) {
		t.Error("loaded blocklayoutdriver: probe = false, want true")
	}
}

// Regression: review of #1364. The label was patched once at start and a
// failure only logged, so a node whose patch met an API server hiccup stayed
// unlabeled, and the pin kept every new pNFS volume off it until the plugin
// restarted. The patch is retried until it lands.
func TestAFailedPNFSClientLabelPatchIsRetried(t *testing.T) {
	interval := pnfsLabelRetryInterval
	pnfsLabelRetryInterval = time.Millisecond
	t.Cleanup(func() { pnfsLabelRetryInterval = interval })

	k := newFakeModules(t, "6.18.5-talos")
	k.appendTo("lib/modules/6.18.5-talos/modules.builtin", layoutModPath)
	client := kfake.NewSimpleClientset(testNode(nil, nil))
	failures := 2
	client.PrependReactor("patch", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failures == 0 {
			return false, nil, nil
		}
		failures--
		return true, nil, errors.New("the API server is unavailable")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := advertisePNFSClientCapability(ctx, client, "node-a", k.root); err != nil {
		t.Fatalf("advertisePNFSClientCapability: %v", err)
	}
	if label, managed := pnfsClientLabel(t, client); label != vdoCapableTrue || !managed {
		t.Errorf("label = %q, managed = %t after two failed patches, want true and managed", label, managed)
	}
}
