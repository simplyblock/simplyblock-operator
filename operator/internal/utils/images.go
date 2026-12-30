// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Comparing the name of an image asked for with the name the control plane
// reports for it. It lives here because the node reconciler, the rolling
// restart, and the release rollout all compare the two, and have to agree on
// which names are the same image.

package utils

import "strings"

// SameImage reports whether reported, an image as the control plane names it,
// is the image asked for. The control plane stores an image behind its
// cluster's registry prefix, which the operator does not know, so a reported
// name that ends in "/" and the asked name is the same image. That is the rule
// the control plane applies itself where it does not read the prefix
// (restart_asks_only_back). An empty name is no image and matches only another
// empty name. What an image not asked for or not reported means is the
// caller's to decide.
func SameImage(asked, reported string) bool {
	return asked == reported || asked != "" && strings.HasSuffix(reported, "/"+asked)
}
