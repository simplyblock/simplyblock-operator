<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-23

**Mutation.** A run told that `ens5f1` and `ens5f2` are the data NICs

**Expected.** Both named for data and `eth0` for management, by ranking: no input names the data NICs. See §14, gap G-24

**Harness.** `CM`

**Gap.** G-24. This case records what the generator does today, so that the day it changes the diff is the finding.
