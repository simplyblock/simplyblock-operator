<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-19

**Mutation.** `cni0` and `docker0` both addressed, one physical NIC with no address

**Expected.** `mgmtInterface` empty: a bridge is refused and an unaddressed NIC is not a candidate

**Harness.** `CM`
