// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The alerts on state that can be resolved. A failed device, an offline node, a
// degraded cluster, a fenced worker: each is announced by an event when it
// starts, and the event expires within the hour while the state lasts until
// something fixes it. The operator and the management API both hold that state
// in gauges, so these rules alert for as long as it lasts and resolve with it.
//
// Transitions with no resolution (a volume created, a node added) are events
// only, and have no rule here.
//
// The rules read four sources the install's Prometheus scrapes:
//
//   - the operator's /metrics (operatorMetricsMonitor): the state of the CRs,
//     labeled with the CR names (cluster, node, device, pool);
//   - the management API's /api/v2/metrics (the simplyblock_metrics job): the
//     control plane's own status words, labeled with its ids (cluster,
//     cluster_name, snode, hostname, device, pool_name), listed in
//     controlPlaneMetrics;
//   - each management API pod's /_meta/metrics (the simplyblock_api job): the
//     API's own requests, by route and answer class (api_request_alerts.go);
//   - the pNFS metadata server's guest, through its pod: what its clients do,
//     labeled with the control plane's cluster id.
//
// Where both carry a state, the rule reads the one that cannot hide it. The
// StorageCluster phase shows Rebalancing or Shrinking over Degraded, and
// Suspended for a shutdown, so the cluster's degraded, read-only and suspended
// alerts read the control plane's status instead.

package controlplane

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// stateRulesName is the PrometheusRule holding the state alerts.
const stateRulesName = "simplyblock-state"

// The thresholds that are not a state of their own.
const (
	// poolFullRatio is the share of a capacity-limited pool's limit in use.
	poolFullRatio = 0.9
	// deviceLatencyThresholdSeconds is a device's mean read or write latency
	// over five minutes. NVMe devices answer in well under a millisecond, so
	// 50 ms is a device in trouble, not a busy one.
	deviceLatencyThresholdSeconds = 0.05
	// deviceLatencyMinIOPS keeps an idle device's one slow request from
	// paging.
	deviceLatencyMinIOPS = 1
	// backupWindow is how long a backup policy may fail without one success.
	backupWindow = "6h"
	// deviceNearlyFullDefaultRatio is the device threshold where the cluster
	// sets no capacity warning: the DeviceNearlyFull event's default
	// (node.DefaultNearlyFullPercent), which an external test holds it to.
	deviceNearlyFullDefaultRatio = 0.8
	// pnfsMDSBytesPerMinute is the data a pNFS client may send through the
	// metadata server: what the server's own log tolerates (mdsDataThreshold
	// in csi-driver/internal/mds/agent). A direct client sends next to none.
	pnfsMDSBytesPerMinute = 1 << 20
)

// controlPlaneMetrics are the management API's metrics the rules read
// (sbcli simplyblock_web/api/v2/metrics.py). The operator cannot check their
// names, so each is listed here once, where TestEveryStateAlertReadsAMetricThatExists
// holds every rule to the list.
var controlPlaneMetrics = []string{
	"simplyblock_cluster_status",
	"simplyblock_snode_status",
	"simplyblock_snode_health_check",
	"simplyblock_device_status",
	"simplyblock_device_health_check",
	"simplyblock_device_read_latency_ticks_total",
	"simplyblock_device_read_operations_total",
	"simplyblock_device_write_latency_ticks_total",
	"simplyblock_device_write_operations_total",
	"simplyblock_device_tick_rate_hertz",
	"simplyblock_device_size_used_bytes",
	"simplyblock_device_size_total_bytes",
	"simplyblock_cluster_capacity_warning_threshold_ratio",
	"simplyblock_pool_status",
	"simplyblock_lvol_status",
	"simplyblock_replication_rpo_violation",
	"simplyblock_alert_firing",
	"simplyblock_alert_evaluation_failed",
}

// isOne is a one-per-value gauge's series for any of values.
func isOne(metric, label string, values ...string) string {
	if len(values) == 1 {
		return fmt.Sprintf(`%s{%s=%q} == 1`, metric, label, values[0])
	}
	return fmt.Sprintf(`%s{%s=~%q} == 1`, metric, label, strings.Join(values, "|"))
}

// The CR phases and verdicts the rules name, from the API types, so a renamed
// phase breaks the build rather than silencing an alert.
func nodePhases(p ...simplyblockv1alpha2.StorageNodePhase) []string           { return strs(p) }
func devicePhases(p ...simplyblockv1alpha2.StorageDevicePhase) []string       { return strs(p) }
func clusterPhases(p ...simplyblockv1alpha2.StorageClusterPhase) []string     { return strs(p) }
func poolPhases(p ...simplyblockv1alpha2.StoragePoolPhase) []string           { return strs(p) }
func storePhases(p ...simplyblockv1alpha2.ObjectStorePhase) []string          { return strs(p) }
func smartVerdicts(v ...simplyblockv1alpha2.DeviceSMARTVerdict) []string      { return strs(v) }
func perfVerdicts(v ...simplyblockv1alpha2.DevicePerformanceVerdict) []string { return strs(v) }
func remediationPhases(p ...simplyblockv1alpha2.StorageFenceRemediationPhase) []string {
	return strs(p)
}

func strs[T ~string](in []T) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = string(v)
	}
	return out
}

func storageNodeAlerts() []any {
	const phase = "simplyblock_storagenode_phase_state"
	return []any{
		alertRule("SimplyblockStorageNodeFailed",
			isOne(phase, "phase", nodePhases(simplyblockv1alpha2.StorageNodePhaseFailed)...),
			"1m", "critical",
			"Storage node {{ $labels.node }} of cluster {{ $labels.cluster }} has failed",
			"The control plane reports storage node {{ $labels.node }} failed. Its devices serve nothing, and the "+
				"cluster runs with less redundancy until the node is restarted or replaced. The StorageNode's events "+
				"and the SPDK pod's logs on its worker say why; a StorageNodeOps Restart brings it back."),
		alertRule("SimplyblockStorageNodeOffline",
			isOne(phase, "phase", nodePhases(simplyblockv1alpha2.StorageNodePhaseOffline)...),
			"5m", "critical",
			"Storage node {{ $labels.node }} of cluster {{ $labels.cluster }} is offline",
			"Storage node {{ $labels.node }} has been offline for 5 minutes, longer than a restart takes. "+
				"Its volumes are served by their secondaries, and one more loss may leave data unreachable. "+
				"Check the worker, the SPDK pod and the storage-node agent on it."),
		alertRule("SimplyblockStorageNodeDegraded",
			isOne(phase, "phase", nodePhases(simplyblockv1alpha2.StorageNodePhaseDegraded)...),
			"10m", "warning",
			"Storage node {{ $labels.node }} of cluster {{ $labels.cluster }} is degraded",
			"Storage node {{ $labels.node }} has been degraded for 10 minutes: it serves, with part of its devices "+
				"or connections lost. The StorageNode's status and its StorageDevices say which."),
		alertRule("SimplyblockStorageNodeNotProvisioned",
			isOne(phase, "phase", nodePhases(simplyblockv1alpha2.StorageNodePhasePending,
				simplyblockv1alpha2.StorageNodePhaseProvisioning)...),
			"30m", "warning",
			"Storage node {{ $labels.node }} has been {{ $labels.phase }} for 30 minutes",
			"Storage node {{ $labels.node }} of cluster {{ $labels.cluster }} has not come online in 30 minutes. "+
				"Its status.step says where it stopped, and its events say why."),
		alertRule("SimplyblockStorageNodeImagesOutOfDate",
			`simplyblock_storagenode_images_out_of_date_state == 1`,
			"2h", "warning",
			"Storage node {{ $labels.node }} runs images other than its desired ones",
			"Storage node {{ $labels.node }} of cluster {{ $labels.cluster }} has run images other than its desired "+
				"ones for 2 hours, so an upgrade is half done. A StorageClusterOps RollingRestart with "+
				"selection OutOfDate restarts the nodes that need it."),
		alertRule("SimplyblockStorageNodeNetworkDetached",
			`simplyblock_storagenode_network_attached_state == 0`,
			"10m", "warning",
			"Network {{ $labels.network }} is not attached on storage node {{ $labels.node }}",
			"Network {{ $labels.network }} declared for storage node {{ $labels.node }} of cluster "+
				"{{ $labels.cluster }} has not been attached and verified for 10 minutes. "+
				"The StorageNode's status.network says what is wrong."),
		alertRule("SimplyblockStorageNodeHostUnreachable",
			`simplyblock_storagenode_network_host_reachable_state == 0`,
			"10m", "warning",
			"The host cannot reach storage node {{ $labels.node }} on network {{ $labels.network }}",
			"The worker of storage node {{ $labels.node }} cannot reach the node's SPDK address on network "+
				"{{ $labels.network }}, so volumes attached through it from that host fail. "+
				"Check the network attachment and the host's routes."),
		alertRule("SimplyblockStorageNodeDrainBlocked",
			// A pinned volume fails the removal at once, which clears the
			// gauge; an unmanaged one holds the drain until it is removed.
			`simplyblock_storagenode_drain_blocked_volumes_count{reason="unmanaged"} > 0`,
			"5m", "warning",
			"A node removal in cluster {{ $labels.cluster }} is blocked by {{ $value }} unmanaged volumes",
			"A StorageNodeOps removal in cluster {{ $labels.cluster }} has been blocked for 5 minutes by volumes no "+
				"PersistentVolume accounts for, which it cannot move. It fails at its step deadline unless they are "+
				"removed by hand. The StorageNodeOps' status.message names them."),
		alertRule("SimplyblockStorageNodeHealthCheckFailed",
			`simplyblock_snode_health_check == 0 and on (cluster, snode) simplyblock_snode_status{status="online"} == 1`,
			"10m", "warning",
			"Storage node {{ $labels.hostname }} fails its health check while online",
			"The control plane reports storage node {{ $labels.snode }} ({{ $labels.hostname }}) of cluster "+
				"{{ $labels.cluster_name }} online, but its health check has failed for 10 minutes: an lvstore, "+
				"a connection or a bdev it should have is missing. The control plane's node check says which."),
	}
}

func storageDeviceAlerts() []any {
	const phase = "simplyblock_storagedevice_phase_state"
	latency := func(op string) string {
		return fmt.Sprintf(`rate(simplyblock_device_%[1]s_latency_ticks_total[5m]) / rate(simplyblock_device_%[1]s_operations_total[5m])`+
			` / simplyblock_device_tick_rate_hertz > %[2]g and rate(simplyblock_device_%[1]s_operations_total[5m]) > %[3]d`,
			op, deviceLatencyThresholdSeconds, deviceLatencyMinIOPS)
	}
	return []any{
		alertRule("SimplyblockStorageDeviceFailed",
			isOne(phase, "phase", devicePhases(simplyblockv1alpha2.StorageDevicePhaseFailed)...),
			"1m", "critical",
			"Device {{ $labels.device }} on storage node {{ $labels.node }} has failed",
			"Storage device {{ $labels.device }} on node {{ $labels.node }} of cluster {{ $labels.cluster }} has "+
				"failed. Erasure coding keeps its data readable, with one loss fewer to spare, until the data is "+
				"migrated off it. Replace the device; the StorageDevice's events say what failed."),
		alertRule("SimplyblockStorageDeviceDegraded",
			isOne(phase, "phase", devicePhases(simplyblockv1alpha2.StorageDevicePhaseDegraded,
				simplyblockv1alpha2.StorageDevicePhaseUnknown)...),
			"10m", "warning",
			"Device {{ $labels.device }} on storage node {{ $labels.node }} is {{ $labels.phase }}",
			"Storage device {{ $labels.device }} on node {{ $labels.node }} of cluster {{ $labels.cluster }} has been "+
				"{{ $labels.phase }} for 10 minutes. A device whose state cannot be read may serve nothing."),
		alertRule("SimplyblockStorageDeviceSMARTFailing",
			isOne("simplyblock_storagedevice_smart_state", "verdict", smartVerdicts(simplyblockv1alpha2.DeviceSMARTFailing)...),
			"5m", "critical",
			"Device {{ $labels.device }} on storage node {{ $labels.node }} is failing by SMART",
			"The SMART data of storage device {{ $labels.device }} on node {{ $labels.node }} says it is failing: "+
				"critical warnings, spare below its threshold, or media errors. Plan its replacement before it fails."),
		alertRule("SimplyblockStorageDeviceSMARTWarning",
			isOne("simplyblock_storagedevice_smart_state", "verdict", smartVerdicts(simplyblockv1alpha2.DeviceSMARTWarning)...),
			"30m", "warning",
			"Device {{ $labels.device }} on storage node {{ $labels.node }} has a SMART warning",
			"The SMART data of storage device {{ $labels.device }} on node {{ $labels.node }} has carried a warning "+
				"for 30 minutes, such as wear or temperature. The StorageDevice's status.health has the readings."),
		alertRule("SimplyblockStorageDeviceSlow",
			isOne("simplyblock_storagedevice_performance_state", "verdict", perfVerdicts(simplyblockv1alpha2.DevicePerformanceSlow)...),
			"30m", "warning",
			"Device {{ $labels.device }} on storage node {{ $labels.node }} is slower than its peers",
			"Storage device {{ $labels.device }} on node {{ $labels.node }} has been assessed slow against the "+
				"devices of its fleet for 30 minutes, and every stripe it holds is as slow as it is. "+
				"simplyblock_storagedevice_relative_latency_count says by how much."),
		alertRule("SimplyblockStorageDeviceHealthCheckFailed",
			`simplyblock_device_health_check == 0 and on (cluster, snode, device) simplyblock_device_status{status="online"} == 1`,
			"10m", "warning",
			"Device {{ $labels.device }} fails its health check while online",
			"The control plane reports device {{ $labels.device }} on node {{ $labels.snode }} of cluster "+
				"{{ $labels.cluster_name }} online, but its health check has failed for 10 minutes: a bdev of its "+
				"stack is missing."),
		alertRule("SimplyblockStorageDeviceReadLatencyHigh",
			latency("read"),
			"15m", "warning",
			"Reads from device {{ $labels.device }} take {{ $value | humanizeDuration }}",
			"The mean read latency of device {{ $labels.device }} on node {{ $labels.snode }} of cluster "+
				"{{ $labels.cluster_name }} has been over 50 ms for 15 minutes. Check the device's SMART data and "+
				"the node's CPU."),
		alertRule("SimplyblockStorageDeviceNearlyFull",
			// The cluster's capacity warning, or the event's default where it
			// sets none. The device and the cluster series both carry the
			// management API's cluster id.
			fmt.Sprintf(`simplyblock_device_size_used_bytes / simplyblock_device_size_total_bytes`+
				` >= on (cluster) group_left ()`+
				` ((simplyblock_cluster_capacity_warning_threshold_ratio > 0)`+
				` or (simplyblock_cluster_capacity_warning_threshold_ratio * 0 + %g))`, deviceNearlyFullDefaultRatio),
			"15m", "warning",
			"Device {{ $labels.device }} is {{ $value | humanizePercentage }} full",
			"Device {{ $labels.device }} on node {{ $labels.snode }} of cluster {{ $labels.cluster_name }} has held "+
				"more than the cluster's capacity warning threshold for 15 minutes. Add capacity, or rebalance "+
				"the cluster so the device holds less."),
		alertRule("SimplyblockStorageDeviceWriteLatencyHigh",
			latency("write"),
			"15m", "warning",
			"Writes to device {{ $labels.device }} take {{ $value | humanizeDuration }}",
			"The mean write latency of device {{ $labels.device }} on node {{ $labels.snode }} of cluster "+
				"{{ $labels.cluster_name }} has been over 50 ms for 15 minutes. Check the device's SMART data and "+
				"the node's CPU."),
	}
}

func storageClusterAlerts() []any {
	const phase = "simplyblock_storagecluster_phase_state"
	return []any{
		alertRule("SimplyblockStorageClusterUnavailable",
			isOne(phase, "phase", clusterPhases(simplyblockv1alpha2.StorageClusterPhaseUnavailable)...),
			"1m", "critical",
			"Cluster {{ $labels.cluster }} is unavailable",
			"StorageCluster {{ $labels.cluster }} is not serving, and nobody asked for it to stop. "+
				"Its status.status has the control plane's word, and its events and conditions say why."),
		alertRule("SimplyblockStorageClusterSuspended",
			`simplyblock_cluster_status{status="suspended"} == 1`,
			"1m", "critical",
			"Cluster {{ $labels.cluster_name }} is suspended",
			"The control plane reports cluster {{ $labels.cluster_name }} suspended: it serves no I/O. "+
				"It suspends itself when too many nodes are lost, and on a shutdown; silence the alert for a "+
				"planned shutdown."),
		alertRule("SimplyblockStorageClusterReadOnly",
			`simplyblock_cluster_status{status="read_only"} == 1`,
			"1m", "critical",
			"Cluster {{ $labels.cluster_name }} is read-only",
			"The control plane reports cluster {{ $labels.cluster_name }} read-only: writes fail, usually because "+
				"its capacity is exhausted. Free or add capacity."),
		alertRule("SimplyblockStorageClusterDegraded",
			`simplyblock_cluster_status{status="degraded"} == 1`,
			"5m", "warning",
			"Cluster {{ $labels.cluster_name }} is degraded",
			"The control plane has reported cluster {{ $labels.cluster_name }} degraded for 5 minutes: it serves, "+
				"with less redundancy than it was built for. The node and device alerts say what was lost."),
		alertRule("SimplyblockStorageClusterNotProvisioned",
			isOne(phase, "phase", clusterPhases(simplyblockv1alpha2.StorageClusterPhasePending,
				simplyblockv1alpha2.StorageClusterPhaseCreating, simplyblockv1alpha2.StorageClusterPhaseProvisioning,
				simplyblockv1alpha2.StorageClusterPhaseActivating)...),
			"1h", "warning",
			"Cluster {{ $labels.cluster }} has been {{ $labels.phase }} for an hour",
			"StorageCluster {{ $labels.cluster }} has not come online in an hour. Its status and events say "+
				"which step it is waiting on."),
	}
}

// volumeAlerts is the alert on a volume itself. A volume has no object here
// (a PersistentVolume is the CSI driver's), so the rule reads the management
// API, whose series name the volume, its pool and the claim it serves.
//
// The control plane marks a volume offline when it gives up on an operation
// on it. Today that is a delete its storage node refuses: the volume is left
// behind with an I/O error flagged and keeps its space. A node or a cluster
// that is down leaves its volumes' status as it was, and has its own alerts.
// So it is a warning: a volume somebody has to clean up, not a workload down.
func volumeAlerts() []any {
	return []any{
		alertRule("SimplyblockVolumeOffline",
			`simplyblock_lvol_status{status="offline"} == 1`,
			"5m", "warning",
			"Volume {{ $labels.lvol_name }} of cluster {{ $labels.cluster_name }} is offline",
			"The control plane has reported volume {{ $labels.lvol_name }} ({{ $labels.lvol }}) in pool "+
				"{{ $labels.pool_name }} of cluster {{ $labels.cluster_name }} offline for 5 minutes"+
				"{{ if $labels.pvc_name }}; it belongs to the claim {{ $labels.pvc_name }}{{ end }}. "+
				"It gave up on an operation on the volume, usually a delete the storage node refused, and the "+
				"volume serves no I/O and keeps its space. The cluster's event log has the change to offline; "+
				"the error itself is in the log of the lvol-monitor container of "+ComponentMonitoring+"."),
	}
}

func storagePoolAlerts() []any {
	return []any{
		alertRule("SimplyblockStoragePoolInactive",
			`simplyblock_pool_status{status="inactive"} == 1`,
			"5m", "warning",
			"Pool {{ $labels.pool_name }} of cluster {{ $labels.cluster_name }} is inactive",
			"The control plane has reported pool {{ $labels.pool_name }} inactive for 5 minutes: no volume can be "+
				"created in it."),
		alertRule("SimplyblockStoragePoolNearlyFull",
			fmt.Sprintf(`simplyblock_storagepool_used_bytes / simplyblock_storagepool_capacity_bytes >= %g`+
				` and simplyblock_storagepool_capacity_bytes > 0`, poolFullRatio),
			"15m", "warning",
			"Pool {{ $labels.pool }} is {{ $value | humanizePercentage }} full",
			"StoragePool {{ $labels.pool }} of cluster {{ $labels.cluster }} has used over 90% of its capacity "+
				"limit for 15 minutes; a volume that needs more space is refused once it is full. "+
				"Raise spec.limits.capacity or free space."),
		alertRule("SimplyblockStoragePoolFullyProvisioned",
			`simplyblock_storagepool_provisioned_bytes >= simplyblock_storagepool_capacity_bytes`+
				` and simplyblock_storagepool_capacity_bytes > 0`,
			"5m", "warning",
			"Pool {{ $labels.pool }} has promised its whole capacity limit",
			"The volumes of StoragePool {{ $labels.pool }} in cluster {{ $labels.cluster }} have been promised its "+
				"whole capacity limit for 5 minutes, however little they hold, so a new claim on the pool is not "+
				"satisfied. Raise spec.limits.capacity, or delete volumes the pool no longer needs."),
		alertRule("SimplyblockStoragePoolNotReady",
			isOne("simplyblock_storagepool_phase_state", "phase", poolPhases(simplyblockv1alpha2.StoragePoolPhasePending)...),
			"30m", "warning",
			"Pool {{ $labels.pool }} has been Pending for 30 minutes",
			"StoragePool {{ $labels.pool }} of cluster {{ $labels.cluster }} has not become ready in 30 minutes. "+
				"Its events say why."),
	}
}

func platformAlerts() []any {
	return []any{
		alertRule("SimplyblockControlPlaneNotReady",
			`simplyblock_controlplane_ready_state == 0`,
			"5m", "critical",
			"The simplyblock control plane does not answer",
			"The control plane's readiness probe has failed for 5 minutes. Volumes are not provisioned, "+
				"nodes are not restarted and failures are not acted on until it answers. "+
				"Check the management API pods and FoundationDB; the ControlPlane's status says which component "+
				"is not ready."),
		alertRule("SimplyblockControlPlaneComponentNotReady",
			`simplyblock_controlplane_component_ready_count < simplyblock_controlplane_component_desired_count`,
			"10m", "warning",
			"Control-plane component {{ $labels.component }} runs short of replicas",
			"Control-plane component {{ $labels.component }} has had fewer ready replicas than it should for "+
				"10 minutes, so the ControlPlane is Degraded (essential: {{ $labels.essential }}). "+
				"The ControlPlane's status.components has the counts; the component's pods and events say why."),
		alertRule("SimplyblockSuperclusterMemberNotServing",
			`simplyblock_supercluster_member_count{state="notServing"} > 0`,
			"5m", "warning",
			"{{ $value }} members of supercluster {{ $labels.supercluster }} do not serve",
			"Supercluster {{ $labels.supercluster }} has run on fewer members than it was built with for 5 minutes. "+
				"Placement does not choose a member that does not serve. The member clusters' alerts say why."),
		alertRule("SimplyblockCSIControllerDown",
			`simplyblock_simplyblockdriver_controller_ready_state == 0`,
			"5m", "critical",
			"The simplyblock CSI controller is down",
			"No CSI controller replica has served for 5 minutes, so volumes are not provisioned, attached, "+
				"resized or snapshotted. Check the simplyblock-csi-controller pods and their events."),
		alertRule("SimplyblockCSINodePluginsNotReady",
			`simplyblock_simplyblockdriver_nodes_ready_count < simplyblock_simplyblockdriver_nodes_expected_count`,
			"15m", "warning",
			"Not every worker runs a ready CSI node plugin",
			"For 15 minutes, fewer workers have run a ready simplyblock CSI node plugin than should. "+
				"A pod with a simplyblock volume cannot start on such a worker. "+
				"Check the simplyblock-csi-node DaemonSet."),
		alertRule("SimplyblockObjectStoreDegraded",
			isOne("simplyblock_objectstore_phase_state", "phase", storePhases(simplyblockv1alpha2.ObjectStorePhaseDegraded)...),
			"10m", "warning",
			"Object store {{ $labels.objectstore }} is degraded",
			"ObjectStore {{ $labels.objectstore }} has been degraded for 10 minutes: fewer gateway replicas serve "+
				"than it asks for. simplyblock_objectstore_ready_replicas_count says how many."),
	}
}

func dataProtectionAlerts() []any {
	completions := func(result string) string {
		return fmt.Sprintf(`sum by (cluster, policy) (increase(simplyblock_storagebackup_completions_total{result=%q}[%s])) > 0`,
			result, backupWindow)
	}
	return []any{
		alertRule("SimplyblockReplicationRPOViolated",
			`max by (cluster, lvol, lvol_name, pvc_name, policy_name, peer_cluster) (simplyblock_replication_rpo_violation) == 1`,
			"5m", "warning",
			"Replication of {{ $labels.pvc_name }} is behind its RPO",
			"The last replicated point of volume {{ $labels.lvol }} ({{ $labels.pvc_name }}) on cluster "+
				"{{ $labels.peer_cluster }} has been older than the RPO of policy {{ $labels.policy_name }} "+
				"for 5 minutes, so a failover now would lose more than the policy allows."),
		alertRule("SimplyblockBackupsFailing",
			fmt.Sprintf(`(%s) unless (%s)`, completions("failed"), completions("succeeded")),
			"15m", "warning",
			"Backups of policy {{ $labels.policy }} keep failing",
			"Backups of policy {{ $labels.policy }} on cluster {{ $labels.cluster }} have failed, and none has "+
				"succeeded, in the last 6 hours. The newest restorable backup grows older with each failure. "+
				"The failed StorageBackups' status and events say why."),
	}
}

func fencingAlerts() []any {
	const arbitration = "simplyblock_storagecluster_arbitration_state"
	const blocked = "simplyblock_storagecluster_arbitration_blocked_state"
	const remediation = "simplyblock_storagefenceremediation_phase_state"
	return []any{
		alertRule("SimplyblockWorkerFenced",
			`simplyblock_storagecluster_node_fenced_state == 1`,
			"1m", "warning",
			"Worker {{ $labels.worker }} is fenced by the two-node arbiter",
			"The two-node arbiter of cluster {{ $labels.cluster }} has fenced worker {{ $labels.worker }}: the "+
				"storage-fenced taint keeps workloads off it until the cluster is steady again. "+
				"The StorageCluster's status.arbitration says why."),
		alertRule("SimplyblockArbitrationPartitioned",
			isOne(arbitration, "state", "partitioned", "degraded"),
			"5m", "critical",
			"The two-node arbiter of cluster {{ $labels.cluster }} is {{ $labels.state }}",
			"The two nodes of cluster {{ $labels.cluster }} have not seen each other for 5 minutes "+
				"(arbiter state {{ $labels.state }}), and the cluster runs on one of them."),
		alertRule("SimplyblockArbitrationUnsettled",
			isOne(arbitration, "state", "deciding", "healing"),
			"30m", "warning",
			"The two-node arbiter of cluster {{ $labels.cluster }} has been {{ $labels.state }} for 30 minutes",
			"The two-node arbiter of cluster {{ $labels.cluster }} has not returned to steady in 30 minutes."),
		alertRule("SimplyblockArbitrationRecordUnreadable",
			fmt.Sprintf(`%s{reason="record_unreadable"} == 1`, blocked),
			"5m", "critical",
			"The arbitration record of cluster {{ $labels.cluster }} cannot be read",
			"The operator has not been able to read the two-node arbitration record of cluster "+
				"{{ $labels.cluster }} for 5 minutes, so it cannot follow a verdict: a node that should be fenced "+
				"is not. The StorageCluster's status.arbitration.message has the error."),
		alertRule("SimplyblockArbitrationCannotRun",
			fmt.Sprintf(`%s{reason=~"no_record|needs_two_nodes"} == 1`, blocked),
			"15m", "warning",
			"Two-node arbitration cannot run on cluster {{ $labels.cluster }} ({{ $labels.reason }})",
			"Two-node arbitration is on for cluster {{ $labels.cluster }} but has not run for 15 minutes: "+
				"the control plane holds no record yet, or the cluster does not have exactly two storage nodes."),
		alertRule("SimplyblockFenceRemediationBlocked",
			isOne(remediation, "phase", remediationPhases(simplyblockv1alpha2.StorageFenceRemediationBlocked)...),
			"5m", "critical",
			"Remediation of worker {{ $labels.worker }} is blocked",
			"StorageFenceRemediation {{ $labels.remediation }} will not taint worker {{ $labels.worker }} out of "+
				"service, because volumes of other CSI drivers are attached and would be force-detached unfenced. "+
				"Its pods stay stuck until they are detached or spec.allowForeignVolumes is set."),
		alertRule("SimplyblockFenceRemediationPending",
			isOne(remediation, "phase", remediationPhases(simplyblockv1alpha2.StorageFenceRemediationPending)...),
			"15m", "warning",
			"Remediation of worker {{ $labels.worker }} has waited 15 minutes",
			"StorageFenceRemediation {{ $labels.remediation }} has waited 15 minutes for the control plane to "+
				"confirm worker {{ $labels.worker }} fenced. Its status.message says what it waits for."),
		alertRule("SimplyblockWorkerOutOfService",
			isOne(remediation, "phase", remediationPhases(simplyblockv1alpha2.StorageFenceRemediationTainted)...),
			"1h", "warning",
			"Worker {{ $labels.worker }} has been out of service for an hour",
			"Worker {{ $labels.worker }} has carried the out-of-service taint for an hour after a fence. "+
				"Bring it back, and the remediation is removed with its taint once the node is healthy."),
	}
}

func pnfsAlerts() []any {
	return []any{
		alertRule("SimplyblockPNFSDataThroughMDS",
			// Summed over the pods, so a takeover does not start the wait again.
			fmt.Sprintf(`sum by (cluster, client) (rate(simplyblock_pnfs_mds_client_bytes_total[5m])) * 60 > %d`,
				pnfsMDSBytesPerMinute),
			"10m", "warning",
			"pNFS client {{ $labels.client }} sends its data through the metadata server",
			"{{ $labels.client }} has sent data through the pNFS metadata server of cluster {{ $labels.cluster }} "+
				"for 10 minutes, now {{ $value | humanize1024 }}B a minute, instead of directly to the storage. "+
				"Its volumes work, but slower. Either the node cannot use the volume's NVMe device, or a workload "+
				"issues I/O that cannot go direct, such as unaligned direct I/O. The PNFSDataThroughMDS events on "+
				"the claims name the volumes; check the NVMe connections on the node."),
	}
}

// stateRules are the alerts, one group per kind of object, labeled so the
// install's Prometheus selects them (prometheusResource's ruleSelector).
func stateRules(namespace string) *unstructured.Unstructured {
	group := func(name string, rules []any) any {
		return map[string]any{"name": name, "rules": rules}
	}
	return monitoringObject(prometheusRuleGVK, namespace, stateRulesName, map[string]any{
		"groups": []any{
			group("simplyblock-storage-nodes", storageNodeAlerts()),
			group("simplyblock-storage-devices", storageDeviceAlerts()),
			group("simplyblock-storage-clusters", storageClusterAlerts()),
			group("simplyblock-storage-pools", storagePoolAlerts()),
			group("simplyblock-volumes", volumeAlerts()),
			group("simplyblock-platform", platformAlerts()),
			group("simplyblock-api", apiRequestAlerts()),
			group("simplyblock-data-protection", dataProtectionAlerts()),
			group("simplyblock-fencing", fencingAlerts()),
			group("simplyblock-control-plane-alerts", feedAlerts()),
			group("simplyblock-pnfs", pnfsAlerts()),
		},
	})
}
