<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# SIZE-02

**Mutation.** 2 logical CPUs, 2 physical cores

**Expected.** `vcpuCount: 4` with the note saying the cluster asks for more than the worker has. Not a refusal

**Harness.** `CM`
