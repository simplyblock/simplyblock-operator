// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The on-disk signatures a reading recognizes, and where each one lives.
//
// For a format that writes into the head, the catalog decides how well a refusal
// is worded rather than whether it happens: one nobody listed here still writes
// bytes into the head, so it fails the zero test and is refused as foreign.
//
// For a format that writes only into the tail, the catalog decides whether the
// refusal happens at all. The zero test is over the head alone, so a tail-only
// format that is missing here reads as blank and may be formatted. md metadata
// 1.0 is the one such format known, and it is listed below. Adding another is a
// correctness fix rather than a wording fix.
//
// Offsets counted in logical blocks are resolved against the device rather than
// against 512, because a GPT header is at LBA 1, which is offset 4096 on a 4Kn
// namespace. Everything else is an absolute byte offset the format defines.

package blockdev

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// find is one signature located in a probed region.
type find struct {
	content Content
	typ     string
	offset  int64
	detail  string
}

// regions is what was read off a device, and the arithmetic for asking what is
// at an absolute offset. A device smaller than two regions is read whole, and
// then head alone covers it.
type regions struct {
	head   []byte
	tail   []byte
	tailAt int64
	size   int64
	lbs    int64

	// grid is a window past the head, read for a storage node's page grid and
	// for nothing else. It is separate from head because head is what the zero
	// rule reads: widening head to reach the grid would change what "blank"
	// means for every device, and this has to change what is recognized without
	// changing that.
	grid   []byte
	gridAt int64

	// pinned are the blocks at pinnedBlocks that no region above reached, each
	// read by itself.
	pinned []pinnedBlock
}

// pinnedBlock is one block read at a fixed offset.
type pinnedBlock struct {
	at    int64
	bytes []byte
}

// pinnedBlocks are the offsets of signatures that sit past the head at the
// default region size, which the prober reads whatever the region size: a
// region below MinRegionSize is refused because it would miss a signature, and
// these are the signatures a region at or above it can still miss.
var pinnedBlocks = []int64{vmfsVolumeAt}

// pinnedBlockSize is how much is read at each pinned offset: one block of the
// largest logical block size, so a direct read is aligned on every device.
const pinnedBlockSize = 4096

// at returns the n bytes at absolute offset off, and reports whether they were
// among the bytes actually read. An offset between the two regions was not read
// and is not guessed at.
func (r regions) at(off, n int64) ([]byte, bool) {
	if off < 0 || n <= 0 {
		return nil, false
	}
	if off+n <= int64(len(r.head)) {
		return r.head[off : off+n], true
	}
	if len(r.grid) > 0 && off >= r.gridAt && off+n <= r.gridAt+int64(len(r.grid)) {
		s := off - r.gridAt
		return r.grid[s : s+n], true
	}
	if len(r.tail) > 0 && off >= r.tailAt && off+n <= r.tailAt+int64(len(r.tail)) {
		s := off - r.tailAt
		return r.tail[s : s+n], true
	}
	for _, b := range r.pinned {
		if off >= b.at && off+n <= b.at+int64(len(b.bytes)) {
			s := off - b.at
			return b.bytes[s : s+n], true
		}
	}
	return nil, false
}

// eq reports whether the bytes at off equal want.
func (r regions) eq(off int64, want []byte) bool {
	got, ok := r.at(off, int64(len(want)))
	return ok && bytes.Equal(got, want)
}

// u16 and u32 read a little-endian integer, reporting whether it was read at all.
func (r regions) u16(off int64) (uint16, bool) {
	b, ok := r.at(off, 2)
	if !ok {
		return 0, false
	}
	return binary.LittleEndian.Uint16(b), true
}

func (r regions) u64(off int64) (uint64, bool) {
	b, ok := r.at(off, 8)
	if !ok {
		return 0, false
	}
	return binary.LittleEndian.Uint64(b), true
}

func (r regions) u32(off int64) (uint32, bool) {
	b, ok := r.at(off, 4)
	if !ok {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b), true
}

// detect collects every signature the regions carry. Every detector runs: a
// refusal names everything found rather than the first thing found, so an
// operator sees the whole picture in one message.
func detect(r regions) []find {
	var finds []find
	for _, d := range detectors {
		if f, ok := d(r); ok {
			finds = append(finds, f)
		}
	}
	return finds
}

// detectors is the catalog, in no significant order: which find wins is decided
// by choose, not by position here.
var detectors = []func(regions) (find, bool){
	detectExt, detectXFS, detectLVM2, detectLUKS, detectGPT, detectMBR,
	detectExFAT, detectFAT, detectBtrfs, detectSwap, detectMDRaid, detectZFS,
	detectAlceml, detectAlcemlPages, detectBcache, detectBlueStore, detectVMFSVolume,
}

// The storage superblock a storage node writes, at the very start of a device
// it has taken. The magic is a fixed sixteen bytes and the fields after it are
// not read here: what this answers is whose the device is, and the layout
// behind the magic is the storage node's to change.
var alcemlMagic = []byte("ALCEML_STORAGE\x00\x00")

// The magic in a bcache superblock, which make-bcache writes at 4096 and which
// begins twenty-four bytes into it. It is a UUID rather than a word.
var bcacheMagic = []byte{
	0xc6, 0x85, 0x73, 0xf6, 0x4e, 0x1a, 0x45, 0xca,
	0x82, 0x65, 0xf5, 0x7f, 0x48, 0xba, 0x6d, 0x81,
}

// The header a storage node writes at the start of every page of its grid, and
// the one it writes for a page it has not written yet. They repeat with the
// grid rather than naming the device once, which is what makes them readable on
// a device whose superblock is gone.
var (
	alcemlPageMagic     = []byte("ALCEML_PAGEv2")
	alcemlUnmappedMagic = []byte("_UNMAPPED_")
)

// The ext superblock sits at 1024, so its magic is at 1080 and its three
// feature words follow at 1116, 1120, and 1124.
const (
	extSuperblock  = 1024
	extMagicOffset = extSuperblock + 56
	extMagic       = 0xEF53

	extCompatHasJournal = 0x0004

	// The incompatible and read-only bits that only ext4 sets.
	// Anything carrying one of these is ext4 whatever else it says.
	ext4Incompat  = 0x0040 | 0x0080 | 0x0100 | 0x0200 // extents, 64bit, mmp, flex_bg
	ext4RoCompat  = 0x0008 | 0x0010 | 0x0020 | 0x0040 // huge_file, gdt_csum, dir_nlink, extra_isize
	ext4RoCompat2 = 0x0100 | 0x0200 | 0x0400          // quota, bigalloc, metadata_csum
)

// detectAlceml names a device this product already took.
//
// It is the one signature here that no external tool writes, and the one whose
// absence was a real cost rather than a wording problem: blkid does not know it
// and neither does wipefs, so a device carrying it reads as bytes matching
// nothing, and a discovery run over a fleet that had held a simplyblock cluster
// reported that the fleet had no disks at all. Naming it is what lets a caller
// tell its own deployment's leftovers from somebody else's data.
//
// The magic is at offset 0 whatever the logical block size, so it is read as an
// absolute offset rather than against LBA 0. The captured image is 4Kn, and an
// offset counted in blocks would have been read against the wrong one.
func detectAlceml(r regions) (find, bool) {
	if !r.eq(0, alcemlMagic) {
		return find{}, false
	}
	return find{ContentSimplyblock, "simplyblock_alceml", 0,
		"a simplyblock storage superblock at 0"}, true
}

// detectAlcemlPages names a device this product took whose superblock is gone.
//
// The superblock is one block at offset 0, so anything that zeroes a device's
// first few kilobytes erases the only name detectAlceml can read, and what is
// left is a device covered in this product's pages that the catalog has no word
// for. It then falls to the head-only zero rule, which answers correctly only
// when the zeroing happened to reach past the mapping region: on the OKD lab of
// 2026-09-30 exactly the superblock of one disk of twelve had been zeroed, and
// the fleet lost 1.5 TB and its uniformity to that difference.
//
// The page header is the second name and it survives, because it repeats with
// the grid instead of naming the device once. Two headers exist: a page a node
// has written, and a page it has not.
//
// What makes a ten-character word safe to key on is the shape of the block
// rather than the word. An unmapped page is the magic and then zeros to the end
// of its 4096 bytes, so the test is the whole block: a device carrying the word
// in prose, in a backup index, or in somebody else's metadata does not have
// 4086 zeros behind it. A written page's header is not zero-filled and is
// matched on its own magic, which is thirteen bytes this product invented.
//
// The scan is at 4096-byte alignment because the grid is, which also bounds the
// work: a region is scanned in region/4096 comparisons rather than byte by byte.
// Where the grid starts is the device's business and is not assumed here, only
// that a header lands on a block boundary somewhere in what was read.
func detectAlcemlPages(r regions) (find, bool) {
	for _, span := range []struct {
		at   int64
		data []byte
	}{{0, r.head}, {r.gridAt, r.grid}} {
		for off := int64(0); off+alcemlPageSize <= int64(len(span.data)); off += alcemlPageSize {
			if (span.at+off)%alcemlPageSize != 0 {
				break
			}
			block := span.data[off : off+alcemlPageSize]
			switch {
			case bytes.HasPrefix(block, alcemlPageMagic):
				return find{ContentSimplyblock, "simplyblock_alceml", span.at + off,
					fmt.Sprintf("a simplyblock page header at %d", span.at+off)}, true
			case bytes.HasPrefix(block, alcemlUnmappedMagic) &&
				isZero(block[len(alcemlUnmappedMagic):]):
				return find{ContentSimplyblock, "simplyblock_alceml", span.at + off,
					fmt.Sprintf("a simplyblock unwritten-page header at %d", span.at+off)}, true
			}
		}
	}
	return find{}, false
}

// alcemlPageSize is the block a page header occupies and the alignment the grid
// is laid out on. It is the header's size and says nothing about how much data
// a page carries behind it, which this package does not decode.
const alcemlPageSize = 4096

// isZero reports whether every byte is zero.
func isZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// detectBcache names a device holding a block-layer cache.
//
// It is the one format in the catalog whose signature sits behind a zero first
// block: make-bcache starts its superblock at 4096, so the block the blank rule
// reads is zero on every bcache device there is. Without this the device is
// refused only if something else happens to look further, which is not a rule
// anybody can rely on, and the refusal cannot say what it found.
//
// The magic is twenty-four bytes into the superblock, after the checksum, the
// offset, and the version, so it is at 4120 and not at 4096.
func detectBcache(r regions) (find, bool) {
	const off = 4096 + 24
	if !r.eq(off, bcacheMagic) {
		return find{}, false
	}
	return find{ContentForeign, "bcache", off, fmt.Sprintf("a bcache superblock at %d", off-24)}, true
}

// detectExt names the exact member of the ext family. The distinction is worth
// making because a reading that rounded every ext filesystem up to ext4 would
// disagree with the claim annotation for a volume this driver did not create,
// and all three mount through the kernel's ext4 driver anyway.
// extMember names which of the family a superblock belongs to, from the three
// feature words. They are read apart from detectExt because they outlive the
// magic: a wiped ext4 is still legibly ext4, and the excision check names it.
func extMember(r regions) string {
	compat, _ := r.u32(extSuperblock + 92)
	incompat, _ := r.u32(extSuperblock + 96)
	roCompat, _ := r.u32(extSuperblock + 100)
	switch {
	case incompat&ext4Incompat != 0 || roCompat&(ext4RoCompat|ext4RoCompat2) != 0:
		return "ext4"
	case compat&extCompatHasJournal != 0:
		return "ext3"
	}
	return "ext2"
}

func detectExt(r regions) (find, bool) {
	if m, ok := r.u16(extMagicOffset); !ok || m != extMagic {
		return find{}, false
	}
	compat, _ := r.u32(extSuperblock + 92)
	incompat, _ := r.u32(extSuperblock + 96)
	roCompat, _ := r.u32(extSuperblock + 100)

	typ := extMember(r)
	_, _, _ = compat, incompat, roCompat
	return find{ContentFilesystem, typ, extMagicOffset,
		fmt.Sprintf("%s superblock at %d", typ, extSuperblock)}, true
}

// detectXFS matches the XFS superblock, which starts at offset 0.
func detectXFS(r regions) (find, bool) {
	if !r.eq(0, []byte("XFSB")) {
		return find{}, false
	}
	return find{ContentFilesystem, "xfs", 0, "XFS superblock at 0"}, true
}

// detectLVM2 matches a physical-volume label, the one reading that is a stack
// layer rather than a filesystem.
//
// LVM scans the first four 512-byte units whatever the device's logical block
// size is, so this offset is counted in 512-byte units by the format's own
// definition rather than by the device's geometry.
func detectLVM2(r regions) (find, bool) {
	for i := int64(0); i < 4; i++ {
		off := i * 512
		if !r.eq(off, []byte("LABELONE")) {
			continue
		}
		// The label header is id[8], sector[8], crc[4], offset[4], then the
		// type, so a type of "LVM2 001" sits 24 bytes in.
		if t, ok := r.at(off+24, 8); ok && bytes.HasPrefix(t, []byte("LVM2 ")) {
			// A physical volume ceph-volume made is Ceph's, not one the LVM
			// layer may label. It is still a stack layer, so nothing formats
			// over it.
			if tags, ok := cephVolumeTags(r); ok {
				return find{ContentStackLayer, typeCephVolume, off,
					fmt.Sprintf("LVM2 physical-volume label at %d, and %s", off, tags)}, true
			}
			return find{ContentStackLayer, "LVM2_member", off,
				fmt.Sprintf("LVM2 physical-volume label at %d", off)}, true
		}
	}
	return find{}, false
}

// detectLUKS matches both LUKS1 and LUKS2, which share a magic at offset 0 and
// differ in the version that follows it.
func detectLUKS(r regions) (find, bool) {
	if !r.eq(0, []byte{'L', 'U', 'K', 'S', 0xba, 0xbe}) {
		return find{}, false
	}
	detail := "LUKS header at 0"
	if b, ok := r.at(6, 2); ok {
		detail = fmt.Sprintf("LUKS%d header at 0", binary.BigEndian.Uint16(b))
	}
	return find{ContentForeign, "crypto_LUKS", 0, detail}, true
}

// detectGPT matches the GPT header signature, which is the Signature field of
// the GPT header structure rather than anything to do with an EFI system
// partition: every GPT carries it. The primary header is at LBA 1 and the
// backup at the last LBA, and either one alone is enough to refuse the device.
//
// A table whose entries carry another storage system's partition type is named
// for that system rather than as a GPT (foreignstorage.go).
func detectGPT(r regions) (find, bool) {
	sig := []byte("EFI PART")
	primary := r.lbs
	if r.eq(primary, sig) {
		where := fmt.Sprintf("GPT header at %d (LBA 1)", primary)
		if f, ok := ownedGPT(r, primary, where); ok {
			return f, true
		}
		return find{ContentForeign, "gpt", primary, where}, true
	}
	if backup := r.size - r.lbs; backup > 0 && r.eq(backup, sig) {
		where := fmt.Sprintf("backup GPT header at %d (the last LBA)", backup)
		if f, ok := ownedGPT(r, backup, where); ok {
			return f, true
		}
		return find{ContentForeign, "gpt", backup, where}, true
	}
	return find{}, false
}

// detectMBR matches a partition table with at least one used entry. An empty
// table behind the boot signature is not a partition table, and a FAT boot
// sector carries the same signature, which is why choose prefers a more
// specific find at a lower offset.
func detectMBR(r regions) (find, bool) {
	if !r.eq(510, []byte{0x55, 0xAA}) {
		return find{}, false
	}
	table, ok := r.at(446, 64)
	if !ok {
		return find{}, false
	}
	for i := range 4 {
		if table[i*16+4] != 0 { // the partition type byte
			return find{ContentForeign, "dos", 446,
				"MBR partition table at 446, with at least one used entry"}, true
		}
	}
	return find{}, false
}

// FAT carries no single magic, so the BIOS parameter block is validated
// alongside the type string. A boot sector that fails these checks is not
// reported as FAT, and is refused anyway by whatever else the region holds.
func validFATBPB(r regions) bool {
	bytesPerSector, ok := r.u16(0x0B)
	if !ok {
		return false
	}
	switch bytesPerSector {
	case 512, 1024, 2048, 4096:
	default:
		return false
	}
	spc, ok := r.at(0x0D, 1)
	if !ok || spc[0] == 0 || spc[0]&(spc[0]-1) != 0 || spc[0] > 128 {
		return false
	}
	if reserved, ok := r.u16(0x0E); !ok || reserved == 0 {
		return false
	}
	fats, ok := r.at(0x10, 1)
	if !ok || fats[0] < 1 || fats[0] > 2 {
		return false
	}
	media, ok := r.at(0x15, 1)
	if !ok || (media[0] != 0xF0 && media[0] < 0xF8) {
		return false
	}
	return true
}

// detectFAT matches FAT12, FAT16, and FAT32 by their type string, which sits at
// a different offset for FAT32 because its BPB is longer.
func detectFAT(r regions) (find, bool) {
	if !validFATBPB(r) {
		return find{}, false
	}
	for _, c := range []struct {
		off  int64
		want string
		name string
	}{
		{0x52, "FAT32", "FAT32"},
		{0x36, "FAT16", "FAT16"},
		{0x36, "FAT12", "FAT12"},
		{0x36, "FAT", "FAT"},
	} {
		b, ok := r.at(c.off, 8)
		if ok && bytes.HasPrefix(b, []byte(c.want)) {
			return find{ContentForeign, "vfat", c.off,
				fmt.Sprintf("%s boot sector, type at %d", c.name, c.off)}, true
		}
	}
	return find{}, false
}

// detectExFAT matches exFAT, whose type string sits right after the jump
// instruction and which shares nothing else with the FAT family.
func detectExFAT(r regions) (find, bool) {
	if !r.eq(3, []byte("EXFAT   ")) {
		return find{}, false
	}
	return find{ContentForeign, "exfat", 3, "exFAT boot sector, type at 3"}, true
}

// detectBtrfs matches the Btrfs superblock, which sits well inside the head
// region at 64 KiB plus its own 64-byte offset.
func detectBtrfs(r regions) (find, bool) {
	const off = 0x10040
	if !r.eq(off, []byte("_BHRfS_M")) {
		return find{}, false
	}
	return find{ContentForeign, "btrfs", off, fmt.Sprintf("btrfs superblock at %d", off)}, true
}

// detectSwap matches a swap signature, which sits ten bytes before the end of
// the first page and therefore moves with the page size the area was made for.
func detectSwap(r regions) (find, bool) {
	for _, pageSize := range []int64{4096, 8192, 16384, 65536} {
		off := pageSize - 10
		for _, want := range []string{"SWAPSPACE2", "SWAP-SPACE"} {
			if r.eq(off, []byte(want)) {
				return find{ContentForeign, "swap", off,
					fmt.Sprintf("%s signature at %d, for a %d-byte page", want, off, pageSize)}, true
			}
		}
	}
	return find{}, false
}

// mdMagic is the software-RAID superblock magic, stored little-endian.
var mdMagic = []byte{0xfc, 0x4e, 0x2b, 0xa9}

// detectMDRaid matches the four metadata layouts by their documented locations:
// 1.1 at the start, 1.2 one block in, and 1.0 and 0.90 near the end.
//
// The 1.1 case is why this detector earns its place. blkid reports nothing at
// all for a metadata-1.1 member and exits 2, which is the same answer it gives
// for a blank device, on a device that is neither degraded nor unreadable.
//
// The 0.90 case is why the tail candidates are not optional. Both tail layouts
// write nothing at the start of the device, so a member of an array that has
// never been written to has a head of zeros and is blank by the zero rule. The
// catalog is what stands between such a device and a format.
func detectMDRaid(r regions) (find, bool) {
	type candidate struct {
		off  int64
		what string
	}
	cands := []candidate{
		{0, "metadata 1.1, at 0"},
		{4096, "metadata 1.2, at 4096"},
	}
	// 1.0 sits at least 8 KiB from the end, rounded down to a 4 KiB boundary.
	if sectors := r.size / 512; sectors > 16 {
		off := ((sectors - 16) &^ 7) * 512
		cands = append(cands, candidate{off, fmt.Sprintf("metadata 1.0, at %d", off)})
	}
	// 0.90 sits where the kernel's MD_NEW_SIZE_SECTORS puts it: the sector count
	// rounded down to a 64 KiB boundary, less 64 KiB. It is a different offset
	// from 1.0's and has to be tried separately rather than folded into it.
	if sectors := r.size / 512; sectors > 128 {
		off := ((sectors &^ 127) - 128) * 512
		cands = append(cands, candidate{off, fmt.Sprintf("metadata 0.90, at %d", off)})
	}
	for _, c := range cands {
		if r.eq(c.off, mdMagic) {
			return find{ContentForeign, "linux_raid_member", c.off,
				"Linux software-RAID member, " + c.what}, true
		}
	}
	return find{}, false
}

// detectZFS matches a vdev label's uberblock magic. ZFS writes four labels, two
// at the start of the device and two at the end, and each one holds its
// uberblock array 128 KiB in.
func detectZFS(r regions) (find, bool) {
	const labelSize = 256 << 10
	const uberblockArray = 128 << 10
	starts := []int64{0, labelSize, r.size - 2*labelSize, r.size - labelSize}
	le := binary.LittleEndian.AppendUint64(nil, 0x0000000000bab10c)
	be := binary.BigEndian.AppendUint64(nil, 0x0000000000bab10c)
	for _, s := range starts {
		if s < 0 {
			continue
		}
		base := s + uberblockArray
		// The uberblocks are at least 1 KiB apart, so checking that stride
		// covers the array without scanning it byte by byte.
		for off := base; off < base+labelSize/2; off += 1024 {
			if r.eq(off, le) || r.eq(off, be) {
				return find{ContentForeign, "zfs_member", off,
					fmt.Sprintf("ZFS uberblock at %d, in the vdev label at %d", off, s)}, true
			}
		}
	}
	return find{}, false
}

// choose picks the find a reading reports from everything that was located.
//
// The lowest offset wins, because the layer a stack is looking for sits below
// whatever was written on top of it: a device carrying both an LVM label and a
// stale filesystem signature is the label's. GPT is the one exception, and it
// beats the protective MBR that is part of a well-formed GPT rather than a
// separate thing found on the same device, and so does a GPT named for the
// storage system that owns it.
func choose(finds []find) find {
	best := finds[0]
	for _, f := range finds[1:] {
		switch {
		case partitionTable(f.typ) && best.typ == "dos":
			best = f
		case partitionTable(best.typ) && f.typ == "dos":
			// keep the GPT
		case f.offset < best.offset:
			best = f
		}
	}
	return best
}
