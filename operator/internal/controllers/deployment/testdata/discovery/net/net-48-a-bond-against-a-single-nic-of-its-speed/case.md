<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-48

**Mutation.** A bond of two 25G NICs and a single 50G NIC, all at MTU 9000, beside a 1G NIC

**Expected.** The bond named for data: at equal speed the aggregate wins. The 50G NIC named for management

**Harness.** `CM`
