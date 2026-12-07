<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NUMA-06

**Mutation.** 2 memory nodes, 2 disks each of one size, 8 cores on node 0 and 24 on node 1

**Expected.** Node 1 chosen on the core tie-break

**Harness.** `CM`
