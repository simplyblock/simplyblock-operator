<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-46

**Mutation.** A 1G NIC at MTU 9000 beside a 10G NIC at MTU 1500

**Expected.** The 10G named for data and the 1G for management: the jumbo link is under the 10G floor

**Harness.** `CM`
