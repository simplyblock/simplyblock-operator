<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-25

**Mutation.** Two otherwise equal 10G NICs at MTU 9000 and MTU 1500

**Expected.** The MTU 9000 NIC named for data and the other for management: jumbo frames rank first

**Harness.** `CM`
