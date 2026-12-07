<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# FAIL-08

**Mutation.** A single worker whose CPU tree is unreadable, disks fine

**Expected.** A draft with `vcpuCount: 4` and the note saying no worker reported its cores

**Harness.** `CM`
