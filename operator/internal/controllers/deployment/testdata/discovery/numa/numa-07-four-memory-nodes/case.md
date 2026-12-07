<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NUMA-07

**Mutation.** 4 memory nodes, 2 disks each (NPS4)

**Expected.** Node 0 chosen. 6 disks refused. `vcpuCount` is node 0's physical cores

**Harness.** `CM`
