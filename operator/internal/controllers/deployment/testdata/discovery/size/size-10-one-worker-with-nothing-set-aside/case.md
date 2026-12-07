<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# SIZE-10

**Mutation.** One worker of three with no pre-allocated pages on its chosen node

**Expected.** **Contested.** Unset for the whole cluster, the note naming that worker. Nothing pre-allocated is the ordinary case, not a reason to propose nothing. See §14, gap G-15

**Harness.** `CM`

**Gap.** G-15. This case records what the generator does today, so that the day it changes the diff is the finding.
