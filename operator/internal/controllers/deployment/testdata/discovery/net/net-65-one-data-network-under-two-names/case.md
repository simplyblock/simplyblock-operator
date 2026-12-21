<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-65

**Mutation.** Two workers on 10.20.0.0/24, one calling its data NIC `ens5f0` and the other `ens6f0`

**Expected.** Both kept, in 1 node set of 2 groups: the network agrees and the names do not, and each group names its own data interfaces (design-superclusters.md §5.5)

**Harness.** `CM`
