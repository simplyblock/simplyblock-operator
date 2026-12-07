<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-52

**Mutation.** A 25G NIC at MTU 9000 holding only a global IPv6 address, beside a 1G NIC

**Expected.** No data interface, for the same reason. The 25G is still named for management, which takes a global IPv6 address (NET-10)

**Harness.** `CM`
