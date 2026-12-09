<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-27

**Mutation.** An interface reporting state `up` with no link partner

**Expected.** Named: the report drops `carrier`, so a link with no partner reads as a working one. See §14, gap G-26

**Harness.** `CM`

**Gap.** G-26. This case records what the generator does today, so that the day it changes the diff is the finding.
