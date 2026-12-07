<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# DEV-05

**Mutation.** The same worker, block run

**Expected.** All four disks: the kernel presents a local NVMe namespace as a block device like any other

**Harness.** `CM`

**Gap.** G-1. This case records what the generator does today, so that the day it changes the diff is the finding.
