// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the cryptsetup calls, against a recording runner and a temporary
// mapper directory, so no device is touched.

package luks

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

type call struct {
	stdin []byte
	env   []string
	name  string
	args  []string
}

type recorder struct {
	calls []call
	out   []byte
	code  int
}

func (r *recorder) run(_ context.Context, stdin []byte, env []string, name string, args ...string) ([]byte, int, error) {
	r.calls = append(r.calls, call{stdin: slices.Clone(stdin), env: env, name: name, args: args})
	return r.out, r.code, nil
}

var key = bytes.Repeat([]byte{0xa5}, 64)

func argsContainKey(args []string) bool {
	for _, a := range args {
		if strings.Contains(a, string(key)) {
			return true
		}
	}
	return false
}

// L-10.
func TestFormatPassesTheKeyOnStandardInput(t *testing.T) {
	r := &recorder{}
	l := NewWithRunner(r.run, t.TempDir(), t.TempDir())
	if err := l.Format(context.Background(), "/var/lib/x/pvc-1.img", key); err != nil {
		t.Fatalf("Format: %v", err)
	}
	if len(r.calls) != 1 {
		t.Fatalf("%d calls, want 1", len(r.calls))
	}
	c := r.calls[0]
	want := []string{"luksFormat", "--batch-mode", "--type", "luks2",
		"--cipher", "aes-xts-plain64", "--key-size", "512", "--hash", "sha256",
		"--pbkdf", "pbkdf2", "--pbkdf-force-iterations", "1000",
		"--offset", "32768", "--key-file", "-", "/var/lib/x/pvc-1.img"}
	if c.name != "cryptsetup" || !slices.Equal(c.args, want) {
		t.Fatalf("ran %s %q, want cryptsetup %q", c.name, c.args, want)
	}
	if !bytes.Equal(c.stdin, key) {
		t.Fatalf("standard input is %x, want the key", c.stdin)
	}
	if argsContainKey(c.args) {
		t.Fatal("the key appears in an argument")
	}
	if HeaderBytes != 32768*512 {
		t.Fatalf("HeaderBytes is %d, want the offset in bytes", HeaderBytes)
	}
}

// L-11.
func TestOpenDisablesTheKeyringAndUdev(t *testing.T) {
	r := &recorder{}
	l := NewWithRunner(r.run, t.TempDir(), t.TempDir())
	if err := l.Open(context.Background(), "/dev/loop3", "controlplane-storage-pvc-1", key); err != nil {
		t.Fatalf("Open: %v", err)
	}
	c := r.calls[0]
	want := []string{"open", "--type", "luks2", "--disable-keyring", "--key-file", "-",
		"/dev/loop3", "controlplane-storage-pvc-1"}
	if !slices.Equal(c.args, want) {
		t.Fatalf("args %q, want %q", c.args, want)
	}
	if !bytes.Equal(c.stdin, key) || argsContainKey(c.args) {
		t.Fatal("the key is not passed on standard input alone")
	}
	if !slices.Contains(c.env, "DM_DISABLE_UDEV=1") {
		t.Fatalf("environment %q lacks DM_DISABLE_UDEV=1", c.env)
	}
}

// active records the mapping name as device-mapper reports an active one,
// under /sys/block/dm-N/dm/name.
func active(t *testing.T, sys, dm, name string) {
	t.Helper()
	dir := filepath.Join(sys, "block", dm, "dm")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "name"), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// L-12.
func TestCloseOfAMappingNotOpenRunsNothing(t *testing.T) {
	r := &recorder{}
	dir, sys := t.TempDir(), t.TempDir()
	l := NewWithRunner(r.run, dir, sys)
	ctx := context.Background()

	open, err := l.IsOpen("m")
	if err != nil || open {
		t.Fatalf("IsOpen of a missing mapping = %v, %v", open, err)
	}
	if err := l.Close(ctx, "m"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(r.calls) != 0 {
		t.Fatalf("Close of a mapping not open ran %v", r.calls)
	}

	active(t, sys, "dm-0", "other")
	active(t, sys, "dm-3", "m")
	if open, err := l.IsOpen("m"); err != nil || !open {
		t.Fatalf("IsOpen of a present mapping = %v, %v", open, err)
	}
	if got := l.MapperPath("m"); got != filepath.Join(dir, "m") {
		t.Fatalf("MapperPath = %s", got)
	}
	if err := l.Close(ctx, "m"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(r.calls) != 1 || !slices.Equal(r.calls[0].args, []string{"close", "m"}) {
		t.Fatalf("Close ran %v, want cryptsetup close m", r.calls)
	}
	if !slices.Contains(r.calls[0].env, "DM_DISABLE_UDEV=1") {
		t.Fatalf("close environment %q lacks DM_DISABLE_UDEV=1", r.calls[0].env)
	}
}

// L-13.
func TestAFailedCryptsetupReturnsItsOutput(t *testing.T) {
	r := &recorder{out: []byte("Device /dev/loop3 is not a valid LUKS device.\n"), code: 1}
	l := NewWithRunner(r.run, t.TempDir(), t.TempDir())
	err := l.Open(context.Background(), "/dev/loop3", "m", key)
	if err == nil || !strings.Contains(err.Error(), "not a valid LUKS device") {
		t.Fatalf("Open = %v, want an error carrying cryptsetup's output", err)
	}
	if strings.Contains(err.Error(), string(key)) {
		t.Fatal("the error carries the key")
	}
}

// L-14: a node left under the mapper directory without an active mapping
// is not an open mapping, so Close runs nothing.
func TestALeftoverMapperNodeIsNotAnOpenMapping(t *testing.T) {
	r := &recorder{}
	dir := t.TempDir()
	l := NewWithRunner(r.run, dir, t.TempDir())
	if err := os.WriteFile(filepath.Join(dir, "m"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if open, err := l.IsOpen("m"); err != nil || open {
		t.Fatalf("IsOpen of a node without an active mapping = %v, %v, want false", open, err)
	}
	if err := l.Close(context.Background(), "m"); err != nil || len(r.calls) != 0 {
		t.Fatalf("Close = %v after %v, want nothing run", err, r.calls)
	}
}

// L-15: a device-mapper device the kernel is deleting answers EINVAL to a
// read of its name. It is not the mapping asked for, so IsOpen skips it,
// as it skips one removed since the listing, and still finds the mapping.
func TestADeviceBeingDeletedIsSkipped(t *testing.T) {
	sys := t.TempDir()
	for dev, name := range map[string]string{"dm-0": "temporary-cryptsetup-1", "dm-1": "m"} {
		dir := filepath.Join(sys, "block", dev, "dm")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "name"), []byte(name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := NewWithRunner((&recorder{}).run, t.TempDir(), sys)
	l.readFile = func(path string) ([]byte, error) {
		if strings.Contains(path, "dm-0") {
			return nil, &os.PathError{Op: "read", Path: path, Err: syscall.EINVAL}
		}
		return os.ReadFile(path)
	}
	if open, err := l.IsOpen("m"); err != nil || !open {
		t.Fatalf("IsOpen beside a device being deleted = %v, %v, want true", open, err)
	}
	if open, err := l.IsOpen("other"); err != nil || open {
		t.Fatalf("IsOpen of a missing mapping beside a device being deleted = %v, %v, want false", open, err)
	}
}
