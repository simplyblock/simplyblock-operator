// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The pNFS client's backing namespace as part of the volume stack.
//
// A pNFS client reads and writes the export's namespace directly, so it holds
// an NVMe-oF attach like a raw block volume does. These pin that the attach is
// a stack like every other volume's: brought up at stage, released at unstage,
// healed in the background, and known to the guardian. Without
// that, a namespace that lost every path stays gone, and the mount sends all
// of its data through the metadata server until it is restaged.

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/nfsclient"
	"github.com/simplyblock/atlas/nqn"
	"github.com/simplyblock/atlas/nvmeof"
	"github.com/simplyblock/atlas/volstack"
	"github.com/simplyblock/atlas/volstack/layers"

	"github.com/simplyblock/csi-driver/internal/controlplane"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
	"github.com/simplyblock/csi-driver/internal/guardian"
	"github.com/simplyblock/csi-driver/internal/initiator"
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
	// The targets of these tests do not exist, and a heal dials them.
	dial := endpointAnswers
	endpointAnswers = func(context.Context, lvol.Endpoint) bool { return true }
	t.Cleanup(func() { endpointAnswers = dial })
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

// A publish binds the staged export and leaves the namespace to the layout
// primer, which looks for it every primeInterval: the export serves without it,
// and a heal waits on the control plane and the fabric.
func TestPublishingAPNFSVolumeLeavesTheHealToThePrimer(t *testing.T) {
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)
	ns.pnfsConnectionFn = func(context.Context, string, map[string]string) (lvol.Connection, string, error) {
		t.Error("a publish asked the control plane where the namespace is served")
		return lvol.Connection{}, "", errors.New("not asked for")
	}
	parent := stashedAt(t, pnfsStagedContext())

	if _, err := ns.NodePublishVolume(context.Background(), pnfsPublishRequest(t, parent)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if runner.called("heal") {
		t.Errorf("a publish healed the namespace, holding the pod back; calls=%v", runner.calls)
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
	tracked, ok := state.Lvols[pvcTestLvol]
	if !ok {
		t.Fatalf("the guardian does not track the published pNFS volume %s: %s", pvcTestLvol, raw)
	}
	if tracked.BrokenAt.IsZero() {
		t.Errorf("the guardian ignored the pNFS volume losing every path: %s", raw)
	}
	if !slices.Contains(tracked.PodUIDs, pnfsTestPodUID) {
		t.Errorf("the guardian tracks pods %v, want the publishing pod %s", tracked.PodUIDs, pnfsTestPodUID)
	}
}

// healRecording makes p's heals land in the returned channel.
func healRecording(p *layoutPrimer) <-chan string {
	healed := make(chan string, 8)
	p.heal = func(_ context.Context, stagingPath string) error {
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

// legacyPNFSContext is what the previous release stashed for a pNFS volume:
// the request's volume context, the export's address and nothing about the
// namespace it attached.
func legacyPNFSContext() map[string]string {
	return map[string]string{
		csicommon.CtxAccessProtocol: csicommon.AccessProtocolNFS,
		csicommon.CtxExportService:  "10.43.0.1",
		csicommon.CtxExportPath:     "/var/lib/simplyblock/exports/export",
	}
}

// plannedFabric reads the fabric layer's parameters from the last plan verb
// was given.
func plannedFabric(t *testing.T, runner *recordingRunner, verb string) layers.FabricParams {
	t.Helper()
	plan := runner.planned[verb]
	if len(plan) == 0 {
		t.Fatalf("no %s plan; calls=%v", verb, runner.calls)
	}
	recorder, ok := plan[0].(volstack.Recorder)
	if !ok {
		t.Fatalf("the %s plan's first layer records no parameters: %T", verb, plan[0])
	}
	params, ok := recorder.Params().(layers.FabricParams)
	if !ok {
		t.Fatalf("the %s plan's first layer is not the fabric: %T", verb, recorder.Params())
	}
	return params
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach), review
// of #1278 — a volume staged by the previous release stashed no connection,
// and its unstage released a namespace named by UUID alone. A fabric without
// coordinates matched any NVMe device on the host, so with the namespace gone
// it detached another volume's subsystem. It is released under the subsystem
// named after the volume, as the previous release's detach did.
func TestUnstagingAPNFSVolumeOfThePreviousReleaseNamesItsOwnSubsystem(t *testing.T) {
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)
	parent := stashedAt(t, legacyPNFSContext())

	if _, err := ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId:          pnfsTestHandle,
		StagingTargetPath: parent,
	}); err != nil {
		t.Fatalf("unstage: %v", err)
	}

	if got, want := plannedFabric(t, runner, "down").NQN, nqn.Make(pnfsTestCluster, pvcTestLvol); got != want {
		t.Errorf("released the subsystem %q, want %q, the one named after the volume", got, want)
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach), review
// of #1278 — the external provisioner deletes a pNFS volume once its claim is
// gone, which can be before kubelet unstages it. The target removed the
// subsystem, so this host's controllers only reconnect, and the ordinary
// release cannot tell whether the subsystem is shared. The previous release
// released such a volume as deleted; the unstage must not fail on it.
func TestUnstagingAPNFSVolumeTheControlPlaneDeletedReleasesIt(t *testing.T) {
	runner := newRecordingRunner()
	runner.downErr = errors.New("fabric: detach: cannot tell whether the subsystem is shared: not connected")
	ns := newPNFSServer(t, runner)
	ns.pnfsConnectionFn = func(context.Context, string, map[string]string) (lvol.Connection, string, error) {
		return lvol.Connection{}, "", fmt.Errorf("the control plane refused: %w", controlplane.ErrVolumeNotFound)
	}
	var released []string
	ns.releaseDeletedFn = func(_ context.Context, subsystemNQN, volumeUUID string) error {
		released = append(released, subsystemNQN+" "+volumeUUID)
		return nil
	}
	vc := pnfsStagedContext()
	parent := stashedAt(t, vc)

	if _, err := ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId:          pnfsTestHandle,
		StagingTargetPath: parent,
	}); err != nil {
		t.Fatalf("unstaging a volume the control plane deleted failed: %v", err)
	}
	if want := []string{vc["nqn"] + " " + pvcTestLvol}; !slices.Equal(released, want) {
		t.Errorf("released %v, want %v", released, want)
	}
}

// The negative pair: a release that fails for a volume the control plane still
// knows is an unstage failure, which kubelet retries.
func TestUnstagingAPNFSVolumeWhoseReleaseFailsIsAnError(t *testing.T) {
	runner := newRecordingRunner()
	runner.downErr = errors.New("fabric: detach: disconnect failed")
	ns := newPNFSServer(t, runner)
	ns.pnfsConnectionFn = func(context.Context, string, map[string]string) (lvol.Connection, string, error) {
		return lvol.Connection{NQN: "nqn.2023-05.io.simplyblock:lvol:" + pvcTestLvol}, "", nil
	}
	ns.releaseDeletedFn = func(context.Context, string, string) error {
		t.Error("released a volume the control plane still knows as deleted")
		return nil
	}
	parent := stashedAt(t, pnfsStagedContext())

	if _, err := ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId:          pnfsTestHandle,
		StagingTargetPath: parent,
	}); err == nil {
		t.Error("an unstage whose release failed succeeded")
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach), review
// of #1278 — after a failover the namespace is the clone's, and the path-loss
// watch reports the clone's lvol. The guardian must track the volume under that
// ID, or it ignores the report as an unknown lvol.
func TestAFailedOverPNFSVolumeIsTrackedUnderTheLvolItsDeviceIsWatchedAs(t *testing.T) {
	const clone = "c1c1c1c1-0000-4000-8000-00000000c10e"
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
	vc := pnfsStagedContext()
	vc["targetLvolID"] = clone
	parent := stashedAt(t, vc)
	req := pnfsPublishRequest(t, parent)
	req.VolumeContext = vc
	if _, err := ns.NodePublishVolume(ctx, req); err != nil {
		t.Fatalf("publish: %v", err)
	}

	g.MarkBrokenLvol(deviceLvolID(vc))

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("the guardian persisted nothing after the volume broke: %v", err)
	}
	var state struct {
		Lvols map[string]struct {
			BrokenAt time.Time `json:"brokenAt"`
		} `json:"lvols"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("read the guardian state: %v", err)
	}
	if state.Lvols[clone].BrokenAt.IsZero() {
		t.Errorf("the guardian ignored the failed-over volume's clone %s losing every path: %s", clone, raw)
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-heal-volume-lock), review of #1288 — a
// heal held the volume's lock while it asked the control plane where the
// namespace is served, so with the control plane unreachable every publish and
// unpublish of the volume on the node waited out that lookup.
func TestAHealWaitingOnTheControlPlaneDoesNotHoldUpAPublish(t *testing.T) {
	ns := newPNFSServer(t, newRecordingRunner())
	asked, answer := make(chan struct{}, 8), make(chan struct{})
	ns.pnfsConnectionFn = func(context.Context, string, map[string]string) (lvol.Connection, string, error) {
		asked <- struct{}{}
		<-answer
		return lvol.Connection{}, "", controlplane.ErrVolumeNotFound
	}
	parent := stashedAt(t, pnfsStagedContext())
	healed, published := make(chan error, 1), make(chan error, 1)
	go func() { healed <- ns.HealPNFSStagingMount(context.Background(), filepath.Join(parent, pnfsTestHandle)) }()
	<-asked

	req := pnfsPublishRequest(t, parent)
	go func() {
		_, err := ns.NodePublishVolume(context.Background(), req)
		published <- err
	}()
	select {
	case err := <-published:
		if err != nil {
			t.Errorf("publish: %v", err)
		}
		close(answer)
	case <-time.After(3 * time.Second):
		t.Error("the publish waited on a heal that was waiting on the control plane")
		close(answer)
		if err := <-published; err != nil {
			t.Errorf("publish: %v", err)
		}
	}
	if err := <-healed; !errors.Is(err, controlplane.ErrVolumeNotFound) {
		t.Errorf("the heal returned %v, want the control plane's answer", err)
	}
}

// The lookup runs beside other calls for the volume, so an unstage can finish
// under it. The heal must not attach again what the unstage released: nothing
// would come back for it.
func TestAVolumeUnstagedDuringTheLookupIsNotReattached(t *testing.T) {
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)
	parent := stashedAt(t, pnfsStagedContext())
	ns.pnfsConnectionFn = func(context.Context, string, map[string]string) (lvol.Connection, string, error) {
		if err := cleanUpVolumeContext(parent); err != nil {
			t.Errorf("remove the stash as an unstage does: %v", err)
		}
		return pnfsThreePaths(context.Background(), "", nil)
	}

	err := ns.HealPNFSStagingMount(context.Background(), filepath.Join(parent, pnfsTestHandle))
	if err == nil {
		t.Error("healing a volume that was unstaged meanwhile reported success")
	}
	if runner.called("heal") {
		t.Errorf("reattached the namespace of an unstaged volume; calls=%v", runner.calls)
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-heal-volume-lock), review of #1288 — a
// heal connected to every path in turn under the volume's lock, up to 10 s for
// each one that did not answer. With no target answering there is nothing to
// connect, and the heal must not get as far as taking the lock.
func TestAHealDoesNotTakeTheLockWhileNoTargetAnswers(t *testing.T) {
	dial := endpointAnswers
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)
	endpointAnswers = dial
	ns.pnfsConnectionFn = func(context.Context, string, map[string]string) (lvol.Connection, string, error) {
		return lvol.Connection{UUID: pvcTestLvol, Endpoints: []lvol.Endpoint{closedEndpoint(t)}}, "", nil
	}
	parent := stashedAt(t, pnfsStagedContext())
	unlock := ns.volumeLocks.Lock(pnfsTestHandle)

	done := make(chan error, 1)
	go func() { done <- ns.HealPNFSStagingMount(context.Background(), filepath.Join(parent, pnfsTestHandle)) }()
	select {
	case err := <-done:
		unlock()
		if err == nil {
			t.Error("a heal with no target answering reported success")
		}
	case <-time.After(5 * time.Second):
		t.Error("the heal waited for the volume's lock although no target answers")
		unlock()
		if err := <-done; err == nil {
			t.Error("a heal with no target answering reported success")
		}
	}
	if runner.called("heal") {
		t.Errorf("connected to targets that do not answer; calls=%v", runner.calls)
	}
}

// The negative pair: the paths that answer are kept in the control plane's order,
// and one on a transport that cannot be dialed is left to the connect.
func TestOnlyTheEndpointsThatAnswerAreConnected(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = l.Close() }()
	open := lvol.Endpoint{Transport: "TCP", Address: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port}
	rdma := closedEndpoint(t)
	rdma.Transport = "rdma"

	got := answeringEndpoints(context.Background(), []lvol.Endpoint{closedEndpoint(t), open, rdma})

	if !slices.Equal(got, []lvol.Endpoint{open, rdma}) {
		t.Errorf("connecting %+v, want the open TCP target and then the RDMA one", got)
	}
}

// closedEndpoint is a target on this host that refuses connections.
func closedEndpoint(t *testing.T) lvol.Endpoint {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = l.Close() }()
	return lvol.Endpoint{Transport: "tcp", Address: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach), review
// of #1278 — a volume deleted while it is still staged keeps its mount and
// loses its namespace. Healing it reattaches a subsystem the control plane
// removed, every pass, holding the volume's lock while the heal waits.
func TestADeletedPNFSVolumeIsNotHealed(t *testing.T) {
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)
	ns.pnfsConnectionFn = func(context.Context, string, map[string]string) (lvol.Connection, string, error) {
		return lvol.Connection{}, "", fmt.Errorf("the control plane refused: %w", controlplane.ErrVolumeNotFound)
	}
	parent := stashedAt(t, pnfsStagedContext())

	err := ns.HealPNFSStagingMount(context.Background(), filepath.Join(parent, pnfsTestHandle))
	if runner.called("heal") {
		t.Fatalf("healed a volume the control plane deleted; calls=%v", runner.calls)
	}
	if err == nil {
		t.Error("a heal of a deleted volume reported success")
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-client-path-loss-no-reattach), review
// of #1278 — after a failover the namespace carries the clone's UUID, not the
// handle's. Looked up by the handle, it is never found, so the primer healed a
// mount whose namespace was there on every pass, and never refreshed its alias.
func TestAFailedOverPNFSMountIsFoundByItsTargetLvol(t *testing.T) {
	const clone = "c1c1c1c1-0000-4000-8000-00000000c10e"
	real := namespaceIdentity
	namespaceIdentity = func(_ context.Context, _, lvolID string) (string, string, error) {
		if lvolID == clone {
			return "deadbeef", "/dev/nvme2n1", nil
		}
		return "", "", fmt.Errorf("no namespace with the UUID %q", lvolID)
	}
	t.Cleanup(func() { namespaceIdentity = real })
	aliases := deviceAliasRecording(t)

	vc := pnfsStagedContext()
	vc["targetLvolID"] = clone
	parent := filepath.Join(t.TempDir(), "plugins", "kubernetes.io", "csi", primeDriver, "9d88", "globalmount")
	if err := os.MkdirAll(parent, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := stashVolumeContext(vc, parent); err != nil {
		t.Fatal(err)
	}
	mountPoint := filepath.Join(parent, pnfsTestHandle)
	p := newLayoutPrimer(primeDriver)
	healed := healRecording(p)

	reconcileDeviceAliases(context.Background(), p, []nfsclient.Mount{pnfsMount(mountPoint, 6)})

	select {
	case <-healed:
		t.Error("healed a failed-over mount whose namespace is attached under the clone")
	case <-time.After(200 * time.Millisecond):
	}
	if len(*aliases) == 0 {
		t.Error("the failed-over mount's alias was not refreshed")
	}
}

// startTestGuardian starts a guardian that never ticks on its own and persists
// to a file the test reads back.
func startTestGuardian(t *testing.T, ctx context.Context) (*guardian.Guardian, string) {
	t.Helper()
	statePath := filepath.Join(t.TempDir(), "guardian.json")
	cfg := guardian.NewDefaultConfig("worker-3")
	cfg.StatePath = statePath
	cfg.PollInterval = time.Hour
	g, err := guardian.Start(ctx, cfg, sbkube.NewManager(fake.NewSimpleClientset()))
	if err != nil {
		t.Fatalf("start the guardian: %v", err)
	}
	return g, statePath
}

// guardianLvol is one lvol as the guardian persisted it.
type guardianLvol struct {
	PodUIDs  []string  `json:"podUIDs"`
	BrokenAt time.Time `json:"brokenAt"`
}

// guardianLvols reads back what the guardian persisted at statePath.
func guardianLvols(t *testing.T, statePath string) map[string]guardianLvol {
	t.Helper()
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read the guardian state: %v", err)
	}
	var state struct {
		Lvols map[string]guardianLvol `json:"lvols"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("parse the guardian state: %v", err)
	}
	return state.Lvols
}

// Regression: SFAM-2850 (2026-12-22-pnfs-guardian-heal), review of #1278 — a
// heal reattached the namespace in place, but the guardian kept the volume
// marked broken and deleted every opted-in pod using it on its next check,
// although the mount kept working. With a pod on the node that is not opted in,
// the entry never went away, and each replacement pod was deleted again.
func TestAHealedPNFSVolumeIsNoLongerBrokenForTheGuardian(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g, statePath := startTestGuardian(t, ctx)
	namespaceIdentityReturning(t, map[string][2]string{pnfsTestHandle: {"deadbeef", "/dev/nvme2n1"}})
	deviceAliasRecording(t)
	ns := newPNFSServer(t, newRecordingRunner())
	ns.AttachGuardian(g)
	parent := stashedAt(t, pnfsStagedContext())
	if _, err := ns.NodePublishVolume(ctx, pnfsPublishRequest(t, parent)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	g.MarkBrokenLvol(pvcTestLvol)

	if err := ns.HealPNFSStagingMount(ctx, filepath.Join(parent, pnfsTestHandle)); err != nil {
		t.Fatalf("heal: %v", err)
	}

	tracked, ok := guardianLvols(t, statePath)[pvcTestLvol]
	if !ok {
		t.Fatalf("the guardian stopped tracking the healed volume %s", pvcTestLvol)
	}
	if !tracked.BrokenAt.IsZero() {
		t.Errorf("the guardian still has the healed volume broken since %v: its pods would be restarted", tracked.BrokenAt)
	}
}

// The negative of the above: a heal that does not bring the namespace back
// leaves the volume broken, so an opted-in pod is still restarted.
func TestAPNFSVolumeWhoseHealFailsStaysBrokenForTheGuardian(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g, statePath := startTestGuardian(t, ctx)
	namespaceIdentityReturning(t, map[string][2]string{})
	deviceAliasRecording(t)
	ns := newPNFSServer(t, newRecordingRunner())
	ns.AttachGuardian(g)
	parent := stashedAt(t, pnfsStagedContext())
	if _, err := ns.NodePublishVolume(ctx, pnfsPublishRequest(t, parent)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	g.MarkBrokenLvol(pvcTestLvol)

	if err := ns.HealPNFSStagingMount(ctx, filepath.Join(parent, pnfsTestHandle)); err == nil {
		t.Fatal("a heal that found no namespace reported success")
	}

	if guardianLvols(t, statePath)[pvcTestLvol].BrokenAt.IsZero() {
		t.Error("a heal that failed cleared the guardian's broken mark")
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-guardian-heal), review of #1278 — a
// failed-over pNFS volume is tracked under its clone's lvol, and the unpublish
// released the handle's. The clone's entry outlived the pod, broken mark and
// all, and a later opted-in pod using the volume on the node was restarted for
// a failure it never saw.
func TestUnpublishingAFailedOverPNFSVolumeReleasesItsGuardianEntry(t *testing.T) {
	const clone = "c1c1c1c1-0000-4000-8000-00000000c10e"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g, statePath := startTestGuardian(t, ctx)
	ns := newPNFSServer(t, newRecordingRunner())
	// A pNFS publish binds the export and maps no device read-only, so there
	// is no mapping for the unpublish to remove.
	ns.deviceMapper = false
	ns.AttachGuardian(g)
	vc := pnfsStagedContext()
	vc["targetLvolID"] = clone
	parent := stashedAt(t, vc)
	req := pnfsPublishRequest(t, parent)
	req.VolumeContext = vc
	if _, err := ns.NodePublishVolume(ctx, req); err != nil {
		t.Fatalf("publish: %v", err)
	}
	g.MarkBrokenLvol(clone)

	if _, err := ns.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId:   pnfsTestHandle,
		TargetPath: req.TargetPath,
	}); err != nil {
		t.Fatalf("unpublish: %v", err)
	}

	if tracked, ok := guardianLvols(t, statePath)[clone]; ok {
		t.Errorf("the guardian still tracks the clone %s for pods %v after its only pod was unpublished",
			clone, tracked.PodUIDs)
	}
}

// pnfsThreePaths answers a heal's lookup with a namespace served over three
// paths, as a volume with a primary, a secondary, and a tertiary is.
func pnfsThreePaths(context.Context, string, map[string]string) (lvol.Connection, string, error) {
	endpoint := func(address string) lvol.Endpoint {
		return lvol.Endpoint{Transport: "tcp", Address: address, Port: 4420}
	}
	return lvol.Connection{
		NQN:       nqn.Make(pnfsTestCluster, pvcTestLvol),
		UUID:      pvcTestLvol,
		Endpoints: []lvol.Endpoint{endpoint("10.0.0.1"), endpoint("10.0.0.2"), endpoint("10.0.0.3")},
	}, nqn.Host("worker-3"), nil
}

// Regression: SFAM-2850 (2026-12-22-pnfs-guardian-heal), review of #1278 — the
// paths are connected one after another, each given up to
// nvmeof.DefaultPathTimeout, and a heal had 15 s in all: with the
// first two paths dead, the third was never tried, and the direct path came
// back only with the next background heal.
func TestAHealGivesEveryPathItsTurn(t *testing.T) {
	runner := newRecordingRunner()
	ns := newPNFSServer(t, runner)
	ns.pnfsConnectionFn = pnfsThreePaths
	namespaceIdentityReturning(t, map[string][2]string{pnfsTestHandle: {"deadbeef", "/dev/nvme2n1"}})
	deviceAliasRecording(t)
	parent := stashedAt(t, pnfsStagedContext())

	if err := ns.HealPNFSStagingMount(context.Background(), filepath.Join(parent, pnfsTestHandle)); err != nil {
		t.Fatalf("heal: %v", err)
	}

	if !runner.called("heal") {
		t.Fatalf("the namespace was never healed; calls=%v", runner.calls)
	}
	if want := 3 * nvmeof.DefaultPathTimeout; runner.healDeadline < want {
		t.Errorf("the heal of a namespace with three paths had %v, want at least %v", runner.healDeadline, want)
	}
}

// The primer's half of the same: the heal it starts in the background bounds
// itself by the namespace's paths, so the primer adds no shorter deadline.
func TestThePrimerLeavesAHealItsOwnBudget(t *testing.T) {
	namespaceIdentityReturning(t, map[string][2]string{})
	deviceAliasRecording(t)
	p := newLayoutPrimer(primeDriver)
	deadlines := make(chan time.Duration, 1)
	p.heal = func(ctx context.Context, _ string) error {
		left := time.Duration(0)
		if deadline, ok := ctx.Deadline(); ok {
			left = time.Until(deadline)
		}
		deadlines <- left
		return nil
	}

	reconcileDeviceAliases(context.Background(), p, []nfsclient.Mount{pnfsMount(stagingMount, 6)})

	select {
	case left := <-deadlines:
		if left != 0 {
			t.Errorf("the primer cut the heal off after %v, whatever the namespace's paths need", left)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a staged pNFS mount whose namespace is gone was never healed")
	}
}

// Regression: SFAM-2850 (2026-12-22-pnfs-guardian-heal), review of #1288 — the
// heal reattached the namespace under a new device name and left the old one
// recorded for the path-loss watch. Its next pass reported the old device gone
// and marked the volume broken after the heal had cleared the mark, so the
// guardian restarted pods that had recovered.
func TestAHealForgetsTheDeviceItReplaced(t *testing.T) {
	const gone, current = "/dev/nvme0n1", "/dev/nvme3n1"
	namespaceIdentityReturning(t, map[string][2]string{pnfsTestHandle: {"deadbeef", current}})
	deviceAliasRecording(t)
	initiator.MarkDevicePresent(gone, pvcTestLvol)
	t.Cleanup(func() { initiator.ForgetDevice(gone) })
	ns := newPNFSServer(t, newRecordingRunner())
	parent := stashedAt(t, pnfsStagedContext())

	if err := ns.HealPNFSStagingMount(context.Background(), filepath.Join(parent, pnfsTestHandle)); err != nil {
		t.Fatalf("heal: %v", err)
	}

	if watched, ok := initiator.WatchedLvol(gone); ok {
		t.Errorf("the device %s the heal replaced is still watched for %s: its removal would mark the healed volume broken",
			gone, watched)
	}
}
