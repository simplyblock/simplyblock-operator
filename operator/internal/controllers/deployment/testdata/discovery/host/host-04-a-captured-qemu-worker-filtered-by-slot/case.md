<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# HOST-04

**Mutation.** The HOST-03 worker, its allow list naming one disk by its `by-path` link

**Expected.** One group, `devices.block` holding only that disk, named by its `nvme-eui.` link, which ranks above the slot. The other NVMe disk refused as not in the allow list

**Harness.** `CM`

**Note.** The QEMU worker of HOST-03 with an allow list naming one of its two NVMe disks by its by-path link, the name an administrator reads off `ls -l /dev/disk/by-path` on a virtual machine. The draft proposes that disk alone and still names it by its by-id link, which ranks above the slot: a slot is recorded only for a disk with no other link.
