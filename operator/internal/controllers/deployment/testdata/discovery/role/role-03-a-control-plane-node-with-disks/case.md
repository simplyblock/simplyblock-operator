<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# ROLE-03

**Mutation.** A `control-plane` node with free disks beside 2 workers

**Expected.** A third node set, `control-plane`, ordered last, and a
toleration for the node's `node-role.kubernetes.io/control-plane` taint, so the
storage-node DaemonSet lands on it

**Harness.** `CM`
