// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package nfsexport publishes a pNFS export on its metadata-server host.
//
// An export is a volume stack (the namespace attached, formatted, and mounted)
// with an exports(5) entry in front of it. The stack is the same one the block
// path stages: the consumer builds the plan, volstack's runner walks it, and
// what is left here is the publishing.
package nfsexport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/lvol"
	"github.com/simplyblock/atlas/volstack"
)

// ErrInvalidSpec is a spec no host could assemble.
var ErrInvalidSpec = errors.New("invalid export spec")

// NFSDProcDir is the kernel's nfsd control interface, which exists once the
// module is loaded and the nfsd filesystem is mounted on it.
const NFSDProcDir = "/proc/fs/nfsd"

// FSType is the only filesystem a pNFS SCSI layout can be served from. Not a
// default: no other Linux filesystem implements the export operations nfsd
// needs to hand out block layouts.
const FSType = "xfs"

// ExportsRoot is the directory every export is mounted directly under on its
// metadata server, and the only place the extent diagnostic reads.
const ExportsRoot = "/var/lib/simplyblock/exports"

// LayoutProbeName is the file a pNFS client's node agent writes in an export to
// take the first layout itself. The client resolves a layout's device in the
// mount namespace of the task that asked for it, and only the agent has the
// host's /dev. The device it resolves is cached for every later layout. The
// metadata server's nfsd holds a client's other layouts until it has taken one
// on this file (nfsd.pnfs_probe_name), so the agent is first again after a
// server restart. Both sides read the name from here.
const LayoutProbeName = ".simplyblock-pnfs-layout-probe"

// pnfs is what makes nfsd offer a layout at all. sync is deliberate: a shared
// filesystem cannot acknowledge writes before they land.
var exportOptions = []string{"rw", "sync", "no_subtree_check", "no_root_squash", "pnfs"}

// rootOptions export the directory the exports sit in as the NFSv4 root. mountd
// would offer the container's own root, which is overlayfs and cannot be exported.
var rootOptions = []string{"ro", "no_subtree_check", "fsid=0", "crossmnt"}

// Spec is one export to assemble: which device, where it goes, and who may
// mount it.
type Spec struct {
	// VolumeUUID identifies the backing namespace, which for a simplyblock
	// volume is the logical volume's own id. Not a device path: the kernel
	// assigns those in attach order, so they differ across hosts.
	VolumeUUID string

	// ClusterID and PoolID are where the planner asks after the namespace.
	ClusterID string
	PoolID    string

	// Path is the mount point and the exported directory.
	Path string

	// FSID is what the export is published under. Stable across hosts, so a
	// re-materialized export reproduces the file handles clients hold.
	FSID string

	// Encrypted says the control plane stacks a crypto bdev under this
	// namespace, which makes an unwritten block read as pseudo-random plaintext
	// rather than as zeros. The filesystem layer needs it, or an empty
	// encrypted volume is mistaken for an occupied one and never formatted.
	Encrypted bool

	// Clients is the set allowed to mount, as exports(5) spells it. Empty is
	// refused rather than widened, because the widening is to everyone.
	Clients []string

	// HostNQN is the NVMe host identity to attach the namespace as, when the
	// caller decides it rather than the host: a pNFS metadata server pod is
	// one host across restarts, which its own kernel cannot know. Empty lets
	// the host derive its own.
	HostNQN string

	// Connection is where the namespace is served from, resolved by the
	// caller, for a host that cannot reach the control plane itself. Nil
	// leaves resolving it to the host. It carries DHCHAP secrets, so it
	// travels only between the metadata server pod and its own guest.
	Connection *lvol.Connection
}

// Validate reports whether the spec can be assembled at all.
func (s Spec) Validate() error {
	switch {
	case s.VolumeUUID == "":
		return fmt.Errorf("export: no volume UUID: %w", ErrInvalidSpec)
	case s.Path == "":
		return fmt.Errorf("export: no path: %w", ErrInvalidSpec)
	case s.FSID == "":
		return fmt.Errorf("export: no fsid: %w", ErrInvalidSpec)
	case len(s.Clients) == 0:
		return fmt.Errorf("export %s: no allowed clients: %w", s.Path, ErrInvalidSpec)
	}
	return nil
}

// dropInName is the exports.d file this export owns. From the FSID, because a
// path contains separators.
func (s Spec) dropInName() string { return "pnfs-" + strings.ReplaceAll(s.FSID, ":", "-") + ".exports" }

// StackHandle is what this export's stack record is keyed by. Prefixed so it
// cannot collide with a volume the node plugin staged, which records into the
// same directory.
func (s Spec) StackHandle() string { return "pnfs-" + s.FSID }

// line is the exports(5) entry for this export.
func (s Spec) line() string {
	opts := append(append([]string{}, exportOptions...), "fsid="+s.FSID)
	return entry(s.Path, s.Clients, opts)
}

// entry is one exports(5) line giving every client the same options.
func entry(path string, clients, opts []string) string {
	hosts := make([]string, 0, len(clients))
	for _, c := range clients {
		hosts = append(hosts, c+"("+strings.Join(opts, ",")+")")
	}
	return path + " " + strings.Join(hosts, " ") + "\n"
}

// rootDropInName is the one file carrying the NFSv4 root, because exportfs
// refuses the same path and client listed in two files.
const rootDropInName = "pnfs-root.exports"

// Runner is the subset of volstack.Runner an export walks its stack with.
type Runner interface {
	Up(ctx context.Context, handle string, plan volstack.Plan) (volstack.Artifact, error)
	Grow(ctx context.Context, plan volstack.Plan) error
	Down(ctx context.Context, handle string, plan volstack.Plan) error
}

// Config is what an Assembler needs to reach the host.
type Config struct {
	// Plan is the stack this export sits on: the namespace attached and its
	// filesystem mounted at spec.Path.
	//
	// Injected rather than built here, because resolving where a namespace is
	// published means asking the control plane, and the consumer owns that
	// client. It is called on the teardown path too, which is why it has to
	// answer for a volume this host may no longer reach.
	Plan func(ctx context.Context, spec Spec) (volstack.Plan, error)

	// Stack walks that plan.
	Stack Runner

	// Run executes exportfs. Injected so a test does not need one.
	Run blockdev.Runner

	// ExportsDir is the drop-in directory, conventionally /etc/exports.d.
	ExportsDir string
}

// Assembler builds and removes exports on the host it runs on.
type Assembler struct {
	cfg Config

	// root serializes updates to the shared root file.
	root sync.Mutex
}

// New returns an Assembler, or an error when the configuration cannot work.
func New(cfg Config) (*Assembler, error) {
	switch {
	case cfg.Plan == nil:
		return nil, fmt.Errorf("export: no stack planner: %w", ErrInvalidSpec)
	case cfg.Stack == nil:
		return nil, fmt.Errorf("export: no stack runner: %w", ErrInvalidSpec)
	case cfg.Run == nil:
		return nil, fmt.Errorf("export: no command runner: %w", ErrInvalidSpec)
	case cfg.ExportsDir == "":
		return nil, fmt.Errorf("export: no exports directory: %w", ErrInvalidSpec)
	}
	return &Assembler{cfg: cfg}, nil
}

// Create assembles the export. Every step converges, because the caller is a
// reconciler that runs this on each pass.
func (a *Assembler) Create(ctx context.Context, spec Spec) error {
	if err := spec.Validate(); err != nil {
		return err
	}

	plan, err := a.cfg.Plan(ctx, spec)
	if err != nil {
		return fmt.Errorf("export %s: planning the stack: %w", spec.Path, err)
	}
	if _, err := a.cfg.Stack.Up(ctx, spec.StackHandle(), plan); err != nil {
		return fmt.Errorf("export %s: bringing the stack up: %w", spec.Path, err)
	}

	// The control plane can enlarge the volume under a live export, and no CSI
	// call ever reaches this host to grow the filesystem after it: kubelet
	// stages on the nodes running the pods. Assembly is the only thing here.
	if err := a.cfg.Stack.Grow(ctx, plan); err != nil {
		return fmt.Errorf("export %s: growing onto the volume: %w", spec.Path, err)
	}

	// Published last, which is what makes a half-assembled export invisible to
	// clients rather than briefly broken for them.
	if err := a.writeDropIn(spec); err != nil {
		return err
	}
	if err := a.addToRoot(spec); err != nil {
		return err
	}
	return a.reexport(ctx, spec.Path)
}

// Delete tears the export down in reverse, treating an already-absent step as
// done. The caller is a finalizer, so it has to converge.
func (a *Assembler) Delete(ctx context.Context, spec Spec) error {
	if spec.Path == "" || spec.FSID == "" {
		return fmt.Errorf("export: delete needs a path and an fsid: %w", ErrInvalidSpec)
	}

	// Unpublish first, so no new client arrives while the filesystem is being
	// taken away underneath.
	dropIn := filepath.Join(a.cfg.ExportsDir, spec.dropInName())
	if err := os.Remove(dropIn); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("export %s: removing %s: %w", spec.Path, dropIn, err)
	}
	if err := a.reexport(ctx, spec.Path); err != nil {
		return err
	}

	plan, err := a.cfg.Plan(ctx, spec)
	if err != nil {
		return fmt.Errorf("export %s: planning the stack: %w", spec.Path, err)
	}
	// Down and never Destroy: the volume is the control plane's, and this host
	// only ever held it.
	if err := a.cfg.Stack.Down(ctx, spec.StackHandle(), plan); err != nil {
		return fmt.Errorf("export %s: taking the stack down: %w", spec.Path, err)
	}

	// A non-empty directory holds something this package did not put there.
	if err := os.Remove(spec.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			return fmt.Errorf("export %s: removing the mount point: %w", spec.Path, err)
		}
	}
	return nil
}

// Check reports whether the export is actually mounted and published, without
// changing anything on the host. A probe that repaired what it found broken
// would be a second, undeclared path to the mutations Create already owns.
//
// It does not check nfsd itself: nfsd is a kernel service shared by every
// export a host serves, not a property of one, and the wrapper that brings it
// up (csi-driver's nfsdAssembler) is what checks it.
func (a *Assembler) Check(ctx context.Context, spec Spec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	if err := a.checkMounted(ctx, spec); err != nil {
		return err
	}
	return a.checkPublished(ctx, spec)
}

// checkMounted reports whether spec.Path is a mount point right now. Not
// whether the drop-in file says it should be: a filesystem that was unmounted
// out from under nfsd, by a crash or by hand, leaves every file underneath
// reading as whatever the empty directory holds instead.
func (a *Assembler) checkMounted(ctx context.Context, spec Spec) error {
	out, code, err := a.cfg.Run(ctx, "mountpoint", "-q", spec.Path)
	if err != nil {
		return fmt.Errorf("export %s: running mountpoint: %w", spec.Path, err)
	}
	if code != 0 {
		return fmt.Errorf("export %s: not mounted: %s", spec.Path, strings.TrimSpace(string(out)))
	}
	return nil
}

// checkPublished reports whether nfsd's own table carries the export, which
// is what a client's mount actually depends on -- not the drop-in file this
// package wrote, which nfsd may have failed to read.
func (a *Assembler) checkPublished(ctx context.Context, spec Spec) error {
	out, code, err := a.cfg.Run(ctx, "exportfs", "-v")
	if err != nil {
		return fmt.Errorf("export %s: running exportfs -v: %w", spec.Path, err)
	}
	if code != 0 {
		return fmt.Errorf("export %s: exportfs -v exited %d: %s",
			spec.Path, code, strings.TrimSpace(string(out)))
	}
	if !strings.Contains(string(out), spec.Path) {
		return fmt.Errorf("export %s: not in nfsd's export table", spec.Path)
	}
	return nil
}

// writeDropIn writes the exports entry, replacing whatever was there. Written
// and renamed, because exportfs parses the directory and a torn write publishes
// a malformed export rather than none.
func (a *Assembler) writeDropIn(spec Spec) error {
	if err := os.MkdirAll(a.cfg.ExportsDir, 0o755); err != nil {
		return fmt.Errorf("export %s: creating %s: %w", spec.Path, a.cfg.ExportsDir, err)
	}
	final := filepath.Join(a.cfg.ExportsDir, spec.dropInName())
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, []byte(spec.line()), 0o644); err != nil {
		return fmt.Errorf("export %s: writing %s: %w", spec.Path, tmp, err)
	}
	if err := os.Rename(tmp, final); err != nil {
		return fmt.Errorf("export %s: renaming %s: %w", spec.Path, tmp, err)
	}
	return nil
}

// addToRoot adds this export's clients to the shared root file. Clients are not
// removed with their exports: the root is read-only and holds no data.
func (a *Assembler) addToRoot(spec Spec) error {
	a.root.Lock()
	defer a.root.Unlock()

	final, err := a.rootFile()
	if err != nil {
		return fmt.Errorf("export %s: %w", spec.Path, err)
	}
	clients := slices.Clone(spec.Clients)
	if old, err := os.ReadFile(final); err == nil {
		// The first field is the path. A file without one is empty, which is
		// how the guest image creates it, and holds no clients yet.
		if fields := strings.Fields(string(old)); len(fields) > 1 {
			for _, field := range fields[1:] {
				host, _, _ := strings.Cut(field, "(")
				clients = append(clients, host)
			}
		}
	}
	slices.Sort(clients)
	clients = slices.Compact(clients)

	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, []byte(entry(filepath.Dir(spec.Path), clients, rootOptions)), 0o644); err != nil {
		return fmt.Errorf("export %s: writing %s: %w", spec.Path, tmp, err)
	}
	if err := os.Rename(tmp, final); err != nil {
		return fmt.Errorf("export %s: renaming %s: %w", spec.Path, tmp, err)
	}
	return nil
}

// rootFile is where the root entry is written: the root file in the exports
// directory or, when that is a link, the file it points at. A host whose
// exports directory is lost on restart links it to storage that is not, so nfsd
// starts with every client's address already in an export rather than
// rejecting each request from an unknown client until the exports are
// reassembled. Replacing the link with a file would undo that on the next
// restart.
func (a *Assembler) rootFile() (string, error) {
	link := filepath.Join(a.cfg.ExportsDir, rootDropInName)
	fi, err := os.Lstat(link)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return link, nil // none yet
	case err != nil:
		return "", fmt.Errorf("inspecting the root file: %w", err)
	case fi.Mode()&os.ModeSymlink == 0:
		return link, nil
	}
	target, err := os.Readlink(link)
	if err != nil {
		return "", fmt.Errorf("reading the root file's link: %w", err)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(a.cfg.ExportsDir, target)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", fmt.Errorf("creating the root file's directory: %w", err)
	}
	return target, nil
}

// reexport asks nfsd to re-read the export table.
func (a *Assembler) reexport(ctx context.Context, path string) error {
	out, code, err := a.cfg.Run(ctx, "exportfs", "-ra")
	if err != nil {
		return fmt.Errorf("export %s: exportfs -ra: %w", path, err)
	}
	if code != 0 {
		return fmt.Errorf("export %s: exportfs -ra exited %d: %s",
			path, code, strings.TrimSpace(string(out)))
	}
	return nil
}
