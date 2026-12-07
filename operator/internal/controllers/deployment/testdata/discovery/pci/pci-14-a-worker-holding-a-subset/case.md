<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# PCI-14

**Mutation.** 3 workers, the third holding 3 of the 4 slots the others hold

**Expected.** 2 groups: the address set matches whole or not at all, never as a subset

**Harness.** `CM`
