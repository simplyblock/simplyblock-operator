<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NUMA-13

**Mutation.** 2 memory nodes, all 10 disks on node 1 and none on node 0

**Expected.** Node 1 chosen with nothing to choose. The CPU note names node 1's cores

**Harness.** `CM`
