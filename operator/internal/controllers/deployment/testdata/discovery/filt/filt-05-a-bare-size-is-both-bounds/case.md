<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# FILT-05

**Mutation.** `driveSizeRange: 2T` against 2 TiB and 1.92 TB disks

**Expected.** Only the exact 2 TiB disks: a bare size is both bounds

**Harness.** `CM`
