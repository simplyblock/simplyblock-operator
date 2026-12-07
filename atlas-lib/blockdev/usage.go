// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Who is already using a block device, from the five sources that know.
//
// No single one of them is enough. The mount table knows about filesystems and
// nothing about a disk an LVM volume group has taken; the holders directory
// knows about that and nothing about swap; /proc/swaps knows about swap and
// names devices by whatever path they were activated under; and the kernel's own
// exclusive open knows about all three and about whatever none of them saw,
// while saying nothing about why.
//
// The exclusive open still misses a process that opened the device without
// excluding anyone. SPDK opens a logical block device that way (bdev_aio,
// bdev_uring), so the disk of a running storage node is one the kernel hands
// over, and its bytes read like those a removed deployment left. The fifth
// source is the processes' open files: a device some process holds open is in
// use, whoever opened it and however.
//
// So all five are read, and each one's answer is kept as its own field. A
// discovery run reports to a human who has to decide whether the run was right,
// and "the root filesystem is on it" is a finding that reader can act on where
// "busy" is not.
//
// The mount reading climbs from a partition to the disk that carries it, because
// what a caller is deciding about is the disk: nothing is mounted at
// /dev/nvme1n1, and handing it over would take the root filesystem with it.

package blockdev

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ErrDeviceBusy is what an ExclusiveOpener returns when the kernel refused to
// hand a device over because something holds it.
//
// It is a sentinel rather than the platform's own errno so that the contract is
// the same everywhere and a test can produce the answer without a device: what
// a caller needs to distinguish is a refusal from a probe that could not be
// made, and those are two different things whatever the errno was.
var ErrDeviceBusy = errors.New("blockdev: the kernel holds the device")

// ExclusiveOpener asks the kernel whether it will hand a device over, and
// closes it again immediately.
//
// It returns nil when the device was opened exclusively and nothing holds it,
// ErrDeviceBusy when the kernel refused, and any other error when the probe
// could not be made at all. The third case is not a synonym for either of the
// first two: a device nobody could ask about is a device whose usage is
// unknown, and reporting it as free is how a mounted disk gets handed over.
type ExclusiveOpener func(path string) error

// Usage is what was found to be using one device.
//
// The zero value says nothing is using it, which is only true of a Usage that a
// reading populated: a value nobody filled in reports a free device, so it is
// never constructed except by ReadUsage.
type Usage struct {
	// Mountpoints is where this device or any of its partitions is mounted,
	// ascending. It is empty for a disk that carries a filesystem nothing has
	// mounted.
	Mountpoints []string

	// Swap reports whether this device or one of its partitions is an active
	// swap area.
	Swap bool

	// Holders is the kernel names of the devices stacked directly on top of
	// this one, which is the readable reason a disk an LVM volume group took is
	// not free.
	Holders []string

	// Busy reports that the kernel refused to hand the device over. It is the
	// backstop for everything the three readable sources did not see, and it
	// carries no reason: the kernel does not give one.
	Busy bool

	// ProbeErr is why the exclusive open could not be attempted, when it could
	// not be. A device with a ProbeErr has an unknown usage rather than a free
	// one, and candidate.go rejects it on exactly that ground.
	ProbeErr error

	// OpenBy is the processes holding this device or one of its partitions
	// open, by PID ascending. It is what finds a device opened without
	// excluding anyone, which the exclusive open hands over.
	OpenBy []Process

	// OpenersErr is why the processes' open files could not be read. Like
	// ProbeErr, it leaves the usage unknown rather than free.
	OpenersErr error
}

// InUse reports whether anything was found to be using the device.
func (u Usage) InUse() bool {
	return len(u.Mountpoints) > 0 || u.Swap || len(u.Holders) > 0 || u.Busy || len(u.OpenBy) > 0
}

// Process is a running process that holds a block device open.
type Process struct {
	// PID is the process's ID in the PID namespace of the procfs it was read
	// from: the host's, for a probe pointed at the host's /proc.
	PID int

	// Command is the process's name as /proc/<pid>/comm gives it, which is
	// what a reader recognizes ("reactor_0" for SPDK), or empty when it could
	// not be read.
	Command string
}

func (o Process) String() string {
	if o.Command == "" {
		return fmt.Sprintf("pid %d", o.PID)
	}
	return fmt.Sprintf("%s (pid %d)", o.Command, o.PID)
}

// ProcessReader answers which processes hold each block device open, keyed by
// device number.
//
// An error means the answer is unknown, not that nothing holds anything: a
// device whose openers could not be read is not reported free.
type ProcessReader func() (map[DeviceNumber][]Process, error)

// ReadUsage reads what is using each of the scanned devices, keyed by kernel
// name.
//
// The whole scan is passed in rather than one device at a time because the
// mount table and the swap list are read once for the host, and because
// climbing from a partition to its disk needs the disk's partitions, which is
// what the scan already holds.
//
// An unreadable mount table is a failure and not an empty answer. A host whose
// mounts could not be read is not a host with nothing mounted, and treating it
// as one would hand over the disk the root filesystem is on.
//
// A nil openers reads the processes under cfg's procfs (ReadOpeners). The
// processes are read once for the host, before any device is opened here, so
// this reading's own opens are not among them.
func ReadUsage(cfg ScanConfig, disks []Disk, exclusive ExclusiveOpener,
	openers ProcessReader) (map[string]Usage, error) {
	if exclusive == nil {
		exclusive = OpenExclusive
	}
	if openers == nil {
		proc := cfg.proc()
		openers = func() (map[DeviceNumber][]Process, error) { return ReadOpeners(proc) }
	}
	held, openersErr := openers()

	mounts, err := readMountinfo(cfg.mountinfo())
	if err != nil {
		return nil, err
	}
	swaps, err := readSwaps(cfg.proc())
	if err != nil {
		return nil, err
	}

	byName := make(map[string]Disk, len(disks))
	for _, disk := range disks {
		byName[disk.Name] = disk
	}

	usage := make(map[string]Usage, len(disks))
	for _, disk := range disks {
		u := Usage{Holders: disk.Holders, OpenersErr: openersErr}

		// The device itself, then everything on it: a mount recorded against a
		// partition is a reason the whole disk is not free.
		for _, name := range append([]string{disk.Name}, disk.Partitions...) {
			part, ok := byName[name]
			if !ok {
				continue
			}
			number := DeviceNumber{part.Major, part.Minor}
			u.Mountpoints = append(u.Mountpoints, mounts[number]...)
			u.OpenBy = append(u.OpenBy, held[number]...)
			if swaps[part.Path] || swaps[part.Name] {
				u.Swap = true
			}
		}
		slices.Sort(u.Mountpoints)
		u.Mountpoints = slices.Compact(u.Mountpoints)
		// A process holding the disk and one of its partitions is one opener of
		// the disk.
		slices.SortFunc(u.OpenBy, func(a, b Process) int { return cmp.Compare(a.PID, b.PID) })
		u.OpenBy = slices.CompactFunc(u.OpenBy, func(a, b Process) bool { return a.PID == b.PID })

		// A device with no size has no bytes to hold and no node worth opening.
		// Opening one by path would be a probe against whatever /dev happens to
		// carry at that name.
		if disk.SizeBytes > 0 {
			switch err := exclusive(disk.Path); {
			case err == nil:
			case errors.Is(err, ErrDeviceBusy):
				u.Busy = true
			default:
				u.ProbeErr = err
			}
		}

		usage[disk.Name] = u
	}
	return usage, nil
}

// DeviceNumber is a device's major and minor, which is what a mount is recorded
// against, what an open file of a device resolves to, and the only identifier
// that survives a path being renamed or a device node living under another
// mount namespace's /dev.
type DeviceNumber struct{ Major, Minor uint32 }

// mountinfoFields is how many fields precede the optional ones. The line is
// id, parent, major:minor, root, mountpoint, options, then a variable number of
// optional fields, then a lone dash, then the filesystem type and source.
const mountinfoFields = 6

// readMountinfo reads which device is mounted where.
//
// It reads mountinfo rather than mounts because mountinfo states the device
// numbers, and mounts states only a source string: /dev/mapper/vg0-root,
// /dev/disk/by-uuid/…, and /dev/dm-0 are one device under three names, and
// comparing strings would match one of the three.
func readMountinfo(path string) (map[DeviceNumber][]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("blockdev: read %s: %w", path, err)
	}

	mounts := map[DeviceNumber][]string{}
	for line := range strings.Lines(string(raw)) {
		fields := strings.Fields(line)
		if len(fields) < mountinfoFields {
			continue
		}
		majorText, minorText, ok := strings.Cut(fields[2], ":")
		if !ok {
			continue
		}
		major, err := strconv.ParseUint(majorText, 10, 32)
		if err != nil {
			continue
		}
		minor, err := strconv.ParseUint(minorText, 10, 32)
		if err != nil {
			continue
		}
		key := DeviceNumber{uint32(major), uint32(minor)}
		mounts[key] = append(mounts[key], unescapeMountField(fields[4]))
	}
	return mounts, nil
}

// swapsHeaderPrefix is the first field of the header line /proc/swaps opens
// with, which is not a swap area.
const swapsHeaderPrefix = "Filename"

// readSwaps reads which devices are active swap areas, keyed both by the path
// the swap list names and by that path's last element.
//
// Swap is the one source that names a device by path rather than by number, so
// this is a path match and cannot be anything else. Keying by the last element
// as well is what makes it survive a caller that mounted the host's /dev
// somewhere else: the swap list names the host's /dev/vda where such a caller's
// device paths read /host/dev/vda, and a full-path comparison would match
// nothing and report the swap disk without the reason it is unavailable.
//
// It still does not catch every spelling. An area activated through
// /dev/mapper/vg-swap is named that way here and the device's kernel name is
// dm-1, so neither key matches. That is why this is not the only defense: the
// kernel holds a swap device exclusively, so the exclusive open refuses it
// whatever path it was activated under. What this reading adds is the reason,
// which the kernel does not give.
func readSwaps(proc string) (map[string]bool, error) {
	path := filepath.Join(proc, "swaps")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// A kernel built without swap support exports no file, and a host
			// with swap off exports the header alone. Neither is a failure.
			return nil, nil
		}
		return nil, fmt.Errorf("blockdev: read %s: %w", path, err)
	}

	swaps := map[string]bool{}
	for line := range strings.Lines(string(raw)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] == swapsHeaderPrefix {
			continue
		}
		path := unescapeMountField(fields[0])
		swaps[path] = true
		swaps[filepath.Base(path)] = true
	}
	return swaps, nil
}

// unescapeMountField undoes the octal escaping the kernel applies to the
// characters that would otherwise split a field: space, tab, newline, and
// backslash. A mountpoint at /mnt/my disk arrives with its space written as
// the escape \040, and a caller comparing it against a real path never matches.
func unescapeMountField(field string) string {
	if !strings.Contains(field, `\`) {
		return field
	}
	var out strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] != '\\' || i+3 >= len(field) {
			out.WriteByte(field[i])
			continue
		}
		code, err := strconv.ParseUint(field[i+1:i+4], 8, 8)
		if err != nil {
			out.WriteByte(field[i])
			continue
		}
		out.WriteByte(byte(code))
		i += 3
	}
	return out.String()
}

// ReadOpeners reads which processes hold a block device open, from the open
// files under the procfs at proc.
//
// A process that exits while it is read is skipped: it holds nothing any more.
// Anything else that stops a process's open files from being read fails the
// whole reading, because the device that process holds is then unknown, and an
// unknown device is not a free one.
func ReadOpeners(proc string) (map[DeviceNumber][]Process, error) {
	return readOpeners(proc, blockDeviceNumber)
}

// readOpeners is ReadOpeners with the stat of an open file passed in, which is
// the one Linux-specific step and the one a test has no real device for.
//
// deviceOf follows the magic link /proc/<pid>/fd/<n> to the file the process
// has open and answers whether it is a block device and which one. It is the
// device number and not the link text that is compared: the link text is a
// path in the process's own mount namespace, and a containerized SPDK names
// the host's /dev/sdb by whatever its own /dev calls it.
func readOpeners(proc string, deviceOf func(path string) (DeviceNumber, bool, error)) (map[DeviceNumber][]Process, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, fmt.Errorf("blockdev: list %s: %w", proc, err)
	}

	held := map[DeviceNumber][]Process{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		dir := filepath.Join(proc, entry.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("blockdev: list the open files of pid %d: %w", pid, err)
		}

		command, seen := "", map[DeviceNumber]bool{}
		for _, fd := range fds {
			link := filepath.Join(dir, fd.Name())
			target, err := os.Readlink(link)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("blockdev: read %s: %w", link, err)
			}
			// Only a file under a /dev is followed. A socket, a pipe or an
			// anonymous inode is no device, and following an ordinary file
			// asks its filesystem, which for a FUSE mount whose server hangs
			// does not answer. A device node lives under a /dev, the host's
			// or a container's.
			if !strings.Contains(target, "/dev/") {
				continue
			}
			number, block, err := deviceOf(link)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("blockdev: stat %s: %w", link, err)
			}
			if !block || seen[number] {
				continue
			}
			seen[number] = true
			if command == "" {
				command = readCommand(proc, entry.Name())
			}
			held[number] = append(held[number], Process{PID: pid, Command: command})
		}
	}
	for number := range held {
		slices.SortFunc(held[number], func(a, b Process) int { return cmp.Compare(a.PID, b.PID) })
	}
	return held, nil
}

// readCommand is a process's name, or empty when it could not be read: the
// name is there for the reader, and a process that exited after its open
// files were read held the device all the same.
func readCommand(proc, pid string) string {
	raw, err := os.ReadFile(filepath.Join(proc, pid, "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}
