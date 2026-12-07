// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

//go:build linux

// The volume stack against a real kernel.
//
// The unit tests in atlas prove the layers decide correctly given what a fake
// told them. What they cannot prove is that the fakes tell the truth: whether a
// mount really is gone after a release, whether a volume group really comes back
// on a second bring-up rather than being made again, and whether the reading a
// device gives through O_DIRECT is the reading the catalog was written against.
// This suite runs on the node so that nothing is substituted for the kernel.
//
// It is driven by the host-side suite, which builds this binary, publishes the
// nvmet namespaces it names, and passes them in. Absent that, every test skips:
// a developer running the module's tests is not on a node and has no fabric.

package onnode

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/lvm"
	"github.com/simplyblock/atlas/volstack"
	"github.com/simplyblock/atlas/volstack/plans"
)

// stackTimeout bounds one bring-up. A fabric connect waits for a namespace to
// appear, and an mkfs on a slow loop-backed target is not instant, but neither
// is minutes, so a hang fails rather than stalling the run.
const stackTimeout = 5 * time.Minute

// harness is what the host-side driver published for this run.
type harness struct {
	t       *testing.T
	node    *node
	targets []Target
	volume  plans.Volume
	records string
}

// newHarness reads the run's parameters, and skips when they are absent.
func newHarness(t *testing.T) *harness {
	t.Helper()
	if os.Getenv("SB_ONNODE") == "" {
		t.Skip("not running on a node: SB_ONNODE is unset, and this suite needs a real fabric")
	}

	// As many as the driver named, in order, stopping at the first it did not.
	// A case where a volume gains members is told about more of them in its
	// second phase than in its first, so the count is not fixed.
	targets := []Target{readTarget(t, "SB_TARGET")}
	for i := 2; os.Getenv("SB_TARGET"+strconv.Itoa(i)+"_NQN") != ""; i++ {
		targets = append(targets, readTarget(t, "SB_TARGET"+strconv.Itoa(i)))
	}

	// Overridable because a case spanning more than one run of this binary has to
	// find the same stack again, and a directory this process made goes away with
	// it. The mount itself is the node's and outlives either way.
	records := envOr("SB_RECORDS", t.TempDir())
	staging := envOr("SB_STAGING_PATH", filepath.Join(t.TempDir(), "staging"))
	uuid := envOr("SB_VOLUME_UUID", "00000000-0000-0000-0000-000000000000")

	// A volume of its own per case, because the volume group and the logical
	// volume are named after this and two cases sharing one would have the second
	// find the first's, whether or not the device underneath was emptied first.
	//
	// A driven phase is the exception, and has to be: phases come in pairs either
	// side of one volume and are named differently from each other, so taking an
	// identity from their own names would have the second address a volume the
	// first never made. Those are given one by whoever drives them.
	if os.Getenv("SB_PHASED") == "" {
		uuid += "-" + volumeScope(t.Name())
	}

	// The host's identity is the node's rather than the volume's, and the kernel
	// rejects a connect whose hostid is not a UUID. Deriving one from the other
	// tied them together, so naming a volume anything but a UUID stopped the
	// initiator from connecting at all.
	hostID := envOr("SB_HOST_ID", "11111111-2222-3333-4444-555555555555")
	hostNQN := envOr("SB_HOST_NQN", "nqn.2014-08.org.nvmexpress:uuid:"+hostID)
	return &harness{
		t:       t,
		node:    newNode(hostNQN, hostID),
		targets: targets,
		volume: plans.Volume{
			UUID:        uuid,
			StagingPath: staging,
			FsType:      envOr("SB_FSTYPE", "ext4"),
		},
		records: records,
	}
}

// volumeScope reduces a case's name to something short enough to name a volume
// after.
//
// Short because LVM refuses a volume group and a logical volume whose names
// together run past 128 characters, and a case name spelled out in both halves
// of that reaches 170. A digest rather than a truncation, because the cases that
// have to be told apart are exactly the ones whose names begin alike.
func volumeScope(name string) string {
	digest := fnv.New32a()
	_, _ = digest.Write([]byte(name))
	return fmt.Sprintf("%08x", digest.Sum32())
}

func readTarget(t *testing.T, prefix string) Target {
	t.Helper()
	port, err := strconv.Atoi(envOr(prefix+"_PORT", "4420"))
	if err != nil {
		t.Fatalf("%s_PORT: %v", prefix, err)
	}
	nsid, err := strconv.ParseUint(envOr(prefix+"_NSID", "1"), 10, 32)
	if err != nil {
		t.Fatalf("%s_NSID: %v", prefix, err)
	}
	nqn := os.Getenv(prefix + "_NQN")
	if nqn == "" {
		t.Fatalf("%s_NQN is unset, and there is no namespace to bring up without it", prefix)
	}
	return Target{NQN: nqn, Address: envOr(prefix+"_ADDR", "127.0.0.1"), Port: port, NSID: uint32(nsid)}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// requireLVM skips a plan whose layers shell out to LVM when the image carries
// none. The driver decides that, because it can read the image before this
// binary is built, and it is worth distinguishing: the fabric and filesystem
// layers are exercised either way, and skipping all four plans over a tool two
// of them need would leave the suite proving nothing on the images that ship.
func requireLVM(t *testing.T) {
	t.Helper()
	if os.Getenv("SB_NO_LVM") != "" {
		t.Skip("the node's image carries no LVM tooling, so the layers that shell out to it cannot run")
	}
	hideTheTargetBacking(t)
}

// hideTheTargetBacking keeps LVM from reading this volume twice.
//
// One node serves the fabric and consumes it, which no node does in production:
// the namespace is backed by a loop device on the same host that connects to it.
// A physical-volume label written over the fabric therefore lands in bytes LVM
// can also reach directly, it finds one PV identity on two devices, and it
// refuses the volume group outright, saying it cannot update one with duplicate
// PV devices.
//
// Narrowing what LVM looks at is the fix rather than scoping the commands,
// because the commands are right: a compute node cannot see a storage node's
// backing store, and the duplicate exists only because this test collapses the
// two onto one machine.
//
// The narrowing names what to accept rather than what to reject. One block
// device answers to several paths, so excluding the backing store by name leaves
// it reachable under the next one: rejecting /dev/loop2 left LVM finding the very
// same volume at /dev/disk/by-diskseq/15. What a plan may build on is knowable
// and short, and everything outside it is somebody else's.
func hideTheTargetBacking(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	// The namespaces the fabric layer attaches, and the device-mapper nodes the
	// volume layer creates over them. Nothing else on this host belongs to a
	// volume under test.
	const conf = `devices {
	filter = [ "a|^/dev/nvme[0-9]+n[0-9]+$|", "a|^/dev/dm-[0-9]+$|", "r|.*|" ]
	global_filter = [ "a|^/dev/nvme[0-9]+n[0-9]+$|", "a|^/dev/dm-[0-9]+$|", "r|.*|" ]
}
`
	if err := os.WriteFile(filepath.Join(dir, "lvm.conf"), []byte(conf), 0o600); err != nil {
		t.Fatalf("write the LVM configuration this case runs under: %v", err)
	}
	// Inherited by every LVM command the layers run, since they exec children of
	// this process. Restored when the case ends.
	t.Setenv("LVM_SYSTEM_DIR", dir)
}

// runner is the runner under test, recording to this run's own directory.
func (h *harness) runner() *volstack.Runner { return volstack.NewRunner(volstack.NewStore(h.records)) }

// blank makes these namespaces read as empty volumes again.
//
// Every case calls it before it builds anything. The cases share the fabric the
// driver published, so one that did not would be starting from whatever the case
// before it left, and would pass or fail on the order the files happen to sort
// in rather than on what it is testing.
//
// The cases share the fabric the driver published, and a case that formats one
// leaves the filesystem behind for the next. That is not a fixture problem to
// paper over: a plan whose bottom layer is absent is a newly provisioned volume,
// and the layers are entitled to refuse anything else. So the device is actually
// emptied rather than the refusal being relaxed.
//
// Both ends, because the signatures the reading looks for sit at both: the head
// carries everything up to a Btrfs superblock, and the tail carries an md
// metadata-1.0 one.
func (h *harness) blank(ctx context.Context, targets ...Target) {
	h.t.Helper()
	for i, target := range targets {
		plan := h.node.RawBlock(target.Connection())
		handle := fmt.Sprintf("%s-blank-%d", h.volume.UUID, i)

		art, err := h.runner().Up(ctx, handle, plan)
		if err != nil {
			h.t.Fatalf("attach %s in order to blank it: %v", target.NQN, err)
		}
		for _, dev := range art.Devices {
			zero(h.t, dev)
		}
		if err := h.runner().Down(ctx, handle, plan); err != nil {
			h.t.Fatalf("detach %s after blanking it: %v", target.NQN, err)
		}
	}
}

// zeroWindow is written at each end of a device. Comfortably past the furthest
// signature the reading looks for, and small enough that emptying a namespace is
// not what a case spends its time on.
const zeroWindow = 4 << 20

// writeAt puts bytes on a device at an offset, which is how a case builds a
// volume carrying something no tool on the node would produce.
func writeAt(t *testing.T, dev blockdev.Device, off int64, data []byte) {
	t.Helper()
	f, err := os.OpenFile(dev.Path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s to write at %d: %v", dev.Path, off, err)
	}
	defer func() { _ = f.Close() }()

	if _, err := f.WriteAt(data, off); err != nil {
		t.Fatalf("write %d bytes to %s at %d: %v", len(data), dev.Path, off, err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("flush the write to %s: %v", dev.Path, err)
	}
}

func zero(t *testing.T, dev blockdev.Device) {
	t.Helper()
	f, err := os.OpenFile(dev.Path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s to blank it: %v", dev.Path, err)
	}
	defer func() { _ = f.Close() }()

	empty := make([]byte, zeroWindow)
	if _, err := f.WriteAt(empty, 0); err != nil {
		t.Fatalf("blank the head of %s: %v", dev.Path, err)
	}
	if dev.SizeBytes > zeroWindow && dev.SizeBytes <= math.MaxInt64 {
		tail := int64(dev.SizeBytes) - zeroWindow
		if _, err := f.WriteAt(empty, tail); err != nil {
			t.Fatalf("blank the tail of %s: %v", dev.Path, err)
		}
	}
	// The reading opens with O_DIRECT and drops the cache first, so what is still
	// in the page cache is not what it would see.
	if err := f.Sync(); err != nil {
		t.Fatalf("flush the blanking of %s: %v", dev.Path, err)
	}
}

// handle names this volume's stack in the record.
func (h *harness) handle() string { return h.volume.UUID }

// up brings the plan up and fails the test if it could not.
func (h *harness) up(ctx context.Context, plan volstack.Plan) volstack.Artifact {
	h.t.Helper()
	art, err := h.runner().Up(ctx, h.handle(), plan)
	if err != nil {
		h.t.Fatalf("bring the stack up: %v", err)
	}
	return art
}

// down releases the plan, which is the only verb an unstage calls.
func (h *harness) down(ctx context.Context, plan volstack.Plan) {
	h.t.Helper()
	if err := h.runner().Down(ctx, h.handle(), plan); err != nil {
		h.t.Fatalf("bring the stack down: %v", err)
	}
}

// A raw block volume is the plain plan with its top layer absent, so what it
// exposes is a device and never a path. A plan that grew a mount here would be
// one that had put the filesystem back as a conditional.
func TestRawBlockExposesADeviceAndNoPath(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), stackTimeout)
	defer cancel()

	h.blank(ctx, h.targets[0])

	plan := h.node.RawBlock(h.targets[0].Connection())
	art := h.up(ctx, plan)
	t.Cleanup(func() { h.down(context.WithoutCancel(ctx), plan) })

	if len(art.Devices) != 1 {
		t.Fatalf("the fabric exposed %d devices, want the volume's one", len(art.Devices))
	}
	if art.Path != "" {
		t.Errorf("a raw block stack mounted %s, and nothing in its plan mounts", art.Path)
	}
	if _, err := os.Stat(art.Devices[0].Path); err != nil {
		t.Errorf("the device the stack reported does not exist: %v", err)
	}
}

// The plain plan is what NodeStageVolume performs today, and bringing it up
// twice is what kubelet does. The second Up must find the stack and change
// nothing, which for this plan means it must not reformat.
func TestPlainStackIsIdempotent(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), stackTimeout)
	defer cancel()

	h.blank(ctx, h.targets[0])

	plan := h.node.Plain(h.targets[0].Connection(), h.volume)
	first := h.up(ctx, plan)
	t.Cleanup(func() { h.down(context.WithoutCancel(ctx), plan) })

	if first.Path != h.volume.StagingPath {
		t.Fatalf("mounted at %q, want %q", first.Path, h.volume.StagingPath)
	}

	// A file written between the two bring-ups is what a reformat would take
	// away, and it is a stronger assertion than counting mkfs calls: it fails
	// for any reason the data went missing, not only the one anticipated.
	marker := filepath.Join(first.Path, "written-between-bring-ups")
	if err := os.WriteFile(marker, []byte("survive"), 0o600); err != nil {
		t.Fatalf("write into the staged filesystem: %v", err)
	}

	second := h.up(ctx, plan)
	if second.Path != first.Path {
		t.Errorf("the second bring-up mounted %q, want the first's %q", second.Path, first.Path)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the second bring-up did not preserve what the first staged: %v", err)
	}
}

// Release keeps the data. NodeUnstageVolume fires on an ordinary pod restart, so
// a stack that came down and went back up has to come back with what was on it.
func TestPlainStackSurvivesARestage(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), stackTimeout)
	defer cancel()

	h.blank(ctx, h.targets[0])

	plan := h.node.Plain(h.targets[0].Connection(), h.volume)
	art := h.up(ctx, plan)

	marker := filepath.Join(art.Path, "survives-an-unstage")
	want := []byte("the volume's data")
	if err := os.WriteFile(marker, want, 0o600); err != nil {
		t.Fatalf("write into the staged filesystem: %v", err)
	}

	h.down(ctx, plan)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the staging path still answers after a release, so nothing was unmounted")
	}

	again := h.up(ctx, plan)
	t.Cleanup(func() { h.down(context.WithoutCancel(ctx), plan) })

	got, err := os.ReadFile(filepath.Join(again.Path, "survives-an-unstage")) //nolint:gosec // a path the test made
	if err != nil {
		t.Fatalf("the restaged volume lost its data: %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("the restaged volume reads %q, want %q", got, want)
	}
}

// The LVM plan is where reactivation and creation are told apart, and the whole
// risk of the volume layer is in getting that wrong: a volume group read as
// absent is one a bring-up creates over.
func TestLVMStackReactivatesRatherThanRecreating(t *testing.T) {
	requireLVM(t)
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), stackTimeout)
	defer cancel()

	// An LVM plan starts from a volume nothing has been put on yet, and the
	// filesystem cases above ran over this same namespace.
	h.blank(ctx, h.targets[0])

	plan := h.node.LVM(h.targets[0].Connection(), h.volume, plans.LogicalVolumeOptions{})
	art := h.up(ctx, plan)

	marker := filepath.Join(art.Path, "under-the-volume-group")
	want := []byte("not recreated")
	if err := os.WriteFile(marker, want, 0o600); err != nil {
		t.Fatalf("write into the staged filesystem: %v", err)
	}

	h.down(ctx, plan)

	again := h.up(ctx, plan)
	t.Cleanup(func() { h.down(context.WithoutCancel(ctx), plan) })

	got, err := os.ReadFile(filepath.Join(again.Path, "under-the-volume-group")) //nolint:gosec // a path the test made
	if err != nil {
		t.Fatalf("the volume group was recreated rather than reactivated: %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("the reactivated volume reads %q, want %q", got, want)
	}
}

// The striped plan is the only one whose bottom layer is a composite, and the
// order its members are assembled in is what the record has to preserve: a
// stripe over the same members in another order is another device.
func TestStripedStackAssemblesItsMembers(t *testing.T) {
	requireLVM(t)
	h := newHarness(t)
	if len(h.targets) < 2 {
		t.Skip("striping needs a second namespace, and SB_TARGET2_NQN is unset")
	}
	ctx, cancel := context.WithTimeout(context.Background(), stackTimeout)
	defer cancel()

	h.blank(ctx, h.targets...)

	// Said out loud, because a volume group spanning several members still
	// produces a linear volume unless lvcreate is told otherwise. A definition
	// left at its zero value builds a stack that passes every assertion below
	// while striping across nothing.
	definition := lvm.LogicalVolumeDefinition{
		Stripes:          len(h.targets),
		StripeChunkBytes: 64 << 10,
	}
	plan := h.node.Striped(connections(h.targets), h.volume, plans.LogicalVolumeOptions{
		Definition: definition,
	})
	art := h.up(ctx, plan)
	t.Cleanup(func() { h.down(context.WithoutCancel(ctx), plan) })

	if art.Path != h.volume.StagingPath {
		t.Fatalf("mounted at %q, want %q", art.Path, h.volume.StagingPath)
	}
	marker := filepath.Join(art.Path, "across-both-members")
	if err := os.WriteFile(marker, []byte("striped"), 0o600); err != nil {
		t.Fatalf("write into the striped filesystem: %v", err)
	}

	// LVM's own account of the volume, because everything above is satisfied by a
	// linear one: it mounts, it holds the file, and the members are all attached.
	// Whether the data is actually spread across them is visible only here.
	//
	// Asked of LVM rather than of the artifact on purpose. The filesystem layer
	// consumes the geometry below it to align a format and does not carry it
	// upward, which is its business, and a case that asserted otherwise would be
	// describing the plumbing rather than the volume.
	out, err := h.node.manager.Run(ctx, "lvs", "--noheadings", "-o", "stripes",
		h.volume.VolumeGroup()+"/"+h.volume.LogicalVolume())
	if err != nil {
		t.Fatalf("read the stripe count of the volume: %v", err)
	}
	if got, want := strings.TrimSpace(out), strconv.Itoa(len(h.targets)); got != want {
		t.Errorf("LVM reports %s stripes, want %s: the volume spans the members without striping across them",
			got, want)
	}
}
