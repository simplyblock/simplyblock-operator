<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# FAIL-10

**Mutation.** A worker whose only disks are partitions, `enablePartitionedDevices` unset

**Expected.** Refused by `whole disk`, pre-filtered, so `Explain` gives the worker line alone

**Harness.** `CM`
