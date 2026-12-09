<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# PCI-12

**Mutation.** 8 workers uniform but for one whose fourth disk is in another slot

**Expected.** 2 groups, of 7 and 1. One slot moved is a second group, which is the guess a reviewer regroups

**Harness.** `CM`
