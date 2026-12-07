<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# FAIL-01

**Mutation.** Every worker reports no devices and no controllers

**Expected.** The run fails: no worker has a device this run would use, one line per worker

**Harness.** `CM`
