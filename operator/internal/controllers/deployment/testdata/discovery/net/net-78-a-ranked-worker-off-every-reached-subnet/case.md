<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-78

**Mutation.** Three workers reached on three subnets and a fourth, with no node address, on 172.16.0.0/24

**Expected.** The fourth refused, naming the three networks the cluster reaches the others on. Its interface is a ranking's choice and is on none of them

**Harness.** `CM`
