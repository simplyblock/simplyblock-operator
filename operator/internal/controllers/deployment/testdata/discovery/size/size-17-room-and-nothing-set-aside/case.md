<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# SIZE-17

**Mutation.** 1 TiB RAM, nothing pre-allocated, the whole machine available

**Expected.** **Contested.** Nothing proposed, though the room for an allocation is there and reported. See §14, gaps G-15 and G-16

**Harness.** `CM`

**Gap.** G-15 and G-16. This case records what the generator does today, so that the day it changes the diff is the finding.
