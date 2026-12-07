<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NUMA-02

**Mutation.** 2 memory nodes, 2 disks each, equal size, equal cores

**Expected.** Node 0 chosen on the id tie-break. 2 disks refused by the placement

**Harness.** `CM`
