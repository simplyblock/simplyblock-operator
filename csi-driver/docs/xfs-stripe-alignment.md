<!--
SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
SPDX-License-Identifier: Apache-2.0
-->

# XFS block size and stripe alignment

The driver formats volumes with XFS, and pNFS exports are XFS as well. ext4 is no
longer created.

A write that covers only part of an erasure-coding stripe makes the storage nodes
read the rest of the stripe to compute parity. The driver lays the filesystem out
so that such writes are rare.

## What a new volume gets

A stripe is the volume's data chunk count (`ndcs`) times the 4 KiB chunk. The
driver assumes 4 KiB chunks, because the control plane's API does not report the
chunk size.

| `ndcs`  | Stripe  | Every node capable              | Otherwise                       |
|---------|---------|---------------------------------|---------------------------------|
| 1       | 4 KiB   | 4 KiB blocks                    | 4 KiB blocks                    |
| 2       | 8 KiB   | 8 KiB blocks                    | 4 KiB blocks, aligned to 8 KiB  |
| 4       | 16 KiB  | 16 KiB blocks                   | 4 KiB blocks, aligned to 16 KiB |
| unknown | unknown | 4 KiB blocks, aligned to 16 KiB | 4 KiB blocks, aligned to 16 KiB |

Alignment alone (`mkfs.xfs -d su=`) is a preference of the XFS allocator for large
extents. Small files and small overwrites still land on parts of a stripe. Only a
block as large as the stripe makes XFS allocate and write back whole stripes.

Two kinds of write stay partial with large blocks: direct I/O smaller than the
stripe, and a few writes of XFS's own header sectors. A small random write
through the page cache writes the whole block, so it moves more data than with
4 KiB blocks.

## Which nodes are capable

XFS blocks above the page size need Linux 6.12 or newer with transparent huge
pages. A node whose pages are 16 KiB or larger mounts 16 KiB blocks on older
kernels as well. The kernel logs the feature as experimental.

The node plugin probes its kernel at start and labels the node:

```
storage.simplyblock.io/xfs-large-block-capable=true
```

A label set by hand is left alone. Set it to `false` on one node to stop the
driver from using large blocks for new volumes.

The controller decides when it creates a volume. It uses large blocks only when
every node that runs the driver is labeled `true`, and gives the PersistentVolume
a node affinity for that label. If an older node joins later, a pod that uses the
volume is not scheduled there. The block size of a filesystem never changes, so
existing volumes keep theirs.

A clone or a restored snapshot has the block size of its source and gets the same
node affinity. When the source's PersistentVolume no longer exists, the block size
is not known, and the clone may be scheduled on a node that cannot mount it. The
node then refuses the mount and names the block size and the label.

## Class parameters

| Parameter             | Values                 | Effect                                                                   |
|-----------------------|------------------------|--------------------------------------------------------------------------|
| `xfs_block_size`      | `auto` (default), `4k` | `4k` keeps 4 KiB blocks on every node, aligned to the stripe.            |
| `xfs_su` and `xfs_sw` | as for `mkfs.xfs -d`   | Set together, they replace the driver's alignment and keep 4 KiB blocks. |

## Volumes with their own layout

- **Exports of a pNFS class** keep 4 KiB blocks, aligned to 16 KiB. Linux pNFS clients refuse
  a layout with blocks above their page size.
- **Striped volumes** (`stripe_width`) take the stripe unit of the logical volume.
  They get large blocks when `stripe_size` is a multiple of the block.
- **Client-side compressed or deduplicated volumes** get 4 KiB blocks and no
  alignment, because VDO relocates the blocks.
- **Raw block volumes** have no filesystem of the driver's.

## Existing ext4 volumes

An ext4 volume that already exists keeps working: it is mounted, repaired after a
path loss, and expanded as before. Its snapshots and clones can be restored
through a class with `csi.storage.k8s.io/fstype: ext4`, because a restore formats
nothing.

A new, empty volume with `fstype: ext4` is refused with `InvalidArgument`, and the
claim stays Pending with that message in its events. StorageClass parameters are
immutable, so such a class has to be deleted and created again with `fstype: xfs`.
Deleting a class does not affect its volumes. A claim that was provisioned as ext4
but never mounted has no filesystem yet and holds no data. The node refuses to
format it, and it has to be deleted and created again.

`tune2fs_reserved_blocks` is ignored.
