// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Disks that belong to another storage system: Ceph (and so ODF and Rook) in
// each of the three layouts its tools write, and VMware vSAN and ESXi.
//
// These tests are separate from signatures_test.go because what they protect
// is not the wording of a refusal. Every one of these disks was refused before,
// but a ceph-disk OSD and a vSAN disk were refused as Partitioned, which is the
// reason an administrator can override for a stale table.

package blockdev

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// The type GUIDs as they are stored in a GPT partition entry, written out byte
// by byte rather than encoded by a helper: GPT stores the first three fields
// little-endian, and a helper shared with the decoder would agree with it
// whichever byte order both of them got wrong.
var (
	// The "Ceph OSD" type, 4FBD7E29-9D25-41B8-AFD0-062C0CEFF05D.
	cephOSDTypeOnDisk = []byte{
		0x29, 0x7E, 0xBD, 0x4F, 0x25, 0x9D, 0xB8, 0x41,
		0xAF, 0xD0, 0x06, 0x2C, 0x0C, 0xEF, 0xF0, 0x5D,
	}
	// The "VMware Virtual SAN" type, 381CFCCC-7288-11E0-92EE-000C2911D0B2.
	vsanTypeOnDisk = []byte{
		0xCC, 0xFC, 0x1C, 0x38, 0x88, 0x72, 0xE0, 0x11,
		0x92, 0xEE, 0x00, 0x0C, 0x29, 0x11, 0xD0, 0xB2,
	}
	// The "VMware Virsto" type, 77719A0C-A4A0-11E3-A47E-000C29745A24.
	virstoTypeOnDisk = []byte{
		0x0C, 0x9A, 0x71, 0x77, 0xA0, 0xA4, 0xE3, 0x11,
		0xA4, 0x7E, 0x00, 0x0C, 0x29, 0x74, 0x5A, 0x24,
	}
	// The "VMware VMFS" type, AA31E02A-400F-11DB-9590-000C2911D1B8.
	vmfsTypeOnDisk = []byte{
		0x2A, 0xE0, 0x31, 0xAA, 0x0F, 0x40, 0xDB, 0x11,
		0x95, 0x90, 0x00, 0x0C, 0x29, 0x11, 0xD1, 0xB8,
	}
	// The "VMware VMFS-L" type, 4EB2EA39-7855-4790-A79E-FAE495E21F8D, which ESXi
	// from 7.0 gives the ESX-OSData partition.
	vmfslTypeOnDisk = []byte{
		0x39, 0xEA, 0xB2, 0x4E, 0x55, 0x78, 0x90, 0x47,
		0xA7, 0x9E, 0xFA, 0xE4, 0x95, 0xE2, 0x1F, 0x8D,
	}
	// The "Linux filesystem" type, 0FC63DAF-8483-4772-8E79-3D69D8477DE4.
	linuxDataTypeOnDisk = []byte{
		0xAF, 0x3D, 0xC6, 0x0F, 0x83, 0x84, 0x72, 0x47,
		0x8E, 0x79, 0x3D, 0x69, 0xD8, 0x47, 0x7D, 0xE4,
	}
)

// gptHeader writes a GPT header at off whose partition entries start at
// entriesLBA, with the given entry types in order. Entries are 128 bytes, the
// size every tool writes.
func gptHeader(place func(int64, []byte), off, lbs, entriesLBA int64, types ...[]byte) {
	place(off, []byte("EFI PART"))
	var f [8]byte
	binary.LittleEndian.PutUint64(f[:], uint64(entriesLBA))
	place(off+72, f[:])
	binary.LittleEndian.PutUint32(f[:4], 128)
	place(off+80, f[:4]) // the number of entries
	place(off+84, f[:4]) // the size of one entry
	for i, typ := range types {
		place(entriesLBA*lbs+int64(i)*128, typ)
	}
}

// bluestoreLabel writes the label ceph-volume puts at the start of every
// BlueStore device: the magic line, the OSD's UUID as text, and a newline,
// sixty bytes before the encoded label structure.
func bluestoreLabel(place func(int64, []byte)) {
	place(0, []byte("bluestore block device\n"))
	place(23, []byte("6c4a9e3e-5d43-4b5c-9a27-0f1c2b8e7d11\n"))
	place(60, []byte{0x02, 0x01})
}

// U-70: a raw-mode BlueStore OSD, which is what ODF and Rook write on a PVC and
// on a local disk: no partition table and no LVM, the label at offset 0.
func TestRawBlueStoreIsNamedAsCeph(t *testing.T) {
	s := newSynth(8<<20, MinRegionSize)
	bluestoreLabel(s.place)

	got := readOf(t, s)
	if got.Content != ContentForeign || got.Type != "ceph_bluestore" {
		t.Fatalf("a BlueStore label at 0 reads as %s %q, want Foreign ceph_bluestore", got.Content, got.Type)
	}
	if !strings.Contains(got.Detail, "6c4a9e3e-5d43-4b5c-9a27-0f1c2b8e7d11") {
		t.Errorf("Detail does not name the OSD the label belongs to: %s", got.Detail)
	}
}

// U-71: the BlueStore magic somewhere other than offset 0 is not a label. Ceph
// writes it at the start of the device only, and the replicas newer releases
// write at 1 GiB and beyond are outside anything read here.
func TestBlueStoreMagicAwayFromTheStartIsNotCeph(t *testing.T) {
	s := newSynth(8<<20, MinRegionSize)
	s.place(1, []byte("bluestore block device\n"))

	got := readOf(t, s)
	if got.Type == "ceph_bluestore" {
		t.Fatal("the BlueStore magic at 4096 was named as a BlueStore label")
	}
	if got.Content != ContentForeign {
		t.Errorf("Content = %s, want Foreign: the bytes are still there", got.Content)
	}
}

// U-72: a ceph-volume LVM OSD is an LVM physical volume whose metadata carries
// the Ceph tags. It is named as Ceph's rather than as a bare physical volume,
// so the LVM layer does not take it for one it may label. It stays a stack
// layer, which every layer refuses to format over, an encrypted one included.
func TestCephVolumeLVMIsNamedAsCeph(t *testing.T) {
	s := newSynth(8<<20, MinRegionSize)
	lvmLabel(s, 512)
	s.place(4096+512, []byte(`ceph-0b3f2c1e-8a6d-4f5e-9c7b-2d1a0e9f8c7b {
id = "abc"
logical_volumes {
osd-block-6c4a9e3e-5d43-4b5c-9a27-0f1c2b8e7d11 {
tags = ["ceph.osd_id=3", "ceph.cluster_fsid=1a2b3c4d-0000-4000-8000-0123456789ab", "ceph.type=block"]
`))

	got := readOf(t, s)
	if got.Content != ContentStackLayer || got.Type != "ceph_volume" {
		t.Fatalf("a physical volume tagged by ceph-volume reads as %s %q, want StackLayer ceph_volume",
			got.Content, got.Type)
	}
	if !strings.Contains(got.Detail, "1a2b3c4d-0000-4000-8000-0123456789ab") {
		t.Errorf("Detail does not name the Ceph cluster: %s", got.Detail)
	}
}

// U-73: the negative of U-72. A physical volume with no Ceph tags is LVM's,
// and stays a stack layer the LVM layer may label.
func TestPlainLVMIsNotNamedAsCeph(t *testing.T) {
	s := newSynth(8<<20, MinRegionSize)
	lvmLabel(s, 512)
	s.place(4096+512, []byte(`data {
tags = ["storage.simplyblock.io"]
`))

	got := readOf(t, s)
	if got.Content != ContentStackLayer || got.Type != "LVM2_member" {
		t.Fatalf("a plain physical volume reads as %s %q, want StackLayer LVM2_member", got.Content, got.Type)
	}
}

// U-74: the partition types the other storage systems give their partitions,
// on 512-byte and 4Kn devices. ceph-disk wrote the Ceph ones before Luminous
// retired it, and ESXi writes the VMware ones on every disk it formats.
func TestPartitionTypesOfOtherStorageSystemsAreNamed(t *testing.T) {
	cases := []struct {
		name  string
		types [][]byte
		want  string
		says  string
	}{
		{"ceph-disk OSD", [][]byte{cephOSDTypeOnDisk}, "ceph_disk", "Ceph OSD"},
		{"vSAN disk", [][]byte{vsanTypeOnDisk, virstoTypeOnDisk}, "vmware_vsan", "VMware Virtual SAN"},
		{"vSAN behind an unused first entry", [][]byte{make([]byte, 16), virstoTypeOnDisk}, "vmware_vsan", "VMware Virsto"},
		{"ESXi datastore", [][]byte{vmfsTypeOnDisk}, "vmware_esxi", "VMware VMFS"},
		// U-77: an ESXi boot disk installed without a local datastore carries
		// ESX-OSData and no VMFS partition.
		{"ESXi OSData", [][]byte{linuxDataTypeOnDisk, vmfslTypeOnDisk}, "vmware_esxi", "VMware VMFS-L"},
		{"Linux data partition", [][]byte{linuxDataTypeOnDisk}, "gpt", ""},
	}
	for _, c := range cases {
		for _, lbs := range []int64{512, 4096} {
			t.Run(c.name+"/"+itoa(int(lbs)), func(t *testing.T) {
				s := newSynth(8<<20, MinRegionSize)
				gptHeader(s.place, lbs, lbs, 2, c.types...)
				s.place(446+4, []byte{0xEE}) // the protective MBR
				s.place(510, []byte{0x55, 0xAA})

				dev := s.device()
				dev.LogicalBlockSize = uint32(lbs)
				got, err := s.prober().Read(context.Background(), dev)
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
				if got.Content != ContentForeign || got.Type != c.want {
					t.Fatalf("reads as %s %q, want Foreign %s", got.Content, got.Type, c.want)
				}
				if c.says != "" && !strings.Contains(got.Detail, c.says) {
					t.Errorf("Detail does not name the partition type %q: %s", c.says, got.Detail)
				}
			})
		}
	}
}

// U-75: a GPT whose primary header is gone keeps its owner in the backup, whose
// entries sit in the blocks before the last one.
func TestPartitionTypeFoundThroughTheBackupHeader(t *testing.T) {
	const size = 8 << 20
	s := newSynth(size, MinRegionSize)
	last := int64(size/512 - 1)
	gptHeader(s.place, last*512, 512, last-32, vsanTypeOnDisk)

	got := readOf(t, s)
	if got.Type != "vmware_vsan" {
		t.Fatalf("Type = %q, want vmware_vsan from the backup header's entries", got.Type)
	}
}

// U-76: a disk of another storage system is refused under the reason its
// format would earn it from any other owner. The Reading names Ceph or VMware,
// but the overrides apply as they do to any disk: a vSAN disk or a ceph-disk OSD
// carries a partition table, which enablePartitionedDevices accepts. A raw
// BlueStore OSD and a VMFS volume are not blank, like a filesystem, and a
// ceph-volume OSD is an LVM physical volume.
func TestCandidatesRefuseAnotherStorageSystemsDiskAsItsFormat(t *testing.T) {
	const size = 3750748848 * 512
	placeInto := func(s sparse) func(int64, []byte) {
		return func(off int64, b []byte) { s.bytes[off] = append([]byte(nil), b...) }
	}

	vsan := blank(size)
	gptHeader(placeInto(vsan), 512, 512, 2, vsanTypeOnDisk, virstoTypeOnDisk)

	cephDisk := blank(size)
	gptHeader(placeInto(cephDisk), 512, 512, 2, cephOSDTypeOnDisk)

	esxi := blank(size)
	gptHeader(placeInto(esxi), 512, 512, 2, vmfsTypeOnDisk)

	bluestore := blank(size)
	bluestoreLabel(placeInto(bluestore))

	vmfs := blank(size)
	vmfs.bytes[1<<20] = []byte{0x0d, 0xd0, 0x01, 0xc0}

	cephLVM := blank(size)
	cephLVM.bytes[512] = []byte("LABELONE")
	cephLVM.bytes[512+24] = []byte("LVM2 001")
	cephLVM.bytes[4096+512] = []byte(`tags = ["ceph.osd_fsid=6c4a9e3e-5d43-4b5c-9a27-0f1c2b8e7d11", "ceph.type=block"]`)

	cases := map[string]struct {
		content sparse
		typ     string
		reason  Reason
	}{
		"vSAN":            {vsan, "vmware_vsan", ReasonPartitioned},
		"ceph-disk":       {cephDisk, "ceph_disk", ReasonPartitioned},
		"ESXi":            {esxi, "vmware_esxi", ReasonPartitioned},
		"raw BlueStore":   {bluestore, "ceph_bluestore", ReasonNotBlank},
		"VMFS volume":     {vmfs, "VMFS_volume_member", ReasonNotBlank},
		"ceph-volume LVM": {cephLVM, "ceph_volume", ReasonLVMPhysicalVolume},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			in := inspectorOver(t, map[string]sparse{"sdb": c.content}, nil)
			cands, err := in.Candidates(context.Background())
			if err != nil {
				t.Fatalf("collect the candidates: %v", err)
			}

			got := found(t, cands, "sdb")
			if got.Reading.Type != c.typ {
				t.Errorf("read as %q, want %s", got.Reading.Type, c.typ)
			}
			if !got.OnlyRejectedFor(c.reason) {
				t.Errorf("%s was rejected for %v, want %s alone", c.typ, got.Rejections, c.reason)
			}
		})
	}
}

// U-79: a VMFS volume is named at every region size a prober accepts, not only
// at the default. Its header is at 1 MiB, past the head of every region below
// it, and past the window read after the head of every region at or below
// 512 KiB, so the prober reads the block the header is in by itself whenever
// no region it read reaches it.
func TestAVMFSVolumeIsNamedAtEveryRegionSize(t *testing.T) {
	im := loadImage(t, "esxi-vmfs")
	for _, region := range []int64{MinRegionSize, 256 << 10, 512 << 10, DefaultRegionSize} {
		t.Run(itoa(int(region)), func(t *testing.T) {
			p := NewProberWithOpener(
				func(context.Context, Device) (Reader, error) { return im.Reader(), nil },
				WithRegionSize(region))
			got, err := p.Read(context.Background(), im.Device())
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if got.Content != ContentForeign || got.Type != typeVMFSVolume {
				t.Fatalf("reads as %s %q at a %d-byte region, want Foreign %s\ndetail: %s",
					got.Content, got.Type, region, typeVMFSVolume, got.Detail)
			}
		})
	}
}

// U-79, the other side: a block the prober reads by itself fails the probe when
// it cannot be read, like the head and the tail. A VMFS header that could not
// be looked for is not an absent one, and reading the device as blank would
// hand over the datastore.
func TestAnUnreadableVMFSBlockFailsTheProbe(t *testing.T) {
	im := loadImage(t, "esxi-vmfs")
	p := NewProberWithOpener(
		func(context.Context, Device) (Reader, error) {
			return failingAt{im.Reader(), vmfsVolumeAt}, nil
		},
		WithRegionSize(MinRegionSize))
	if got, err := p.Read(context.Background(), im.Device()); err == nil {
		t.Fatalf("Read succeeded as %s %q although the block at %d could not be read",
			got.Content, got.Type, vmfsVolumeAt)
	}
}

// failingAt fails any read that covers one offset.
type failingAt struct {
	Reader
	off int64
}

func (f failingAt) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if off <= f.off && f.off < off+int64(len(p)) {
		return 0, errors.New("medium error")
	}
	return f.Reader.ReadAt(ctx, p, off)
}
