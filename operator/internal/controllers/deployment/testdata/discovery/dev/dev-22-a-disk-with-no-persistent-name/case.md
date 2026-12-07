<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# DEV-22

**Mutation.** A virtio disk with no persistent name beside two named ones, allow list in kernel paths

**Expected.** vdc and vdd drafted by their by-id links; vdb refused under the persistent name rule, the reason naming the serial that would give it one

**Harness.** `CM`

**Note.** vdb has a kernel path and nothing else: no by-id, by-partuuid, or by-path link. sbcli refuses a kernel path in --blk-names, so a draft naming it would fail at the node's configure. The allow list names all three by kernel path, which selects them, and the draft records vdc and vdd by their persistent names and refuses vdb with a reason that says to give the disk a serial.
