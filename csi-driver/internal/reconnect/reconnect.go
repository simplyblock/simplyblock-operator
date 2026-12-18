// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package reconnect keeps this node's attached NVMe-oF paths matching what the
// control plane says they should be.
//
// It is the driver's repair loop rather than its attach path: it polls the
// local fabric, decides which subsystems are short of the redundancy they were
// published with, and reconnects or repairs what is missing. A volume whose
// device disappears entirely is reported upward instead, because no reconnect
// can fix a namespace the kernel has already removed.
package reconnect

import (
	"context"
	"fmt"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/simplyblock/atlas/nqn"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog"

	"github.com/simplyblock/csi-driver/internal/controlplane"
	"github.com/simplyblock/csi-driver/internal/fabric"
	"github.com/simplyblock/csi-driver/internal/initiator"
	sbkube "github.com/simplyblock/csi-driver/internal/kubernetes"
)

var (
	// expectedPathsMap caches, per NQN, how many NVMe-oF paths the subsystem
	// should have, so degradation is detected without querying the control
	// plane on every cycle. See resolveExpectedPathCount for how it is kept.
	expectedPathsMap = make(map[string]expectedPaths)
	expectedPathsMu  sync.Mutex

	// clock is time.Now; tests replace it.
	clock = time.Now

	// nodeHostNQNMu guards nodeHostNQNVal, this process's cached result of
	// NodeHostNQN.
	nodeHostNQNMu  sync.Mutex
	nodeHostNQNVal string
)

// NodeHostNQN returns this Kubernetes node's simplyblock-format host NQN
// (nqn.2014-08.io.simplyblock:uuid:<node.UID>), the identity DHCHAP and
// allowed_hosts pools authorize, and that the CSI driver must present on
// every connect to that node's volumes (see NodeStageVolume, which computes
// the same formula). It is a per-NODE constant, not a per-volume one: every
// lvol staged on this node shares the exact same value, since it depends
// only on this node's own UID. That makes it safe to cache indefinitely for
// the process's lifetime rather than tracking it per-lvolID. A per-lvolID
// cache would need eviction and, worse, would be silently wiped by any
// process restart (a csi-node pod restart, node reboot, OOM) for lvols that
// stay connected at the kernel level across it, reintroducing the very
// "reconnect drops the host identity" bug this exists to fix, just
// triggered by a different event. Recomputing this per-node value fresh on
// every process start has no such failure mode. A failed lookup is not
// cached, so the next call retries rather than getting stuck returning an
// empty string.
func NodeHostNQN(ctx context.Context, client kubernetes.Interface, nodeName string) string {
	nodeHostNQNMu.Lock()
	defer nodeHostNQNMu.Unlock()
	if nodeHostNQNVal != "" {
		return nodeHostNQNVal
	}
	node, err := client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		klog.Warningf("failed to resolve node %s for hostNQN: %v", nodeName, err)
		return ""
	}
	nodeHostNQNVal = nqn.Host(string(node.UID))
	return nodeHostNQNVal
}

// isManagedLvol reports whether lvolID is backed by a PersistentVolume
// provisioned by the given CSI driver. Only such lvols are reconnected, and
// benchmark and foreign (non-simplyblock, or other-driver) volumes are skipped.
func isManagedLvol(manager *sbkube.Manager, lvolID, driver string) bool {
	pv, err := manager.PersistentVolumeByLogicalVolumeID(context.Background(), lvolID)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Errorf("reconnect: failed to read PersistentVolume for lvolID %s: %v", lvolID, err)
		}
		return false
	}
	return pv.Spec.CSI != nil && pv.Spec.CSI.Driver == driver
}

// reconnectSubsystems runs one tick of the monitor: it repairs the paths of the
// subsystems it can see, then reports the volumes whose device the kernel
// removed.
//
// The report runs whatever the repair did. It reads sysfs rather than nvme-cli,
// so a device listing that failed or timed out does not hide a removal.
func reconnectSubsystems(markBroken func(lvolID string), manager *sbkube.Manager, driver, nodeName string) error {
	ctx := context.Background()
	err := reconcilePaths(ctx, manager, driver, nodeName)
	reportGoneDevices(ctx, markBroken)
	return err
}

// reconcilePaths reconnects the missing paths of every managed subsystem that
// is short of the redundancy it was published with.
func reconcilePaths(ctx context.Context, manager *sbkube.Manager, driver, nodeName string) error {

	// Resolved once per tick rather than once per degraded subsystem: it's
	// the same value for every lvol on this node (see NodeHostNQN), and this
	// keeps the guardian's poll loop from hitting the K8s API more than once
	// a cycle even when several subsystems need recovery at once.
	hostNQN := NodeHostNQN(ctx, manager.Client(), nodeName)

	devices, err := initiator.NVMeDevices(ctx)
	if err != nil {
		return fmt.Errorf("failed to get NVMe device paths: %v", err)
	}

	for _, device := range devices {
		subsystems, err := initiator.SubsystemsForDevice(ctx, device.DevicePath)
		if err != nil {
			klog.Errorf("failed to get subsystems for device %s: %v", device.DevicePath, err)
			continue
		}

		for _, host := range subsystems {
			for _, subsystem := range host.Subsystems {
				parsed, ok := nqn.Parse(subsystem.NQN)
				if !ok {
					continue
				}
				clusterID, nqnLvolID := parsed.ClusterID, parsed.LvolID
				// Prefer the sysfs UUID when available, since it always identifies the
				// exact namespace LVol. Falls back to the NQN-derived ID.
				lvolID := device.LvolID
				if lvolID == "" {
					lvolID = nqnLvolID
				}

				// Only act on lvols backed by a PV from this CSI driver. Skip
				// benchmark and foreign volumes.
				if !isManagedLvol(manager, lvolID, driver) {
					continue
				}

				// Only mark the device present once we have a confirmed lvolID,
				// so the cleanup loop never sees a device without a mapping.
				// TODO: replace devicePresentMap/deviceToLvolIDMap with a live
				// sysfs scan via atlas nvme.SysfsDeviceResolver once the atlas
				// connector is sufficiently tested, since these maps duplicate what
				// atlas already reads from /sys.
				initiator.MarkDevicePresent(device.DevicePath, lvolID)

				numActive := len(subsystem.Paths)
				if numActive == 0 {
					continue
				}

				expected := resolveExpectedPathCount(subsystem.NQN, clusterID, lvolID, numActive, hostNQN)

				needsRecovery := numActive < expected ||
					(expected > 1 && hasConnectingPath(subsystem.Paths))

				if !needsRecovery {
					continue
				}

				if !confirmSubsystemNeedsRecovery(ctx, &subsystem, device.DevicePath, numActive) {
					continue
				}

				klog.Infof("Degraded subsystem: NQN=%s active=%d expected=%d device=%s",
					subsystem.NQN, numActive, expected, device.DevicePath)

				if err := recoverPathsWithANA(clusterID, lvolID, device.DevicePath, subsystem.Paths, hostNQN); err != nil {
					klog.Errorf("failed to recover paths for lvolID %s: %v", lvolID, err)
				}
			}
		}
	}

	return nil
}

// reportGoneDevices reports every recorded device the kernel no longer has to
// markBroken, the guardian's entry point for a volume that lost every path.
func reportGoneDevices(ctx context.Context, markBroken func(lvolID string)) {
	missingDevices := initiator.PruneMissingDevices(ctx)
	goneLvols := make([]string, 0, len(missingDevices))
	for _, missing := range missingDevices {
		klog.Errorf(
			"Device %s is no longer present — all NVMe-oF connections were lost and the kernel removed the device (lvolID=%s)",
			missing.DevicePath,
			missing.LvolID,
		)
		goneLvols = append(goneLvols, missing.LvolID)
	}

	if markBroken != nil {
		for _, lvolID := range goneLvols {
			markBroken(lvolID)
		}
	}
}

func isAnyConnReachable(ctx context.Context, conns []*controlplane.LvolConnectResp) bool {
	for _, conn := range conns {
		if isTCPReachable(ctx, conn.IP, conn.Port) {
			return true
		}
	}
	return false
}

func isTCPReachable(ctx context.Context, ip string, port int) bool {
	d := net.Dialer{Timeout: 1 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", ip, port))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func isNodeOnline(ctx context.Context, client volumeClient, nodeID, ip string, port int) bool {
	status, err := client.StorageNodeStatus(ctx, nodeID)
	if err != nil {
		klog.Errorf("failed to fetch node status for node %s: %v", nodeID, err)
		return false
	}
	if status != "online" {
		return false
	}
	if ip != "" && port != 0 {
		if !isTCPReachable(ctx, ip, port) {
			klog.Infof("isNodeOnline: node %s API online but %s:%d not TCP-reachable", nodeID, ip, port)
			return false
		}
	}
	return true
}

// confirmSubsystemNeedsRecovery re-checks the subsystem 5 times over 5 seconds
// and returns true only if the path count remained stable at initialPathCount for
// all 5 checks. This debounces spurious triggers during normal ANA switchovers.
func confirmSubsystemNeedsRecovery(
	ctx context.Context,
	subsystem *initiator.Subsystem,
	devicePath string,
	initialPathCount int,
) bool {
	for i := 0; i < 5; i++ {
		recheck, err := initiator.SubsystemsForDevice(ctx, devicePath)
		if err != nil {
			klog.Errorf("failed to recheck subsystems for device %s: %v", devicePath, err)
			continue
		}

		found := false
		for _, h := range recheck {
			for _, s := range h.Subsystems {
				if s.NQN == subsystem.NQN {
					found = true
					if len(s.Paths) != initialPathCount {
						return false
					}
				}
			}
		}

		if !found {
			klog.Warningf("Subsystem %s not found during recheck, assuming it's gone", subsystem.NQN)
			return false
		}

		time.Sleep(1 * time.Second)
	}
	return true
}

// MonitorConnection monitors NVMe-oF connections and reconnects missing or
// IP-changed paths. Supports 1-path, 2-path, and 3-path volumes
// (1 optimized + up to 2 non-optimized).
const (
	monitorBaseInterval    = 3 * time.Second
	monitorJitter          = 500 * time.Millisecond
	monitorMaxBackoff      = 60 * time.Second
	monitorCircuitAfter    = 5
	monitorCircuitCooldown = 30 * time.Second
)

func MonitorConnection(markBroken func(lvolID string), manager *sbkube.Manager, driver, nodeName string) {
	var (
		consecutiveErrors int
		backoff           = monitorBaseInterval
	)

	for {
		err := reconnectSubsystems(markBroken, manager, driver, nodeName)
		if err != nil {
			consecutiveErrors++
			klog.Errorf("MonitorConnection error (%d consecutive): %v", consecutiveErrors, err)

			if consecutiveErrors >= monitorCircuitAfter {
				klog.Warningf(
					"MonitorConnection: circuit open after %d failures, cooling down for %s",
					consecutiveErrors,
					monitorCircuitCooldown,
				)
				time.Sleep(monitorCircuitCooldown)
				continue
			}

			// exponential backoff capped at monitorMaxBackoff
			backoff *= 2
			if backoff > monitorMaxBackoff {
				backoff = monitorMaxBackoff
			}
		} else {
			consecutiveErrors = 0
			backoff = monitorBaseInterval
		}

		jitter := time.Duration(rand.Int63n(int64(monitorJitter)))
		time.Sleep(backoff + jitter)
	}
}

// hasConnectingPath reports whether any path has State `connecting`.
// On a multipath volume this typically means a node's IP changed and the kernel
// is still trying to reach the old address.
func hasConnectingPath(paths []initiator.Path) bool {
	for _, p := range paths {
		if p.State == "connecting" {
			return true
		}
	}
	return false
}

// expectedPathsRefresh is how long a path count read from the control plane
// is trusted before it is read again.
const expectedPathsRefresh = 60 * time.Second

// expectedPaths is one NQN's cached path count and when the control plane last
// answered for it.
type expectedPaths struct {
	count   int
	fetched time.Time
}

// resolveExpectedPathCount returns the expected number of NVMe-oF paths for the
// given NQN.
//
// The control plane's connection list is the truth, and it changes while a
// volume stays attached: a volume created on a single-node seed cluster has one
// path, and gains a secondary when the cluster grows and the volume is made
// highly available. So the count is read from the control plane again once it
// is older than expectedPathsRefresh. Between reads it only grows with the
// paths seen active, which is what detects a lost path without a query on
// every tick.
//
// A count that was only ever read once would leave such a volume on its seed
// path for good: the kernel never connects the new secondary, and when the
// seed node fails the volume has no path left (1p1k8 ladder, 2026-12-17).
//
// A failed read keeps the cached count and waits a full interval before the
// next try, so an unreachable control plane is not asked on every tick.
func resolveExpectedPathCount(subsystemNQN, clusterID, lvolID string, currentActive int, hostNQN string) int {
	now := clock()

	expectedPathsMu.Lock()
	cached, exists := expectedPathsMap[subsystemNQN]
	if currentActive > cached.count {
		cached.count = currentActive
		expectedPathsMap[subsystemNQN] = cached
	}
	fresh := exists && now.Sub(cached.fetched) < expectedPathsRefresh
	expectedPathsMu.Unlock()

	if fresh {
		return cached.count
	}

	var conns []*controlplane.LvolConnectResp
	_, _, err := volumeClusters.lookup(context.Background(), clusterID, lvolID, func(c volumeClient) error {
		var qerr error
		conns, qerr = c.LvolConnections(context.Background(), lvolID, hostNQN)
		return qerr
	})

	expectedPathsMu.Lock()
	defer expectedPathsMu.Unlock()
	entry := expectedPathsMap[subsystemNQN]
	entry.fetched = now
	if err != nil {
		klog.Warningf("resolveExpectedPathCount: fetch error for NQN %s: %v", subsystemNQN, err)
	} else if len(conns) > 0 {
		if len(conns) != entry.count && exists {
			klog.Infof("resolveExpectedPathCount: NQN %s now expects %d paths (was %d)",
				subsystemNQN, len(conns), entry.count)
		}
		entry.count = len(conns)
	}
	expectedPathsMap[subsystemNQN] = entry
	return entry.count
}

func recoverPathsWithANA(clusterID, lvolID, devicePath string, activePaths []initiator.Path, hostNQN string) error {
	// The volume may have moved to another cluster since the subsystem was
	// attached; the resolver finds the cluster serving it (see clusterResolver).
	var nodeInfo *controlplane.NodeInfo
	sbcClient, _, err := volumeClusters.lookup(context.Background(), clusterID, lvolID, func(c volumeClient) error {
		var qerr error
		nodeInfo, qerr = c.VolumeNodeInfo(context.Background(), lvolID)
		return qerr
	})
	if err != nil {
		return fmt.Errorf("failed to fetch node info for lvol %s: %w", lvolID, err)
	}

	expectedConns, err := sbcClient.LvolConnections(context.Background(), lvolID, hostNQN)
	if err != nil {
		return fmt.Errorf("failed to fetch connections for lvol %s: %w", lvolID, err)
	}
	if len(expectedConns) == 0 {
		return fmt.Errorf("API returned no connections for lvol %s", lvolID)
	}

	subsystemNQN := expectedConns[0].Nqn
	expectedPathsMu.Lock()
	expectedPathsMap[subsystemNQN] = expectedPaths{count: len(expectedConns), fetched: clock()}
	expectedPathsMu.Unlock()

	ctrlLossTmo := initiator.DefaultCtrlLossTmo

	optConn := expectedConns[0]
	nonOptConns := expectedConns[1:]

	// Repair first, connect second, and the order is the point.
	//
	// A reconcile can only connect what is missing, and the failure that matters
	// most is not a missing controller: it is a controller that exists, is live,
	// and contributes no path to this namespace. `nvme connect` refuses it with
	// `already connected`, so a reconcile alone re-issues a connect that never
	// reaches the target and the volume stays below its published redundancy
	// indefinitely. Repairing that needs a teardown.
	//
	// Running the teardown before the reconciles makes it a repair instead of a
	// hole: whatever it removes, the two passes below connect again in this same
	// tick. It also stops the repair diagnosing a controller a reconcile created
	// microseconds earlier, which is how a healthy path was destroyed on
	// 2026-09-12 (the repair's connect grace covers the same race across ticks).
	//
	// What it tears down has to come out of activePaths before the passes run.
	// That slice is the snapshot the monitor took before this function was
	// called, and missingEndpoints counts an endpoint as attached on presence
	// alone, so a controller just torn down would still look attached and its
	// connect would be skipped.
	tornDown := fabric.HealMonitoredVolume(context.Background(), subsystemNQN, lvolID, expectedConns)
	activePaths = withoutEndpoints(activePaths, tornDown)

	activeOpt := filterByANA(activePaths, initiator.ANAStateOptimized)

	var activeNonOpt []initiator.Path
	for _, p := range activePaths {
		if initiator.ParseAddress(p.Address) != optConn.IP {
			activeNonOpt = append(activeNonOpt, p)
		}
	}

	reconcileOptimizedPath(sbcClient, nodeInfo, devicePath, optConn, activeOpt, ctrlLossTmo)
	reconcileNonOptimizedPaths(sbcClient, nodeInfo, devicePath, nonOptConns, activeNonOpt, ctrlLossTmo)

	return nil
}

//nolint:unparam // devicePath kept for parity with reconcileNonOptimizedPaths
func reconcileOptimizedPath(
	sbcClient volumeClient,
	nodeInfo *controlplane.NodeInfo,
	devicePath string,
	conn *controlplane.LvolConnectResp,
	active []initiator.Path,
	ctrlLossTmo int,
) {
	if len(active) == 0 {
		if !isNodeOnline(context.Background(), sbcClient, nodeInfo.NodeID, conn.IP, conn.Port) {
			klog.Infof("reconcileOptimizedPath: primary node %s not yet online, skipping", nodeInfo.NodeID)
			return
		}
		klog.Infof("reconcileOptimizedPath: connecting missing optimized path ip=%s", conn.IP)
		if err := initiator.ConnectViaNVMe(context.Background(), conn, ctrlLossTmo, 1); err != nil {
			klog.Errorf("reconcileOptimizedPath: connect to %s failed: %v", conn.IP, err)
		}
		return
	}

	activeIP := initiator.ParseAddress(active[0].Address)
	if activeIP == conn.IP {
		return
	}

	if !isNodeOnline(context.Background(), sbcClient, nodeInfo.NodeID, conn.IP, conn.Port) {
		klog.Infof(
			"reconcileOptimizedPath: primary node %s not yet online, skipping IP change reconnect",
			nodeInfo.NodeID,
		)
		return
	}
	if err := initiator.ConnectViaNVMe(context.Background(), conn, ctrlLossTmo, 1); err != nil {
		klog.Errorf("reconcileOptimizedPath: connect to new IP %s failed: %v", conn.IP, err)
	}
}

// reconcileNonOptimizedPaths handles connections[1..N] (secondary nodes).
// Works for both 2-path (1 secondary) and 3-path (2 secondaries).
//
//nolint:unparam // devicePath kept for parity with reconcileOptimizedPath
func reconcileNonOptimizedPaths(
	sbcClient volumeClient,
	nodeInfo *controlplane.NodeInfo,
	devicePath string,
	conns []*controlplane.LvolConnectResp,
	active []initiator.Path,
	ctrlLossTmo int,
) {
	if len(conns) == 0 {
		return
	}

	missing := missingEndpoints(conns, active)

	onlineSecondaries := 0
	totalSecondaries := 0
	for _, nodeID := range nodeInfo.Nodes {
		if nodeID == nodeInfo.NodeID {
			continue // skip primary
		}
		totalSecondaries++
		if isNodeOnline(context.Background(), sbcClient, nodeID, "", 0) {
			onlineSecondaries++
		}
	}
	if totalSecondaries > 0 && onlineSecondaries == 0 {
		klog.Infof("reconcileNonOptimizedPaths: all %d secondary node(s) offline, skipping", totalSecondaries)
		return
	}

	if len(conns) > 0 && !isAnyConnReachable(context.Background(), conns) {
		klog.Infof("reconcileNonOptimizedPaths: no secondary NVMe-oF endpoints TCP-reachable, skipping")
		return
	}

	for _, conn := range missing {
		if !isTCPReachable(context.Background(), conn.IP, conn.Port) {
			klog.Infof("reconcileNonOptimizedPaths: %s:%d not TCP-reachable, skipping", conn.IP, conn.Port)
			continue
		}
		klog.Infof("reconcileNonOptimizedPaths: connecting missing path %s:%d", conn.IP, conn.Port)
		if err := initiator.ConnectViaNVMe(context.Background(), conn, ctrlLossTmo, 1); err != nil {
			klog.Errorf("reconcileNonOptimizedPaths: connect to %s:%d failed: %v", conn.IP, conn.Port, err)
		}
	}
}

// missingEndpoints returns the published connections that have no controller attached,
// matching an expected endpoint against an attached one by address *and* port.
//
// The port is the whole point. A storage node listens for one subsystem on several ports,
// so 10.0.0.112:4426 and 10.0.0.112:4428 are different endpoints on one node, and
// matching on the address alone let any controller on a node stand in for every endpoint
// on it. A stale controller left at a port the control plane no longer publishes then
// read as `this node is already connected`, and the endpoint it does publish was never
// connected at all: the volume sat below its published redundancy for as long as the
// stale controller survived, with a reconcile running every tick and finding nothing to
// do.
//
// An attached endpoint the control plane no longer publishes is ignored rather than
// disconnected. An endpoint missing from the current answer is not necessarily
// gone, since a
// node in restart looks exactly the same, and tearing down a live data path on that
// evidence is not a decision to make from here. atlas diagnoses these as
// DefectStaleEndpoint and refuses to repair them unattended for the same reason. What
// bounds them is ctrl_loss_tmo, which is why DefaultCtrlLossTmo is a minute.
//
// A controller that is attached but cannot serve, whether stuck connecting or live and
// exporting no namespace, still counts as attached here, and deliberately: connecting
// its endpoint again would add a second controller for one endpoint rather than replace
// the broken one. Those are repaired by tearing them down, which HealMonitoredVolume does
// through atlas before the reconcile passes, and reconnected by those passes in the same
// tick once withoutEndpoints has taken them out of the snapshot.
func missingEndpoints(conns []*controlplane.LvolConnectResp, active []initiator.Path) []*controlplane.LvolConnectResp {
	attached := make(map[string]bool, len(active))
	for _, p := range active {
		if ip, port := parseEndpoint(p.Address); ip != "" && port != "" {
			attached[net.JoinHostPort(ip, port)] = true
		}
	}

	missing := make([]*controlplane.LvolConnectResp, 0, len(conns))
	for _, conn := range conns {
		if !attached[net.JoinHostPort(conn.IP, strconv.Itoa(conn.Port))] {
			missing = append(missing, conn)
		}
	}
	return missing
}

// withoutEndpoints drops the paths whose endpoint is in the given "ip:port" list. It
// takes a repair's teardown out of the path snapshot the monitor captured before the
// repair ran, so the reconcile that follows in the same tick sees the endpoint as
// missing and connects it again.
func withoutEndpoints(paths []initiator.Path, endpoints []string) []initiator.Path {
	if len(endpoints) == 0 {
		return paths
	}
	gone := make(map[string]bool, len(endpoints))
	for _, e := range endpoints {
		gone[e] = true
	}
	kept := make([]initiator.Path, 0, len(paths))
	for _, p := range paths {
		ip, port := parseEndpoint(p.Address)
		if ip != "" && port != "" && gone[net.JoinHostPort(ip, port)] {
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

// parseEndpoint splits an NVMe controller address attribute into its target address and
// port: the two halves that together identify one endpoint.
func parseEndpoint(address string) (ip, port string) {
	for _, part := range strings.Split(address, ",") {
		switch {
		case strings.HasPrefix(part, "traddr="):
			ip = strings.TrimPrefix(part, "traddr=")
		case strings.HasPrefix(part, "trsvcid="):
			port = strings.TrimPrefix(part, "trsvcid=")
		}
	}
	return ip, port
}

// filterByANA returns the subset of paths whose ANAState matches anaState.
func filterByANA(paths []initiator.Path, anaState string) []initiator.Path {
	var result []initiator.Path
	for _, p := range paths {
		if p.ANAState == anaState {
			result = append(result, p)
		}
	}
	return result
}
