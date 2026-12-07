<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-59

**Mutation.** Two workers managing on 10.10.10.0/24 and 10.10.20.0/24

**Expected.** **Contested.** The second refused: a tie goes to the lower network, which is determinism rather than a reading

**Harness.** `CM`
