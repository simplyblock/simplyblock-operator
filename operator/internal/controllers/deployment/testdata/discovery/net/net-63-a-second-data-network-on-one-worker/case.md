<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-63

**Mutation.** Three workers on 10.20.0.0/24, one of them also on 10.21.0.0/24

**Expected.** One data interface on each, on 10.20.0.0/24: the network all three share wins over the pair one worker adds

**Harness.** `CM`
