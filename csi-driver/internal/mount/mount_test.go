// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the mkfs options a filesystem is created with, and for which
// filesystems this driver creates at all. They run without a kernel, a device,
// or a CSI request, which is the point of this package having its own
// boundary.

package mount

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	utilexec "k8s.io/utils/exec"
	testingexec "k8s.io/utils/exec/testing"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

// scriptedResult is one external command's scripted outcome: its combined
// output and its error, in the order the code under test runs commands.
type scriptedResult struct {
	out string
	err error
}

// scriptedExec builds a FakeExec answering successive commands from script and
// recording every invocation's argv, so a test can assert which commands were
// chosen. Scripting more results than the code consumes is fine. Running more
// commands than scripted panics.
func scriptedExec(script []scriptedResult) (*testingexec.FakeExec, *[][]string) {
	fe := &testingexec.FakeExec{}
	calls := &[][]string{}
	for _, r := range script {
		fe.CommandScript = append(fe.CommandScript, func(cmd string, args ...string) utilexec.Cmd {
			*calls = append(*calls, append([]string{cmd}, args...))
			fc := &testingexec.FakeCmd{
				CombinedOutputScript: []testingexec.FakeAction{
					func() ([]byte, []byte, error) { return []byte(r.out), nil, r.err },
				},
			}
			return testingexec.InitFakeCmd(fc, cmd, args...)
		})
	}
	return fe, calls
}

func TestFormatOptions(t *testing.T) {
	for _, vdo := range []bool{false, true} {
		if got := FormatOptions("ext4", nil, vdo); got != nil {
			t.Errorf("FormatOptions(ext4, vdo=%t) = %v, want none", vdo, got)
		}
	}

	got := FormatOptions("xfs", map[string]string{"xfs_su": "32k", "xfs_sw": "4"}, false)
	joined := strings.Join(got, " ")
	for _, want := range []string{"su=32k", "sw=4"} {
		if !strings.Contains(joined, want) {
			t.Errorf("FormatOptions(xfs) = %v, missing %s", got, want)
		}
	}
}

// TestFormatOptionsDefaultsTheStripeGeometry. A class that says nothing about
// striping still gets a geometry, because mkfs.xfs otherwise infers one from the
// device and an NVMe-oF namespace reports nothing useful to infer from.
func TestFormatOptionsDefaultsTheStripeGeometry(t *testing.T) {
	joined := strings.Join(FormatOptions("xfs", nil, false), " ")
	for _, want := range []string{"su=" + defaultXFSStripeUnit, "sw=" + defaultXFSStripeWidth} {
		if !strings.Contains(joined, want) {
			t.Errorf("FormatOptions(xfs, nil) = %q, missing %s", joined, want)
		}
	}
}

func TestFormatOptionsForVDOSkipsStripeAlignmentAndDiscard(t *testing.T) {
	got := FormatOptions("xfs", map[string]string{"xfs_su": "32k", "xfs_sw": "4"}, true)
	joined := strings.Join(got, " ")
	if strings.Contains(joined, "su=") || strings.Contains(joined, "sw=") {
		t.Errorf("FormatOptions(xfs, vdo=true) = %q, want no stripe options at all", joined)
	}
	// -K skips mkfs.xfs's default full-device discard, confirmed live to be the
	// difference between an 11.5s and a 0.13s format on the same 20G VDO
	// volume: VDO's block map processes a discard proportionally to the
	// volume's size, and a freshly created volume has nothing worth discarding.
	if !strings.Contains(joined, "-K") {
		t.Errorf("FormatOptions(xfs, vdo=true) = %q, want -K to skip mkfs.xfs's discard", joined)
	}
	// The feature options still apply unconditionally: whatever
	// xfsFeatureOptions() alone would produce in this environment (it depends
	// on a config file this sandbox does not carry) must still be there ahead
	// of -K, not replaced by it.
	if want := strings.Join(xfsFeatureOptions(), " "); !strings.HasPrefix(joined, want) {
		t.Errorf("FormatOptions(xfs, vdo=true) = %q, want it to start with the feature options %q", joined, want)
	}
}

func TestSupported(t *testing.T) {
	for _, fs := range []string{"ext4", "xfs"} {
		if !Supported(fs) {
			t.Errorf("Supported(%q) = false, want true", fs)
		}
	}
	for _, fs := range []string{"", "btrfs", "zfs", "ntfs"} {
		if Supported(fs) {
			t.Errorf("Supported(%q) = true, want false", fs)
		}
	}
}

// TestFormatOptionsNeedsBothStripeValues. su and sw describe one geometry, so a
// class setting only one of them has described nothing, and mkfs is given the
// defaults rather than half an alignment.
func TestFormatOptionsNeedsBothStripeValues(t *testing.T) {
	for _, half := range []map[string]string{{"xfs_su": "32k"}, {"xfs_sw": "4"}} {
		joined := strings.Join(FormatOptions("xfs", half, false), " ")
		if !strings.Contains(joined, "su="+defaultXFSStripeUnit) {
			t.Errorf("FormatOptions(xfs, %v) = %q, want the default geometry", half, joined)
		}
	}
}

// TestFormatOptionsRejectsAnUnusableStripeWidth. sw multiplies su into the full
// stripe, so a non-positive value would ask mkfs for a stripe of zero width, and
// alignment is dropped rather than guessed.
func TestFormatOptionsRejectsAnUnusableStripeWidth(t *testing.T) {
	for _, sw := range []string{"0", "-1", "many"} {
		joined := strings.Join(FormatOptions("xfs", map[string]string{"xfs_su": "32k", "xfs_sw": sw}, false), " ")
		if strings.Contains(joined, "su=32k") {
			t.Errorf("FormatOptions(xfs, sw=%q) = %q, want no stripe alignment", sw, joined)
		}
	}
}

// The cancellable unmount is umount(8) on the target and nothing else, run
// through the command seam, which is what kills it when its context ends.
func TestUnmountContextRunsUmountOnTheTarget(t *testing.T) {
	fe, calls := scriptedExec([]scriptedResult{{}})
	if err := NewWith(nil, fe).UnmountContext(context.Background(), "/staging/a"); err != nil {
		t.Fatalf("UnmountContext: %v", err)
	}
	if got := strings.Join((*calls)[0], " "); got != "umount /staging/a" {
		t.Errorf("ran %q, want umount /staging/a", got)
	}
}

// A failed unmount carries umount's own words, which name why.
func TestUnmountContextReportsUmountsOutput(t *testing.T) {
	fe, _ := scriptedExec([]scriptedResult{
		{out: "umount.nfs4: /staging/a: device is busy\n", err: errors.New("exit status 16")},
	})
	err := NewWith(nil, fe).UnmountContext(context.Background(), "/staging/a")
	if err == nil || !strings.Contains(err.Error(), "device is busy") {
		t.Errorf("err = %v, want umount's output in it", err)
	}
}

// TestFormatOptionsFollowTheControllersLayout goes from the context the
// controller writes to the mkfs.xfs command line.
func TestFormatOptionsFollowTheControllersLayout(t *testing.T) {
	const fallback = "-d su=16k,sw=1 -l su=16k"
	for name, tt := range map[string]struct {
		stripe, block string
		class         map[string]string
		want          string
	}{
		"ndcs 1":                 {"4096", "4096", nil, "-b size=4096 -d su=4096,sw=1 -l su=4096"},
		"ndcs 2, large":          {"8192", "8192", nil, "-b size=8192 -d su=8192,sw=1 -l su=8192"},
		"ndcs 2, aligned":        {"8192", "4096", nil, "-b size=4096 -d su=8192,sw=1 -l su=8192"},
		"ndcs 4, large":          {"16384", "16384", nil, "-b size=16384 -d su=16384,sw=1 -l su=16384"},
		"ndcs 4, aligned":        {"16384", "4096", nil, "-b size=4096 -d su=16384,sw=1 -l su=16384"},
		"none written":           {"", "", nil, fallback},
		"no block":               {"8192", "", nil, fallback},
		"block above the stripe": {"4096", "8192", nil, fallback},
		"not a power of two":     {"12288", "4096", nil, fallback},
		"not a number":           {"8k", "4k", nil, fallback},
		"negative":               {"-8192", "-4096", nil, fallback},
		"the class states a layout": {
			"8192", "4096", map[string]string{"xfs_su": "32k", "xfs_sw": "4"}, "-d su=32k,sw=4 -l su=32k",
		},
		"the class states only half": {"8192", "4096", map[string]string{"xfs_su": "32k"}, fallback},
	} {
		vc := map[string]string{csicommon.CtxECStripeBytes: tt.stripe, csicommon.CtxXFSBlockBytes: tt.block}
		maps.Copy(vc, tt.class)
		want := strings.TrimSpace(strings.Join(xfsFeatureOptions(), " ") + " " + tt.want)
		if got := strings.Join(FormatOptions("xfs", vc, false), " "); got != want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
	}
}

// A striped volume takes only the block size from the context: the stripe unit
// is the logical volume's, and mkfs.xfs refuses one stated twice. VDO takes
// neither.
func TestFormatOptionsOfALayeredVolume(t *testing.T) {
	vc := map[string]string{csicommon.CtxECStripeBytes: "16384", csicommon.CtxXFSBlockBytes: "16384"}
	if got := strings.Join(StripedFormatOptions("xfs", vc), " "); !strings.HasSuffix(got, "-b size=16384") ||
		strings.Contains(got, "su=") {
		t.Errorf("StripedFormatOptions = %q, want the block size alone", got)
	}
	if got := strings.Join(StripedFormatOptions("xfs", nil), " "); strings.Contains(got, "-b") {
		t.Errorf("StripedFormatOptions = %q without a layout", got)
	}
	got := strings.Join(FormatOptions("xfs", vc, true), " ")
	if strings.Contains(got, "size=") || strings.Contains(got, "su=") {
		t.Errorf("FormatOptions(vdo) = %q, want no layout", got)
	}
}
