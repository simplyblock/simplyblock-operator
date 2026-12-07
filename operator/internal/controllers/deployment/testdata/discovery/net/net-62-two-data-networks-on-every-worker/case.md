<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-62

**Mutation.** Three workers with two alike 25G data NICs each, on 10.20.0.0/24 and 10.21.0.0/24

**Expected.** Both named for data on every worker: multipathing, since every worker holds both networks

**Harness.** `CM`
