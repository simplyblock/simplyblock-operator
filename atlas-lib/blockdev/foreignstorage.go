// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The signatures of disks that belong to another storage system: Ceph, and so
// ODF and Rook, in each of the three layouts its tools write, and VMware vSAN,
// ESXi, and the VMFS volumes ESXi puts in its partitions.
//
// They are kept apart from the rest of the catalog in signatures.go because a
// reading of one of them is a statement about ownership rather than about a
// format. A disk carrying one is refused under the reason its format earns:
// a vSAN disk, an ESXi disk, or a ceph-disk OSD as Partitioned, a raw BlueStore
// OSD or a VMFS volume as NotBlank, and a ceph-volume OSD as LVMPhysicalVolume.
// The overrides apply to them as to any disk. The type only names the owner in
// the reading.
//
// The constants are taken from upstream rather than from observation:
//   - the BlueStore label layout from Ceph's bluestore_bdev_label_t::encode
//     (src/os/bluestore/bluestore_types.cc), where the magic line, the OSD UUID
//     as text, and a newline make up the sixty bytes before the encoded label,
//   - the ceph-volume tag names from src/ceph-volume/ceph_volume/api/lvm.py,
//   - the partition type GUIDs from util-linux include/pt-gpt-partnames.h,
//     except VMFS-L, which is read off an ESXi 8.0.3 boot disk
//     (testdata/images/esxi), where partedUtil names it vmfsl,
//   - the VMFS volume header magic and offset from libblkid's vmfs.c, which
//     the same capture confirms.
//
// ceph-disk also defined type GUIDs for BlueStore block, block.db, and
// block.wal partitions, and LUKS variants of them, that util-linux does not
// list. They are left out until they are confirmed against ceph-disk's source.
// A disk carrying only those is still refused, as Partitioned.

package blockdev

import (
	"bytes"
	"fmt"
)

// The reading types of another storage system's disks.
const (
	typeCephBlueStore = "ceph_bluestore" // the name libblkid gives it
	typeCephVolume    = "ceph_volume"
	typeCephDisk      = "ceph_disk"
	typeVMwareVSAN    = "vmware_vsan"
	typeVMwareESXi    = "vmware_esxi"
	typeVMFSVolume    = "VMFS_volume_member" // the name libblkid gives it
)

// bluestoreMagic opens every BlueStore device, main, DB, and WAL alike. The
// OSD UUID follows it as 36 characters of text and a newline.
var bluestoreMagic = []byte("bluestore block device\n")

// detectBlueStore matches a BlueStore label at offset 0. It is what ceph-volume
// raw writes, which is the layout of every ODF and Rook OSD on a PVC: no
// partition table and no LVM. Ceph from Squid on also keeps copies of the label
// at 1, 10, 100, and 1000 GiB. Those are past anything read here and are not
// needed, because the first copy is always written.
func detectBlueStore(r regions) (find, bool) {
	if !r.eq(0, bluestoreMagic) {
		return find{}, false
	}
	detail := "BlueStore label at 0"
	if id, ok := r.at(int64(len(bluestoreMagic)), 37); ok && id[36] == '\n' {
		detail = fmt.Sprintf("BlueStore label at 0 of Ceph OSD %s", id[:36])
	}
	return find{ContentForeign, typeCephBlueStore, 0, detail}, true
}

// vmfsVolumeMagic opens the LVM header of a VMFS volume, VMFS 5 and 6 and the
// VMFS-L that ESXi formats ESX-OSData with alike, at vmfsVolumeAt.
var vmfsVolumeMagic = []byte{0x0d, 0xd0, 0x01, 0xc0}

// vmfsVolumeAt is where a VMFS volume header sits. Everything before it is zero
// on every VMFS volume captured, so the bytes the blank rule reads say nothing,
// and the header is past the head region at the default region size: the
// prober finds it in the window it reads past the head.
const vmfsVolumeAt = 1 << 20

// detectVMFSVolume matches a VMFS volume header. ESXi writes one at the start of
// every datastore and of ESX-OSData, inside a GPT partition of its own type. On
// the whole disk the partition type names ESXi; this names the partition, which
// a run that proposes partitions would otherwise read as blank.
func detectVMFSVolume(r regions) (find, bool) {
	if !r.eq(vmfsVolumeAt, vmfsVolumeMagic) {
		return find{}, false
	}
	return find{ContentForeign, typeVMFSVolume, vmfsVolumeAt,
		fmt.Sprintf("VMFS volume header at %d", vmfsVolumeAt)}, true
}

// The ceph-volume tags that name the cluster and the OSD a logical volume
// belongs to. ceph-volume writes both on every volume it creates.
var (
	cephClusterTag = []byte("ceph.cluster_fsid=")
	cephOSDTag     = []byte("ceph.osd_fsid=")
)

// cephVolumeTags reports whether the LVM metadata in the head carries the tags
// ceph-volume writes on its volumes, and what it can say about whose they are.
//
// The metadata area is a ring of text versions, and a version written before
// the volume group was reused can outlive it there. A physical volume reused
// by something else after Ceph is therefore read as Ceph's. That direction of
// error is the safe one: the disk is refused under a different reason, not
// handed over.
func cephVolumeTags(r regions) (string, bool) {
	for _, tag := range [][]byte{cephClusterTag, cephOSDTag} {
		i := bytes.Index(r.head, tag)
		if i < 0 {
			continue
		}
		value := r.head[i+len(tag):]
		if end := bytes.IndexAny(value, "\",] \n"); end >= 0 {
			value = value[:end]
		}
		return fmt.Sprintf("its metadata carries the ceph-volume tag %s%s", tag, value), true
	}
	return "", false
}

// partitionOwner is one partition type GUID that marks a disk as another
// storage system's, as it is stored in a GPT entry.
type partitionOwner struct {
	guid  [16]byte
	typ   string
	label string
}

// partitionOwners is every type GUID that marks a disk as another storage
// system's, with util-linux's name for it.
var partitionOwners = []partitionOwner{
	{gptGUID("4FBD7E29-9D25-41B8-AFD0-062C0CEFF05D"), typeCephDisk, "Ceph OSD"},
	{gptGUID("4FBD7E29-9D25-41B8-AFD0-5EC00CEFF05D"), typeCephDisk, "Ceph crypt OSD"},
	{gptGUID("45B0969E-9B03-4F30-B4C6-B4B80CEFF106"), typeCephDisk, "Ceph Journal"},
	{gptGUID("45B0969E-9B03-4F30-B4C6-5EC00CEFF106"), typeCephDisk, "Ceph Encrypted Journal"},
	{gptGUID("89C57F98-2FE5-4DC0-89C1-F3AD0CEFF2BE"), typeCephDisk, "Ceph disk in creation"},
	{gptGUID("89C57F98-2FE5-4DC0-89C1-5EC00CEFF2BE"), typeCephDisk, "Ceph crypt disk in creation"},
	{gptGUID("381CFCCC-7288-11E0-92EE-000C2911D0B2"), typeVMwareVSAN, "VMware Virtual SAN"},
	{gptGUID("77719A0C-A4A0-11E3-A47E-000C29745A24"), typeVMwareVSAN, "VMware Virsto"},
	{gptGUID("AA31E02A-400F-11DB-9590-000C2911D1B8"), typeVMwareESXi, "VMware VMFS"},
	{gptGUID("4EB2EA39-7855-4790-A79E-FAE495E21F8D"), typeVMwareESXi, "VMware VMFS-L"},
	{gptGUID("9D275380-40AD-11DB-BF97-000C2911D1B8"), typeVMwareESXi, "VMware Diagnostic"},
	{gptGUID("9198EFFC-31C0-11DB-8F78-000C2911D1B8"), typeVMwareESXi, "VMware Reserved"},
}

// gptGUID encodes a GUID in its text form the way a GPT stores it: the first
// three fields little-endian, the last two in the order they are written.
func gptGUID(s string) [16]byte {
	var text [32]byte
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '-' {
			text[n] = s[i]
			n++
		}
	}
	var raw [16]byte
	for i := range raw {
		raw[i] = hexNibble(text[2*i])<<4 | hexNibble(text[2*i+1])
	}
	return [16]byte{
		raw[3], raw[2], raw[1], raw[0],
		raw[5], raw[4],
		raw[7], raw[6],
		raw[8], raw[9], raw[10], raw[11], raw[12], raw[13], raw[14], raw[15],
	}
}

func hexNibble(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10
	}
	panic("gptGUID: not a hex digit: " + string(c))
}

// The bounds an entry table is read within. Every tool writes 128 entries of
// 128 bytes. The format allows more and larger, and a header asking for more
// than this is not trusted to describe a table.
const (
	gptMaxEntries   = 1024
	gptMaxEntrySize = 4096
)

// gptOwner reads the partition entries of the GPT header at off and reports
// the first one whose type marks the disk as another storage system's. A VMware
// vSAN type wins over the ESXi ones, because a vSAN disk can carry both and
// vSAN is the more specific answer.
//
// The header's own fields locate the table, so a backup header finds the copy
// of the entries before it. Entries outside the regions read are not guessed
// at: the disk then reads as a plain GPT, which is refused all the same.
func gptOwner(r regions, off int64) (partitionOwner, int, bool) {
	lba, ok1 := r.u64(off + 72)
	count, ok2 := r.u32(off + 80)
	size, ok3 := r.u32(off + 84)
	if !ok1 || !ok2 || !ok3 || size < 128 || size > gptMaxEntrySize || count == 0 || r.lbs <= 0 ||
		lba > uint64(r.size/r.lbs) {
		return partitionOwner{}, 0, false
	}
	count = min(count, gptMaxEntries)

	var best partitionOwner
	bestIndex := 0
	for i := int64(0); i < int64(count); i++ {
		guid, ok := r.at(int64(lba)*r.lbs+i*int64(size), 16)
		if !ok {
			break
		}
		for _, owner := range partitionOwners {
			if !bytes.Equal(guid, owner.guid[:]) {
				continue
			}
			if best.typ == "" || (best.typ == typeVMwareESXi && owner.typ == typeVMwareVSAN) {
				best, bestIndex = owner, int(i)+1
			}
		}
	}
	return best, bestIndex, best.typ != ""
}

// ownedGPT turns a GPT header found at off into the find that names its owner,
// when its entries name one.
func ownedGPT(r regions, off int64, where string) (find, bool) {
	owner, index, ok := gptOwner(r, off)
	if !ok {
		return find{}, false
	}
	return find{ContentForeign, owner.typ, off,
		fmt.Sprintf("%s, partition %d of type %s", where, index, owner.label)}, true
}

// partitionTable reports whether a reading type is a partition table: a plain
// one, or one whose entries name the storage system that owns the disk.
func partitionTable(typ string) bool {
	switch typ {
	case "gpt", typeCephDisk, typeVMwareVSAN, typeVMwareESXi:
		return true
	}
	return false
}
