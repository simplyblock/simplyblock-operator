<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-58

**Mutation.** Four workers, three managing on 10.10.10.0/24 and the fourth on 10.10.20.0/24

**Expected.** The fourth refused: with no node address to go by, management runs on the network most workers share

**Harness.** `CM`
