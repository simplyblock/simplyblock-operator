// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package luks formats a block device or image as a LUKS2 container, opens
// it as a dm-crypt mapping, closes the mapping, and reports whether one is
// open, by running cryptsetup.
//
// It is a node-level primitive with no Kubernetes shape, which is why it lives
// in atlas-lib: the control-plane storage driver in the CSI driver's module is
// its first consumer, and nothing in it is specific to that driver.
//
// Every key is a random byte string handed to cryptsetup on standard input
// (--key-file -), never in an argument, where any process could read it, or
// in a file. A random key needs no work factor, so the keyslot is derived with
// PBKDF2 at cryptsetup's minimum of 1000 iterations. A memory-hard function
// would allocate up to a gigabyte on every open and protect nothing more.
//
// cryptsetup runs with DM_DISABLE_UDEV=1, so libdevmapper creates a mapping's
// node under /dev/mapper itself instead of waiting for a udev that does not
// run in a container, and opens with --disable-keyring, so the volume key goes
// to dm-crypt directly rather than through a kernel keyring a container may
// not reach.
package luks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	// headerSectors is where the encrypted data starts, in 512-byte sectors:
	// the 16 MiB LUKS2 default, stated so that the header's size is fixed.
	headerSectors = 32768

	// HeaderBytes is the size of the LUKS2 header Format writes, both copies
	// of its metadata and the keyslots. Zeroing it destroys every key.
	HeaderBytes = headerSectors * 512

	// Cipher is the cipher Format sets up: AES-256 in XTS mode, two 256-bit
	// keys, which leaves 128 bits of strength against a quantum search.
	Cipher = "aes-xts-plain64"

	// keyBits is Cipher's key size.
	keyBits = 512
)

// Runner runs a command with stdin on its standard input and env added to its
// environment, and returns its combined output and exit code. err is set only
// when the command could not run.
type Runner func(ctx context.Context, stdin []byte, env []string, name string, args ...string) (
	output []byte, exitCode int, err error)

// Exec is the Runner that runs the command on the host.
func Exec(ctx context.Context, stdin []byte, env []string, name string, args ...string) ([]byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out, exit.ExitCode(), nil
	}
	if err != nil {
		return out, -1, err
	}
	return out, 0, nil
}

// LUKS runs cryptsetup.
type LUKS struct {
	run       Runner
	mapperDir string
	sys       string
	// readFile reads a sysfs attribute, os.ReadFile unless a test replaces
	// it with one that fails the way the kernel does.
	readFile func(string) ([]byte, error)
}

// New returns a LUKS that runs cryptsetup on the host, names mappings under
// /dev/mapper, and asks /sys which are active.
func New() *LUKS { return NewWithRunner(Exec, "/dev/mapper", "/sys") }

// NewWithRunner returns a LUKS that runs commands through run, names
// mappings under mapperDir, and reads active mappings below sys.
func NewWithRunner(run Runner, mapperDir, sys string) *LUKS {
	return &LUKS{run: run, mapperDir: mapperDir, sys: sys, readFile: os.ReadFile}
}

// Format writes a LUKS2 header to device, a block device or an image file,
// with one keyslot that key opens. Anything the device held is lost.
func (l *LUKS) Format(ctx context.Context, device string, key []byte) error {
	return l.cryptsetup(ctx, key, "luksFormat", "--batch-mode", "--type", "luks2",
		"--cipher", Cipher, "--key-size", strconv.Itoa(keyBits), "--hash", "sha256",
		"--pbkdf", "pbkdf2", "--pbkdf-force-iterations", "1000",
		"--offset", strconv.Itoa(headerSectors), "--key-file", "-", device)
}

// Open opens device's LUKS2 container with key as the mapping name, whose
// node is MapperPath(name).
func (l *LUKS) Open(ctx context.Context, device, name string, key []byte) error {
	return l.cryptsetup(ctx, key, "open", "--type", "luks2", "--disable-keyring",
		"--key-file", "-", device, name)
}

// Close closes the mapping name. A mapping that is not open is closed
// already.
func (l *LUKS) Close(ctx context.Context, name string) error {
	open, err := l.IsOpen(name)
	if err != nil || !open {
		return err
	}
	return l.cryptsetup(ctx, nil, "close", name)
}

// IsOpen reports whether device-mapper has the mapping name active, read from
// /sys/block/dm-N/dm/name. A node left under the mapper directory without an
// active mapping behind it is not an open mapping.
func (l *LUKS) IsOpen(name string) (bool, error) {
	files, err := filepath.Glob(filepath.Join(l.sys, "block", "dm-*", "dm", "name"))
	if err != nil {
		return false, fmt.Errorf("list device-mapper devices: %w", err)
	}
	for _, f := range files {
		b, err := l.readFile(f)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
			// Removed since the listing, or being deleted: the kernel answers
			// EINVAL for a device it is freeing, such as the temporary mapping
			// cryptsetup opens to unlock a keyslot. Neither is an open mapping.
			continue
		}
		if err != nil {
			return false, fmt.Errorf("check mapping %s: %w", name, err)
		}
		if strings.TrimSpace(string(b)) == name {
			return true, nil
		}
	}
	return false, nil
}

// MapperPath is the node of the mapping name.
func (l *LUKS) MapperPath(name string) string { return filepath.Join(l.mapperDir, name) }

func (l *LUKS) cryptsetup(ctx context.Context, key []byte, args ...string) error {
	out, code, err := l.run(ctx, key, []string{"DM_DISABLE_UDEV=1"}, "cryptsetup", args...)
	if err != nil {
		return fmt.Errorf("cryptsetup %s: %w", args[0], err)
	}
	if code != 0 {
		return fmt.Errorf("cryptsetup %s exited %d: %s", args[0], code, strings.TrimSpace(string(out)))
	}
	return nil
}
