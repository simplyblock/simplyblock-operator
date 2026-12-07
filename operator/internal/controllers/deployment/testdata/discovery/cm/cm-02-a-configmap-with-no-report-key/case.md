<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# CM-02

**Mutation.** A ConfigMap with no `report.json` key

**Expected.** `ReportUnreadable` saying the probe did not finish writing it

**Harness.** `CM`
