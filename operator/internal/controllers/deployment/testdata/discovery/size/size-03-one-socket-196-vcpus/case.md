<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# SIZE-03

**Mutation.** 196 logical CPUs, 98 physical cores, 1 memory node, 1 TiB RAM

**Expected.** `vcpuCount: 98`, the whole machine. See §14, gap G-3

**Harness.** `CM`

**Gap.** G-3. This case records what the generator does today, so that the day it changes the diff is the finding.
