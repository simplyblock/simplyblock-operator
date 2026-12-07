<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# NET-73

**Mutation.** A run naming `storage-mgmt` on a cluster that does not serve NetworkAttachmentDefinitions

**Expected.** Host networking, as without the field, and a `NetworkAttachmentsUnavailable` Warning saying the run asked for an attachment the cluster cannot provide

**Harness.** `CM`
