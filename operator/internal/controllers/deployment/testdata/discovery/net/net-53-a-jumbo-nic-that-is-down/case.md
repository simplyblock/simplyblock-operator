<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-53

**Mutation.** A 25G NIC at MTU 9000 whose state is `down`, beside a 1G NIC

**Expected.** No data interface: a link that is down carries nothing

**Harness.** `CM`
