<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# DEV-17

**Mutation.** An iSCSI LUN beside virtio disks, block run, no allow list

**Expected.** Only the virtio disks. A LUN is storage across a network and is never taken by default

**Harness.** `CM`
