<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-72

**Mutation.** A run naming `storage-mgmt` on `eth0` and `storage-data`, an ipvlan on `eth1`

**Expected.** `networkAttachment` names both in every group, and no group names an interface

**Harness.** `CM`
