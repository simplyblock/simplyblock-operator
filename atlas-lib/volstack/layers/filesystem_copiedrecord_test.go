// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the layer does when a prior-format record sits on a volume it does not
// describe.
//
// The CSI driver keeps the record on the volume's claim, and a claim is a
// portable object: a Velero file-system restore, a GitOps re-apply, or a
// manifest copied to another namespace recreates it with its annotations over a
// newly provisioned, never-written volume. Before the wider zero read below,
// such a volume was mounted on the record's word, the mount failed on the blank
// device, and nothing ever formatted it. The tests here pin the way out: the
// record names the volume it was written for, a record naming this volume is
// never overruled, and a recorded volume whose record names another volume or
// none is read again, further, and formatted only when that read finds nothing
// but zeros.

package layers

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/simplyblock/atlas/blockdev"
)

// headReader is a device whose content reading is fixed and whose head reads as
// zeros up to nonZeroAt, or throughout when nonZeroAt is negative. It records
// every wide read it was asked for.
type headReader struct {
	reading   blockdev.Reading
	nonZeroAt int64
	err       error
	spans     []int64
}

func (r *headReader) Read(context.Context, blockdev.Device) (blockdev.Reading, error) {
	return r.reading, nil
}

func (r *headReader) FirstNonZero(_ context.Context, _ blockdev.Device, n int64) (int64, bool, error) {
	r.spans = append(r.spans, n)
	if r.err != nil {
		return 0, false, r.err
	}
	if r.nonZeroAt >= 0 && r.nonZeroAt < n {
		return r.nonZeroAt, true, nil
	}
	return 0, false, nil
}

// newRecordedFS is the layer over a device read by content, with a record that
// names recorded and was written for owner.
func newRecordedFS(fsType, recorded string, owner RecordOwner, content *headReader) (*Filesystem, *fakeFS) {
	ops := newFakeFS()
	return NewFilesystem(FilesystemConfig{
		FsType:      fsType,
		StagingPath: stagingPath,
		Ops:         ops,
		Content:     content,
		PriorFormat: func(context.Context) (PriorRecord, error) {
			return PriorRecord{FsType: recorded, Owner: owner}, nil
		},
	}), ops
}

// notThisVolume are the owners a record can carry without vouching for the
// volume being staged: copied from another volume's claim, or written before
// records named their volume.
var notThisVolume = []RecordOwner{RecordOwnerAnotherVolume, RecordOwnerUnnamed}

// zeroDevice is a blank reading over a head that is zero as far as any read goes.
func zeroDevice() *headReader {
	return &headReader{reading: blockdev.Reading{Content: blockdev.ContentBlank}, nonZeroAt: -1}
}

// Regression: SFAM-2887. A Velero file-system restore recreated a claim whose
// storage.simplyblock.io/on-disk-filesystem annotation recorded XFS, copied from
// the claim it was backed up from, over a newly provisioned lvol. The device
// read blank, the layer took the record's word that the volume was formatted,
// and mounted it. The mount failed with "bad superblock" on every retry for an
// hour, no mkfs was ever attempted, and the restore never started. The same
// happened to any new claim created with the annotation already set.
func TestFilesystemFormatsAVolumeItsCopiedRecordDoesNotDescribe(t *testing.T) {
	for _, owner := range notThisVolume {
		t.Run(owner.String(), func(t *testing.T) {
			content := zeroDevice()
			l, ops := newRecordedFS("xfs", "xfs", owner, content)

			if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
				t.Fatalf("ensure: %v", err)
			}
			if len(ops.formatted) != 1 || ops.formatted[0].fsType != "xfs" {
				t.Fatalf("a recorded volume that is zero through its head was formatted %+v, want once as xfs",
					ops.formatted)
			}
			if len(ops.mounted) != 1 {
				t.Errorf("mounted %d times after the format, want once", len(ops.mounted))
			}
			if len(content.spans) != 1 || content.spans[0] < RecordedBlankSpan {
				t.Errorf("the format rested on wide reads of %v bytes, want one of at least %d",
					content.spans, RecordedBlankSpan)
			}
		})
	}
}

// Regression: PR #1295 review. A record written for this very volume is the one
// statement that it was formatted, so a blank head on it is a volume that lost
// its first lvol cluster (2 MiB times the data chunk count), not a new one, and
// a zero span of any width is what such a volume shows. It is mounted as the
// record says, never formatted, and no wide read is made: there is nothing it
// could settle.
func TestFilesystemNeverFormatsAVolumeRecordedForItself(t *testing.T) {
	content := zeroDevice()
	l, ops := newRecordedFS("xfs", "xfs", RecordOwnerThisVolume, content)

	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(ops.formatted) != 0 {
		t.Fatalf("formatted a volume whose own record says it carries xfs: %+v", ops.formatted)
	}
	if len(ops.mounted) != 1 {
		t.Errorf("mounted %d times, want once", len(ops.mounted))
	}
	if len(content.spans) != 0 {
		t.Errorf("read %v bytes wide on a volume its own record vouches for", content.spans)
	}
}

// A copied record names the filesystem of the volume it was copied from, which
// says nothing about a volume that was never written. The plan decides what
// that volume is formatted as, exactly as it does for a claim with no record.
//
// Regression: SFAM-2887.
func TestFilesystemFormatsAsThePlanWhenACopiedRecordNamesAnother(t *testing.T) {
	l, ops := newRecordedFS("xfs", "ext4", RecordOwnerAnotherVolume, zeroDevice())

	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(ops.formatted) != 1 || ops.formatted[0].fsType != "xfs" {
		t.Fatalf("formatted %+v, want once as the plan's xfs", ops.formatted)
	}
}

// A plan that names no filesystem formats as the record names, so a restored
// claim gets the filesystem its source volume had rather than the default.
//
// Regression: SFAM-2887.
func TestFilesystemFormatsAsTheRecordWhenThePlanNamesNone(t *testing.T) {
	l, ops := newRecordedFS("", "xfs", RecordOwnerAnotherVolume, zeroDevice())

	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(ops.formatted) != 1 || ops.formatted[0].fsType != "xfs" {
		t.Fatalf("formatted %+v, want once as the recorded xfs", ops.formatted)
	}
}

// The other half of the guard. A recorded volume whose first block is zero but
// which carries data further in is a volume that lost its head, not a new one,
// and formatting it destroys whatever is left. It is refused, and neither
// formatted nor mounted.
func TestFilesystemRefusesARecordedVolumeWithDataPastItsHead(t *testing.T) {
	const at = 3 << 19 // 1.5 MiB
	content := zeroDevice()
	content.nonZeroAt = at
	l, ops := newRecordedFS("xfs", "xfs", RecordOwnerAnotherVolume, content)

	_, err := l.Ensure(context.Background(), belowArtifact())
	if err == nil {
		t.Fatal("staged a recorded volume carrying data at 1.5 MiB")
	}
	if !strings.Contains(err.Error(), strconv.Itoa(at)) {
		t.Errorf("the refusal does not say where the data is: %v", err)
	}
	if len(ops.formatted) != 0 || len(ops.mounted) != 0 {
		t.Errorf("acted on the device anyway: formatted %+v, mounted %+v", ops.formatted, ops.mounted)
	}
}

// A wide read that fails is not evidence of zeros, so it is refused like every
// other read that could not be made.
func TestFilesystemRefusesARecordedVolumeItCannotReadFurther(t *testing.T) {
	content := zeroDevice()
	content.err = errors.New("short read at 1048576")
	l, ops := newRecordedFS("xfs", "xfs", RecordOwnerAnotherVolume, content)

	if _, err := l.Ensure(context.Background(), belowArtifact()); err == nil {
		t.Fatal("staged a recorded volume whose wide read failed")
	}
	if len(ops.formatted) != 0 || len(ops.mounted) != 0 {
		t.Errorf("acted on the device anyway: formatted %+v, mounted %+v", ops.formatted, ops.mounted)
	}
}

// The wide read is the price of a record that contradicts the device, and only
// that case pays it: a blank volume with no record formats on the ordinary
// reading, and a volume carrying a filesystem never gets here.
func TestFilesystemReadsWideOnlyWhenARecordMeetsABlankDevice(t *testing.T) {
	content := zeroDevice()
	l, ops := newRecordedFS("xfs", "", RecordOwnerAnotherVolume, content)
	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(ops.formatted) != 1 {
		t.Fatalf("a blank volume with no record was formatted %d times, want once", len(ops.formatted))
	}
	if len(content.spans) != 0 {
		t.Errorf("read %v bytes wide for a volume with no record", content.spans)
	}

	content = &headReader{reading: blockdev.Reading{Content: blockdev.ContentFilesystem, Type: "xfs"}, nonZeroAt: -1}
	l, _ = newRecordedFS("xfs", "xfs", RecordOwnerThisVolume, content)
	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(content.spans) != 0 {
		t.Errorf("read %v bytes wide for a device that carries its filesystem", content.spans)
	}
}

// An encrypted volume reads as noise whether it is new or not, so zeros say
// nothing about a noise reading. A record there still means mount, never
// format, and no wide read is made.
//
// That holds for a record copied from another volume too. The copy shows that
// the record is not this volume's, not that this volume is empty: a restored or
// failed-over encrypted volume carrying data reads as noise as well when its
// path is degraded or its key is wrong.
func TestFilesystemLeavesAnEncryptedRecordedVolumeToTheRecord(t *testing.T) {
	for _, owner := range []RecordOwner{RecordOwnerThisVolume, RecordOwnerAnotherVolume, RecordOwnerUnnamed} {
		t.Run(owner.String(), func(t *testing.T) {
			content := &headReader{reading: blockdev.Reading{Content: blockdev.ContentForeign}, nonZeroAt: -1}
			ops := newFakeFS()
			l := NewFilesystem(FilesystemConfig{
				FsType:      "xfs",
				StagingPath: stagingPath,
				Ops:         ops,
				Content:     content,
				PriorFormat: func(context.Context) (PriorRecord, error) {
					return PriorRecord{FsType: "xfs", Owner: owner}, nil
				},
				Encrypted: true,
			})

			if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
				t.Fatalf("ensure: %v", err)
			}
			if len(ops.formatted) != 0 {
				t.Fatalf("formatted an encrypted volume recorded as xfs: %+v", ops.formatted)
			}
			if len(content.spans) != 0 {
				t.Errorf("read %v bytes wide on an encrypted volume", content.spans)
			}
		})
	}
}

// On an encrypted volume the plan and record disagreeing is still refused: its
// noise says nothing, so the record is all there is, and the record names a
// filesystem the plan does not declare.
//
// Regression: 2026-09-06-staged-a-filesystem-the-class-did-not-ask-for.
func TestFilesystemRefusesAnEncryptedVolumeRecordedAsAnotherFilesystem(t *testing.T) {
	content := &headReader{reading: blockdev.Reading{Content: blockdev.ContentForeign}, nonZeroAt: -1}
	ops := newFakeFS()
	l := NewFilesystem(FilesystemConfig{
		FsType:      "xfs",
		StagingPath: stagingPath,
		Ops:         ops,
		Content:     content,
		PriorFormat: func(context.Context) (PriorRecord, error) { return PriorRecord{FsType: "ext4"}, nil },
		Encrypted:   true,
	})

	_, err := l.Ensure(context.Background(), belowArtifact())
	if err == nil {
		t.Fatal("staged an encrypted volume recorded as ext4 for a plan asking for xfs")
	}
	for _, want := range []string{"ext4", "xfs"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %s: %v", want, err)
		}
	}
	if len(ops.formatted) != 0 || len(ops.mounted) != 0 {
		t.Errorf("acted on the device anyway: formatted %+v, mounted %+v", ops.formatted, ops.mounted)
	}
}

// An encrypted volume whose plaintext head is zero was never given a
// filesystem either: a new one reads as noise, and a filesystem writes its
// metadata through the crypto layer. It takes the same wide read as any other
// recorded volume that reads blank.
func TestFilesystemFormatsAnEncryptedRecordedVolumeWhosePlaintextIsZero(t *testing.T) {
	content := zeroDevice()
	ops := newFakeFS()
	l := NewFilesystem(FilesystemConfig{
		FsType:      "xfs",
		StagingPath: stagingPath,
		Ops:         ops,
		Content:     content,
		PriorFormat: func(context.Context) (PriorRecord, error) {
			return PriorRecord{FsType: "xfs", Owner: RecordOwnerAnotherVolume}, nil
		},
		Encrypted: true,
	})

	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(ops.formatted) != 1 {
		t.Fatalf("formatted %+v, want once", ops.formatted)
	}
	if len(content.spans) != 1 {
		t.Errorf("wide reads %v, want one", content.spans)
	}
}

// A format over a record is the one format that overrules a statement that the
// volume was formatted, so whoever runs the layer has to be able to say so in
// its log: the layer reports the record it formatted over, and reports nothing
// for an ordinary format.
func TestFilesystemReportsTheRecordItFormattedOver(t *testing.T) {
	l, _ := newRecordedFS("xfs", "ext4", RecordOwnerAnotherVolume, zeroDevice())
	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	p, ok := l.Params().(FilesystemParams)
	if !ok {
		t.Fatalf("Params() = %T, want FilesystemParams", l.Params())
	}
	if p.FormattedOverRecord == nil ||
		*p.FormattedOverRecord != (PriorRecord{FsType: "ext4", Owner: RecordOwnerAnotherVolume}) {
		t.Fatalf("FormattedOverRecord = %+v, want the ext4 record of another volume", p.FormattedOverRecord)
	}

	l, _ = newRecordedFS("xfs", "", RecordOwnerAnotherVolume, zeroDevice())
	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if p := l.Params().(FilesystemParams); p.FormattedOverRecord != nil {
		t.Errorf("an ordinary format reported a record it formatted over: %+v", p.FormattedOverRecord)
	}
}

// A format over a record rests on the head being zero, and the head of a volume
// that lost its first lvol cluster (2 MiB times the data chunk count) is zero
// too. A record naming no volume may be that volume's own, so the format must
// not also discard the rest of it: without the discard, the blocks between
// mkfs's own metadata are left as they were.
//
// Regression: SFAM-2887 follow-up.
func TestFilesystemDoesNotDiscardWhenFormattingOverARecord(t *testing.T) {
	for _, owner := range notThisVolume {
		t.Run(owner.String(), func(t *testing.T) {
			l, ops := newRecordedFS("xfs", "xfs", owner, zeroDevice())
			if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
				t.Fatalf("ensure: %v", err)
			}
			if len(ops.formatted) != 1 {
				t.Fatalf("formatted %+v, want once", ops.formatted)
			}
			if !slices.Contains(ops.formatted[0].options, "-K") {
				t.Errorf("formatted over a record with %v, which discards the whole device",
					ops.formatted[0].options)
			}
		})
	}
}

// A volume with no record is formatted as it always was: mkfs's discard on a
// never-written volume is harmless, and this change does not reach it.
func TestFilesystemDiscardsAsBeforeWithoutARecord(t *testing.T) {
	l, ops := newRecordedFS("xfs", "", RecordOwnerAnotherVolume, zeroDevice())
	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(ops.formatted) != 1 {
		t.Fatalf("formatted %+v, want once", ops.formatted)
	}
	if o := ops.formatted[0].options; slices.Contains(o, "-K") {
		t.Errorf("a volume with no record was formatted with %v", o)
	}
}

// What the layer formatted over lives on it between an observation and the
// format it leads to, so a layer instance that formats twice must not carry it
// from a format over a record into one that is not.
func TestFilesystemForgetsTheRecordBetweenFormats(t *testing.T) {
	recorded := "xfs"
	ops := newFakeFS()
	l := NewFilesystem(FilesystemConfig{
		FsType:      "xfs",
		StagingPath: stagingPath,
		Ops:         ops,
		Content:     zeroDevice(),
		PriorFormat: func(context.Context) (PriorRecord, error) {
			return PriorRecord{FsType: recorded, Owner: RecordOwnerAnotherVolume}, nil
		},
	})

	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if err := ops.Unmount(context.Background(), stagingPath); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	recorded = ""
	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if len(ops.formatted) != 2 {
		t.Fatalf("formatted %d times, want twice", len(ops.formatted))
	}
	if o := ops.formatted[1].options; slices.Contains(o, "-K") {
		t.Errorf("the format with no record carried %v from the one before it", o)
	}
	if p := l.Params().(FilesystemParams); p.FormattedOverRecord != nil {
		t.Errorf("the format with no record reported %+v from the one before it", p.FormattedOverRecord)
	}
}

// A copied record naming ext4 cannot decide what a never-written volume is
// formatted as, since ext4 is no longer created: the default is used.
func TestFilesystemFormatsAsTheDefaultWhenACopiedRecordNamesExt4(t *testing.T) {
	l, ops := newRecordedFS("", "ext4", RecordOwnerAnotherVolume, zeroDevice())
	if _, err := l.Ensure(context.Background(), belowArtifact()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(ops.formatted) != 1 || ops.formatted[0].fsType != "xfs" {
		t.Fatalf("formatted %+v, want once as xfs", ops.formatted)
	}
}
