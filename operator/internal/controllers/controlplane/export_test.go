// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controlplane

// DeviceNearlyFullDefaultRatio is the device alert's fallback threshold, for
// the external test that holds it to the node controller's default.
const DeviceNearlyFullDefaultRatio = deviceNearlyFullDefaultRatio

// The monitors of the pNFS metadata servers and of the CSI sidecars, for the
// external tests that hold them to the driver's pods.
var (
	MDSMonitor        = mdsMonitor
	CSISidecarMonitor = csiSidecarMonitor
)
