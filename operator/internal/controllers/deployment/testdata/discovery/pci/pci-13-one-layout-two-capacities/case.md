<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# PCI-13

**Mutation.** 2 workers on one layout carrying 2 TiB and 4 TiB disks

**Expected.** **Contested.** One group, named `group-1-nvme-2x2T` for the first worker's capacity. See §14, gap G-13

**Harness.** `CM`

**Gap.** G-13. This case records what the generator does today, so that the day it changes the diff is the finding.
