<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NUMA-04

**Mutation.** 2 memory nodes, 2 × 8 TiB on node 0 and 3 × 1 TiB on node 1

**Expected.** Node 1 chosen: count beats capacity

**Harness.** `CM`
