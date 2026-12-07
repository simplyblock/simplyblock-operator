<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NUMA-05

**Mutation.** 2 memory nodes, 2 disks each, 1 TiB on node 0 and 2 TiB on node 1

**Expected.** Node 1 chosen on the capacity tie-break

**Harness.** `CM`
