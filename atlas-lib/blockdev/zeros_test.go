// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the wide zero read: how far into a device the first byte that is
// not zero lies, read the same way a content reading is.

package blockdev

import (
	"context"
	"errors"
	"testing"
)

const mib = 1 << 20

// zeroDevice is a device of size bytes served by s.
func zeroDevice(size int64) Device {
	return Device{Path: "/dev/nvme0n1", Name: "nvme0n1", LogicalBlockSize: 512, SizeBytes: uint64(size)}
}

func proberOver(s sparse) *Prober {
	return NewProberWithOpener(func(context.Context, Device) (Reader, error) { return s.Reader(), nil })
}

// A device that was never written reads as zeros as far as the read goes.
func TestFirstNonZeroFindsNothingOnAZeroDevice(t *testing.T) {
	s := sparse{size: 1 << 30}
	at, found, err := proberOver(s).FirstNonZero(context.Background(), zeroDevice(s.size), 2*mib)
	if err != nil {
		t.Fatalf("FirstNonZero: %v", err)
	}
	if found {
		t.Fatalf("a zero device reported a non-zero byte at %d", at)
	}
}

// A byte past the first region is found, at its offset: the read covers the whole
// span it was asked for, not one region of it.
func TestFirstNonZeroFindsDataPastTheFirstRegion(t *testing.T) {
	const want = 3 * mib / 2
	s := sparse{size: 1 << 30, bytes: map[int64][]byte{want: {0x58}}}
	at, found, err := proberOver(s).FirstNonZero(context.Background(), zeroDevice(s.size), 2*mib)
	if err != nil {
		t.Fatalf("FirstNonZero: %v", err)
	}
	if !found || at != want {
		t.Fatalf("FirstNonZero = (%d, %t), want (%d, true)", at, found, want)
	}
}

// Data beyond the span is not looked at: the answer is about the span asked for.
func TestFirstNonZeroStopsAtTheSpan(t *testing.T) {
	s := sparse{size: 1 << 30, bytes: map[int64][]byte{3 * mib: {0x58}}}
	at, found, err := proberOver(s).FirstNonZero(context.Background(), zeroDevice(s.size), 2*mib)
	if err != nil {
		t.Fatalf("FirstNonZero: %v", err)
	}
	if found {
		t.Fatalf("reported a byte at %d, beyond the 2 MiB span", at)
	}
}

// A device smaller than the span is read whole, not past its end.
func TestFirstNonZeroReadsASmallDeviceWhole(t *testing.T) {
	const size = 512 << 10
	s := sparse{size: size, bytes: map[int64][]byte{size - 1: {0x01}}}
	at, found, err := proberOver(s).FirstNonZero(context.Background(), zeroDevice(size), 2*mib)
	if err != nil {
		t.Fatalf("FirstNonZero: %v", err)
	}
	if !found || at != size-1 {
		t.Fatalf("FirstNonZero = (%d, %t), want (%d, true)", at, found, size-1)
	}
}

// A read that fails is an error, never a device of zeros.
func TestFirstNonZeroReportsAFailedRead(t *testing.T) {
	p := NewProberWithOpener(func(context.Context, Device) (Reader, error) { return failingReader{}, nil })
	if _, found, err := p.FirstNonZero(context.Background(), zeroDevice(1<<30), 2*mib); err == nil {
		t.Fatalf("a device that could not be read answered found=%t with no error", found)
	}
}

type failingReader struct{}

func (failingReader) ReadAt(context.Context, []byte, int64) (int, error) {
	return 0, errors.New("input/output error")
}
func (failingReader) Close() error { return nil }
