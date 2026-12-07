<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# PCI-09

**Mutation.** Workers named `worker-1` … `worker-32` with two layouts

**Expected.** Group numbering follows lexicographic worker order: `worker-1`, `worker-10`, `worker-11`

**Harness.** `CM`
