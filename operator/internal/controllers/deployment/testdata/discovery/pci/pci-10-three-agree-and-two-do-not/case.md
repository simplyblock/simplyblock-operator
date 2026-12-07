<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# PCI-10

**Mutation.** 5 workers: 3 on layout A, the other 2 each distinct

**Expected.** 3 groups, of 3, 1, and 1 workers: partial homogeneity still groups what it can

**Harness.** `CM`
