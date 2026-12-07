<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-66

**Mutation.** Two workers, one with its data NIC on 10.20.0.0/24 and the other on 10.21.0.0/24

**Expected.** No data interface anywhere and nobody refused: neither network is held by a majority

**Harness.** `CM`
