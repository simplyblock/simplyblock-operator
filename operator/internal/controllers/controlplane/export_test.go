// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controlplane

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

// DeviceNearlyFullDefaultRatio is the device alert's fallback threshold, for
// the external test that holds it to the node controller's default.
const DeviceNearlyFullDefaultRatio = deviceNearlyFullDefaultRatio

// MDSMetricsMonitorSpec is the pod label and the port the install's Prometheus
// finds the pNFS metadata servers by.
func MDSMetricsMonitorSpec() (label, port string) {
	for _, o := range prometheusObjects(localControlPlane()) {
		u, ok := o.(*unstructured.Unstructured)
		if !ok || u.GetKind() != "PodMonitor" || u.GetName() != "simplyblock-pnfs-mds" {
			continue
		}
		exprs, _, _ := unstructured.NestedSlice(u.Object, "spec", "selector", "matchExpressions")
		endpoints, _, _ := unstructured.NestedSlice(u.Object, "spec", "podMetricsEndpoints")
		label, _ = exprs[0].(map[string]any)["key"].(string)
		port, _ = endpoints[0].(map[string]any)["port"].(string)
	}
	return label, port
}
