<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-77

**Mutation.** Four workers the cluster reaches, three on 10.10.10.0/24 and the fourth on 10.10.20.0/24

**Expected.** All four kept: the minority is managed on its node address as well, and a majority decides nothing the cluster already settled

**Harness.** `CM`
