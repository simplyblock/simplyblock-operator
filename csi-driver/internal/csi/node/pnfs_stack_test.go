// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The pNFS client's backing namespace as part of the volume stack.
//
// A pNFS client reads and writes the export's namespace directly, so it holds
// an NVMe-oF attach like a raw block volume does. These pin that the attach is
// a stack like every other volume's: brought up at stage, released at unstage,
// healed at publish and in the background, and known to the guardian. Without
// that, a namespace that lost every path stays gone, and the mount sends all
// of its data through the metadata server until it is restaged.

package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/simplyblock/atlas/nfsclient"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
	"github.com/simplyblock/csi-driver/internal/guardian"
	sbkube "github.com/simplyblock/csi-driver/internal/kubernetes"
)

const (
	pnfsTestCluster = "f0bb9077-78c4-4482-9ccf-a5693ce2df78"
	pnfsTestPool    = "9d016dd4-34d7-42f0-b549-52a5af2f1399"
	pnfsTestHandle  = pnfsTestCluster + ":" + pnfsTestPool + ":" + pvcTestLvol
	pnfsTestPodUID  = "5d0f8b8e-7c1a-4c2e-9f4e-0a1b2c3d4e5f"
)

// newPNFSServer is a stacked node server with a driver identity, which a pNFS
// stage reads the host's NQN through.
func newPNFSServer(t *testing.T, runner stackRunner) *Server {
	t.Helper()
	ns, _ := newStackedServer(t, runner)
	ns.DefaultNodeServer = csicommon.NewDefaultNodeServer(
		csicommon.NewCSIDriver(primeDriver, "test", "worker-3"))
	return ns
}

// pnfsStagedContext is what a pNFS stage stashes: the export's address beside
// the backing namespace's connection, which the control plane's answer merged
// in at stage.
func pnfsStagedContext() map[string]string {
	vc := stagedContext()
	vc[csicommon.CtxAccessProtocol] = csicommon.AccessProtocolNFS
	vc[csicommon.CtxExportService] = "10.43.0.1"
	vc[csicommon.CtxExportPath] = "/var/lib/simplyblock/exports/export"
	vc[csicommon.ParamClusterID] = pnfsTestCluster
	return vc
}

// pnfsPublishRequest publishes a staged pNFS volume into a pod whose UID the
// target path carries, the way kubelet lays it out.
func pnfsPublishRequest(t *testing.T, stagingParent string) *csi.NodePublishVolumeRequest {
	t.Helper()
	target := filepath.Join(t.TempDir(), "pods", pnfsTestPodUID, "volumes", "kubernetes.io~csi", "pvc-pnfs", "mount")
	return &csi.NodePublishVolumeRequest{
		VolumeId:          pnfsTestHandle,
		StagingTargetPath: stagingParent,
		TargetPath:        target,
		VolumeCapability:  mountCapability(),
		VolumeContext:     pnfsStagedContext(),
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach) — the
// pNFS client attached its backing namespace outside the volume stack, so
// nothing could ever heal it: after the namespace lost every path, the mount
// sent all of its data through the metadata server until it was restaged.
func TestStagingAPNFSVolumeBringsItsNamespaceUpThroughTheStack(t *testing.T) {
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)

	vc := pnfsStagedContext()
	delete(vc, "devicePath")
	_, _ = ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          pnfsTestHandle,
		StagingTargetPath: t.TempDir(),
		VolumeCapability:  mountCapability(),
		VolumeContext:     vc,
	})

	if !runner.called("up") {
		t.Fatalf("staging a pNFS volume never brought its namespace up through the stack; calls=%v", runner.calls)
	}
	if got := runner.plans["up"]; !slices.Equal(got, []string{layerFabric}) {
		t.Errorf("the pNFS client stack is %v, want only the fabric: the client never mounts the device", got)
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach) — the
// release half of the same stack: an unstage gives the namespace back through
// the stack it was brought up with, never through a second implementation.
func TestUnstagingAPNFSVolumeReleasesItsNamespaceThroughTheStack(t *testing.T) {
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)
	parent := stashedAt(t, pnfsStagedContext())

	_, _ = ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId:          pnfsTestHandle,
		StagingTargetPath: parent,
	})

	if !runner.called("down") {
		t.Fatalf("unstaging a pNFS volume never released its namespace through the stack; calls=%v", runner.calls)
	}
	if got := runner.plans["down"]; !slices.Equal(got, []string{layerFabric}) {
		t.Errorf("released %v, want only the fabric", got)
	}
	if runner.called("destroy") {
		t.Error("an unstage destroyed the pNFS volume's stack")
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach) — a
// publish is where a guardian restart lands, so it heals the namespace the
// client reads and writes directly, as it heals a block volume's.
func TestPublishingAPNFSVolumeHealsItsNamespace(t *testing.T) {
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)
	parent := stashedAt(t, pnfsStagedContext())

	if _, err := ns.NodePublishVolume(context.Background(), pnfsPublishRequest(t, parent)); err != nil {
		t.Fatalf("publish: %v", err)
	}

	if !runner.called("heal") {
		t.Fatalf("publishing a pNFS volume never healed its namespace; calls=%v", runner.calls)
	}
	if got := runner.plans["heal"]; !slices.Equal(got, []string{layerFabric}) {
		t.Errorf("healed %v, want only the fabric", got)
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach) — the
// guardian logged "MarkBrokenLvol(...) ignored: unknown lvol (not published
// yet?)" for every pNFS volume that lost every path, because a pNFS publish
// never registered one, so an opted-in pod was never restarted into a heal.
func TestAPublishedPNFSVolumeIsTrackedByTheGuardian(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	statePath := filepath.Join(t.TempDir(), "guardian.json")
	cfg := guardian.NewDefaultConfig("worker-3")
	cfg.StatePath = statePath
	cfg.PollInterval = time.Hour
	g, err := guardian.Start(ctx, cfg, sbkube.NewManager(fake.NewSimpleClientset()))
	if err != nil {
		t.Fatalf("start the guardian: %v", err)
	}

	ns := newPNFSServer(t, newRecordingRunner())
	ns.AttachGuardian(g)
	parent := stashedAt(t, pnfsStagedContext())
	if _, err := ns.NodePublishVolume(ctx, pnfsPublishRequest(t, parent)); err != nil {
		t.Fatalf("publish: %v", err)
	}

	g.MarkBrokenLvol(pvcTestLvol)

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("the guardian persisted nothing after the volume broke: %v", err)
	}
	var state struct {
		Lvols map[string]struct {
			PodUIDs  []string  `json:"podUIDs"`
			BrokenAt time.Time `json:"brokenAt"`
		} `json:"lvols"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("read the guardian state: %v", err)
	}
	lvol, ok := state.Lvols[pvcTestLvol]
	if !ok {
		t.Fatalf("the guardian does not track the published pNFS volume %s: %s", pvcTestLvol, raw)
	}
	if lvol.BrokenAt.IsZero() {
		t.Errorf("the guardian ignored the pNFS volume losing every path: %s", raw)
	}
	if !slices.Contains(lvol.PodUIDs, pnfsTestPodUID) {
		t.Errorf("the guardian tracks pods %v, want the publishing pod %s", lvol.PodUIDs, pnfsTestPodUID)
	}
}

// healRecording makes p's heals land in the returned channel.
func healRecording(p *layoutPrimer) <-chan string {
	healed := make(chan string, 8)
	var mu sync.Mutex
	p.heal = func(_ context.Context, stagingPath string) error {
		mu.Lock()
		defer mu.Unlock()
		healed <- stagingPath
		return nil
	}
	return healed
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach) — every
// path of the backing namespace was lost and the kernel removed it; the primer
// logged "no current device … alias left as is" every pass until the run ended,
// and every probe and every pod's I/O went through the metadata server. The
// mount itself does not depend on the device, so the namespace is healed in
// place.
func TestAStagedPNFSMountWhoseNamespaceIsGoneIsHealed(t *testing.T) {
	namespaceIdentityReturning(t, map[string][2]string{}) // the namespace is gone
	deviceAliasRecording(t)
	p := newLayoutPrimer(primeDriver)
	healed := healRecording(p)

	reconcileDeviceAliases(context.Background(), p, []nfsclient.Mount{pnfsMount(stagingMount, 6)})

	select {
	case got := <-healed:
		if got != stagingMount {
			t.Errorf("healed %s, want %s", got, stagingMount)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a staged pNFS mount whose namespace is gone was never healed")
	}
}

// The negative pair: a mount whose namespace is present is not healed, only
// its alias refreshed.
func TestAStagedPNFSMountWithItsNamespaceIsNotHealed(t *testing.T) {
	namespaceIdentityReturning(t, map[string][2]string{
		"c:p:6e17": {"deadbeef", "/dev/nvme2n1"},
	})
	deviceAliasRecording(t)
	p := newLayoutPrimer(primeDriver)
	healed := healRecording(p)

	reconcileDeviceAliases(context.Background(), p, []nfsclient.Mount{pnfsMount(stagingMount, 6)})

	select {
	case got := <-healed:
		t.Errorf("healed %s, whose namespace is present", got)
	case <-time.After(200 * time.Millisecond):
	}
}

// A heal reaches the control plane and the fabric, and a namespace whose target
// is still down stays gone through many passes: one heal per mount runs at a
// time, and a failed one is retried after a wait rather than on every pass.
func TestAHealIsNotRepeatedOnEveryPass(t *testing.T) {
	namespaceIdentityReturning(t, map[string][2]string{})
	deviceAliasRecording(t)
	p := newLayoutPrimer(primeDriver)
	healed := healRecording(p)
	mounts := []nfsclient.Mount{pnfsMount(stagingMount, 6)}

	reconcileDeviceAliases(context.Background(), p, mounts)
	select {
	case <-healed:
	case <-time.After(5 * time.Second):
		t.Fatal("a staged pNFS mount whose namespace is gone was never healed")
	}
	for range 5 {
		reconcileDeviceAliases(context.Background(), p, mounts)
	}

	select {
	case got := <-healed:
		t.Errorf("healed %s again on the very next pass", got)
	case <-time.After(200 * time.Millisecond):
	}
}
