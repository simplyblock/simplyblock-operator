<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# DEV-23

**Mutation.** A virtio disk without a serial beside one with a serial, block run

**Expected.** Both drafted, vdb by `/dev/disk/by-path/pci-0000:00:08.0`; a `DeviceNamedBySlot` Warning event names vdb

**Harness.** `CM`

**Note.** vdb is a virtio disk defined without a serial, so its only links are by-path ones, and the draft records it by its pci- link. The run raises a DeviceNamedBySlot warning naming vdb, because a slot link follows whatever disk sits in the slot.
