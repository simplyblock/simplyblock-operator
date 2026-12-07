<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# PCI-11

**Mutation.** 32 workers: 20 on layout A, 6 on layout B, 6 each distinct

**Expected.** 8 groups, of 20, 6, and six of 1, numbered by their first worker's name

**Harness.** `CM`
