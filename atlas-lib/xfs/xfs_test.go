// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The mapping from an erasure-coding scheme, a kernel, and a page size to the
// mkfs.xfs options, checked as a table so that no host is needed.

package xfs

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func TestStripeBytes(t *testing.T) {
	for ndcs, want := range map[int]int64{1: 4096, 2: 8192, 4: 16384} {
		if got, ok := StripeBytes(ndcs); !ok || got != want {
			t.Errorf("StripeBytes(%d) = %d, %t, want %d", ndcs, got, ok, want)
		}
	}
	for _, ndcs := range []int{-1, 0, 3, 5, 6, 8, 16} {
		if got, ok := StripeBytes(ndcs); ok {
			t.Errorf("StripeBytes(%d) = %d, want no answer", ndcs, got)
		}
	}
}

func TestParseRelease(t *testing.T) {
	for release, want := range map[string][2]int{
		"6.12.0-55.el10.x86_64":           {6, 12},
		"5.14.0-570.el9_6.aarch64":        {5, 14},
		"6.18.58.1-microsoft-standard":    {6, 18},
		"6.8.0-64-generic":                {6, 8},
		"7.0-rc1":                         {7, 0},
		"6.12\n":                          {6, 12},
		"5.15.0-302.167.6.el9uek.x86_64 ": {5, 15},
	} {
		major, minor, err := ParseRelease(release)
		if err != nil || major != want[0] || minor != want[1] {
			t.Errorf("ParseRelease(%q) = %d, %d, %v, want %v", release, major, minor, err, want)
		}
	}
	for _, release := range []string{"", "linux", "6", "6.", "x.12", "-6.12"} {
		if _, _, err := ParseRelease(release); err == nil {
			t.Errorf("ParseRelease(%q) succeeded", release)
		}
	}
}

func TestMaxBlockBytes(t *testing.T) {
	for name, tt := range map[string]struct {
		kernel Kernel
		want   int64
	}{
		"el9":                          {Kernel{5, 14, 4096, true}, 4096},
		"last kernel without":          {Kernel{6, 11, 4096, true}, 4096},
		"first kernel with":            {Kernel{6, 12, 4096, true}, 65536},
		"newer minor":                  {Kernel{6, 18, 4096, true}, 65536},
		"newer major":                  {Kernel{7, 0, 4096, true}, 65536},
		"without huge pages":           {Kernel{6, 12, 4096, false}, 4096},
		"64K pages, old kernel":        {Kernel{5, 14, 65536, true}, 65536},
		"64K pages without huge pages": {Kernel{6, 12, 65536, false}, 65536},
		"16K pages, old kernel":        {Kernel{6, 1, 16384, true}, 16384},
		"nothing known":                {Kernel{}, 4096},
	} {
		if got := tt.kernel.MaxBlockBytes(); got != tt.want {
			t.Errorf("%s: MaxBlockBytes = %d, want %d", name, got, tt.want)
		}
	}
}

// TestFormatOptions goes from what a volume and a node are to what mkfs.xfs is
// run with.
func TestFormatOptions(t *testing.T) {
	old := Kernel{5, 14, 4096, true}
	current := Kernel{6, 12, 4096, true}
	arm64k := Kernel{5, 14, 65536, true}

	for name, tt := range map[string]struct {
		ndcs   int
		kernel Kernel
		want   string
	}{
		"ndcs 1, old":       {1, old, "-b size=4096 -d su=4096,sw=1 -l su=4096"},
		"ndcs 1, current":   {1, current, "-b size=4096 -d su=4096,sw=1 -l su=4096"},
		"ndcs 2, old":       {2, old, "-b size=4096 -d su=8192,sw=1 -l su=8192"},
		"ndcs 2, current":   {2, current, "-b size=8192 -d su=8192,sw=1 -l su=8192"},
		"ndcs 2, 64K pages": {2, arm64k, "-b size=8192 -d su=8192,sw=1 -l su=8192"},
		"ndcs 4, old":       {4, old, "-b size=4096 -d su=16384,sw=1 -l su=16384"},
		"ndcs 4, current":   {4, current, "-b size=16384 -d su=16384,sw=1 -l su=16384"},
		"ndcs 4, 64K pages": {4, arm64k, "-b size=16384 -d su=16384,sw=1 -l su=16384"},
	} {
		stripe, ok := StripeBytes(tt.ndcs)
		if !ok {
			t.Fatalf("%s: no stripe", name)
		}
		layout := Layout{StripeBytes: stripe, BlockBytes: BlockBytesFor(stripe, tt.kernel.MaxBlockBytes())}
		if got := strings.Join(layout.FormatOptions(), " "); got != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, tt.want)
		}
	}
}

func TestReadBlockBytes(t *testing.T) {
	super := func(magic string, block uint32) *bytes.Reader {
		b := make([]byte, 512)
		copy(b, magic)
		binary.BigEndian.PutUint32(b[4:], block)
		return bytes.NewReader(b)
	}
	if got, ok, err := ReadBlockBytes(super("XFSB", 16384)); err != nil || !ok || got != 16384 {
		t.Errorf("ReadBlockBytes = %d, %t, %v, want 16384", got, ok, err)
	}
	if _, ok, err := ReadBlockBytes(super("\x00\x00\x00\x00", 0)); err != nil || ok {
		t.Errorf("a device without XFS answered %t, %v", ok, err)
	}
	if _, _, err := ReadBlockBytes(bytes.NewReader([]byte("XFS"))); err == nil {
		t.Error("a short read succeeded")
	}
}
