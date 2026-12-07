<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NUMA-03

**Mutation.** 2 memory nodes, 1 disk on node 0 and 3 on node 1

**Expected.** Node 1 chosen on count. The single disk refused

**Harness.** `CM`
