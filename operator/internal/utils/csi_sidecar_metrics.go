// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Where the CSI controller pod's sidecars serve their metrics. The driver
// controller sets the ports and the control plane's PodMonitor scrapes them, so
// both read them here.

package utils

// CSIControllerAppLabel is the value of the pods' "app" label.
const CSIControllerAppLabel = "csi-controller"

// CSISidecarMetricsPort is one sidecar's metrics port.
type CSISidecarMetricsPort struct {
	Container string
	PortName  string
	Port      int32
}

// CSISidecarMetricsPorts are distinct because the containers share the pod's
// network. 8082 is the snapshot-metadata sidecar's.
var CSISidecarMetricsPorts = []CSISidecarMetricsPort{
	{Container: "csi-health-monitor", PortName: "metrics-health", Port: 8080},
	{Container: "csi-provisioner", PortName: "metrics-prov", Port: 8081},
	{Container: "csi-snapshotter", PortName: "metrics-snap", Port: 8083},
	{Container: "csi-attacher", PortName: "metrics-attach", Port: 8084},
	{Container: "csi-resizer", PortName: "metrics-resize", Port: 8085},
}
