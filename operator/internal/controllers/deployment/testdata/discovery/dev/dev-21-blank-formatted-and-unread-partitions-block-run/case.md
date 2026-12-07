<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# DEV-21

**Mutation.** Blank, formatted, and unread partitions, block run

**Expected.** Regression: the blank one only. `TestPlanProposesABlankPartitionInABlockRun`

**Harness.** `GO`

**Note.** Driven in the discovery package by TestPlanProposesABlankPartitionInABlockRun, which builds the partitions' probe readings directly.
