// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package deployment

// listedDevices is devices as spec.config.deviceNames: unset for nil, which is
// a node taking every eligible device, and the list otherwise.
func listedDevices(devices []string) *[]string {
	if devices == nil {
		return nil
	}
	return &devices
}
