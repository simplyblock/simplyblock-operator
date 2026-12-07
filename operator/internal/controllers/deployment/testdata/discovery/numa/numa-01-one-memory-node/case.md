<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NUMA-01

**Mutation.** 1 memory node, 4 disks on it

**Expected.** All 4 used, reason "every unclaimed device is on NUMA node 0"

**Harness.** `CM`
