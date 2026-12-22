// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"strconv"
	"strings"
	"testing"

	"github.com/simplyblock/atlas/ptr"
)

func TestStringSliceHelpers(t *testing.T) {
	in := []string{"a", "b", "c"}
	if !ContainsString(in, "b") {
		t.Fatalf("ContainsString should find b")
	}
	if ContainsString(in, "x") {
		t.Fatalf("ContainsString should not find x")
	}

	out := RemoveString(in, "b")
	if len(out) != 2 || out[0] != "a" || out[1] != "c" {
		t.Fatalf("RemoveString unexpected output: %#v", out)
	}

	if got := JoinList([]string{"x", "y"}); got != "x,y" {
		t.Fatalf("JoinList got %q want x,y", got)
	}
	if got := JoinList(nil); got != "" {
		t.Fatalf("JoinList nil got %q want empty", got)
	}
}

func TestParseSizeAndHumanBytes(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		mode   string
		unit   string
		strict bool
		want   *int64
	}{
		{
			name: "raw number",
			in:   "123",
			mode: "si/iec",
			want: ptr.To(int64(123)),
		},
		{
			name: "iec value",
			in:   "1GiB",
			mode: "si/iec",
			want: ptr.To(int64(1024 * 1024 * 1024)),
		},
		{
			name: "assume unit",
			in:   "2",
			mode: "si/iec",
			unit: "MiB",
			want: ptr.To(int64(2 * 1024 * 1024)),
		},
		{
			name: "invalid unit",
			in:   "2XYZ",
			mode: "si/iec",
			want: nil,
		},
		{
			// Above the old int32 range but valid now that ParseSize returns *int64.
			name: "value above int32 range",
			in:   "3GiB",
			mode: "si/iec",
			want: ptr.To(int64(3 * 1024 * 1024 * 1024)),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseSize(tc.in, tc.mode, tc.unit, tc.strict)
			switch {
			case tc.want == nil && got == nil:
				return
			case tc.want == nil && got != nil:
				t.Fatalf("ParseSize got %v want nil", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("ParseSize got nil want %v", *tc.want)
			case *tc.want != *got:
				t.Fatalf("ParseSize got %v want %v", *got, *tc.want)
			}
		})
	}

	if got := HumanBytes(0, "iec"); got != "0 B" {
		t.Fatalf("HumanBytes zero got %q", got)
	}
	if got := HumanBytes(1024, "iec"); got != "1.0 KiB" {
		t.Fatalf("HumanBytes iec got %q", got)
	}
	if got := HumanBytes(1000, "si"); got != "1.0 KB" {
		t.Fatalf("HumanBytes si got %q", got)
	}
	got := ParseSize("20G", "si/iec", "", false)
	if got == nil {
		t.Fatalf("ParseSize got nil want 20000000000")
		return
	}
	if *got != 20_000_000_000 {
		t.Fatalf("ParseSize got %v want 20000000000", *got)
	}
}

// A minHugePagesSize is bytes on the wire, and its unit decides how many: a bare
// number is gigabytes, G is decimal, Gi is binary.
func TestParseHugePagesSize(t *testing.T) {
	for raw, want := range map[string]int64{
		"16":    16_000_000_000,
		"16G":   16_000_000_000,
		"16Gi":  16 << 30,
		"16GiB": 16 << 30,
		"1T":    1_000_000_000_000,
		" 8G ":  8_000_000_000,
	} {
		got, err := ParseHugePagesSize(raw)
		if err != nil {
			t.Errorf("%q was refused: %v", raw, err)
			continue
		}
		if got != want {
			t.Errorf("%q is %d bytes, want %d", raw, got, want)
		}
	}
}

// A value that is not a size is an error, and the error names the value. It is
// never read as unset: the node would size itself and the stated floor would be
// dropped without a word.
func TestParseHugePagesSizeRefusesWhatIsNotASize(t *testing.T) {
	for _, raw := range []string{"", "0", "0G", "16 gigs", "sixteen", "16X", "1.5G", "-1G"} {
		got, err := ParseHugePagesSize(raw)
		if err == nil {
			t.Errorf("%q was read as %d bytes, want an error", raw, got)
			continue
		}
		if !strings.Contains(err.Error(), strconv.Quote(raw)) {
			t.Errorf("the error for %q does not name the value: %v", raw, err)
		}
	}
}

// A size too large for an int64 is not a size. Multiplied out regardless, it
// wraps into some other number, and a floor nobody wrote is sent: a byte count
// written where gigabytes are read, 137438953472, came out as about 8 EB.
func TestASizeThatDoesNotFitIsRefused(t *testing.T) {
	for _, raw := range []string{
		"137438953472", "18446744074", "17179869184", "100000000000",
		"1Z", "16E", "8Ei", "99999999999999999999",
	} {
		if got, err := ParseHugePagesSize(raw); err == nil {
			t.Errorf("%q was read as %d bytes, want an error", raw, got)
		}
	}
	if got := ParseSize("9223372036854775808", "si/iec", "", false); got != nil {
		t.Errorf("a number past an int64 was read as %d", *got)
	}

	// The largest sizes that do fit are still read.
	if got := ParseSize("8E", "si/iec", "", false); got == nil || *got != 8_000_000_000_000_000_000 {
		t.Errorf("8E was read as %v, want 8000000000000000000", got)
	}
	if got := ParseSize("7Ei", "si/iec", "", false); got == nil || *got != 7<<60 {
		t.Errorf("7Ei was read as %v, want %d", got, int64(7)<<60)
	}
}
