// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package ownimage names the variable the operator learns its own image from.
//
// The images the operator ships beside itself (the CSI driver, the pNFS
// metadata server, and the rebalancer) are resolved through the image list,
// which takes the registry and tag of a development build from this image
// (internal/images). The operator's reference comes from SB_OPERATOR_IMAGE
// rather than from its own pod. A pod's spec names whatever tag it was
// deployed with, and a registry may have moved that tag since.
package ownimage

// Env names the operator's own image. The chart and the Kustomize installer
// set it to exactly what they deploy the manager from.
const Env = "SB_OPERATOR_IMAGE"
