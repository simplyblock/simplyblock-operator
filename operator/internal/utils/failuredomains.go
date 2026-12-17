// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package utils

// FailureDomainIsTheUnit reports whether a cluster can have a whole failure
// domain down at once, so that a failure domain, and not a node or a worker,
// is the unit a rolling restart or a host maintenance counts.
//
// The control plane places the chunks of a stripe in different failure
// domains, so a domain holds one chunk of a stripe at most once there are as
// many domains as a stripe has chunks. It also refuses a planned shutdown that
// leaves fewer domains with an online node than its failure-domain floor, the
// data chunks plus one (sbcli floors.cluster_floors). A domain is therefore the
// unit only when domains >= chunks and the domains that remain keep that floor:
// domains - tolerance >= chunks - parity + 1, where tolerance is how many units
// the storage can afford down at once. 1+1 on three domains at a tolerance of
// one is counted by domain, 2+1 on three is not, and 2+2 at a tolerance of two
// takes five. sbcli's cluster_ops.storage_pool_max_unavailable applies the
// same rule.
//
// A stripe with no parity affords nothing down, and a layout that is not known
// (no chunks, or no tolerance) is one this cannot vouch for: each answers no.
//
// The rolling restart of a cluster and the maintenance of a host both ask
// here, so the two count one cluster by the same unit. What each of them
// passes as the domains is its own reading of the nodes that stay.
func FailureDomainIsTheUnit(chunks, parity, tolerance, domains int) bool {
	return chunks > 0 && parity >= 1 && tolerance >= 1 &&
		domains >= chunks && domains-tolerance >= chunks-parity+1
}
