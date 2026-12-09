// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The guest's role machine: a guest boots as a standby and becomes the active
// metadata server only through Promote, at most once per boot
// (design-pnfs-mds-standby.md §5.3, §7.3 step 4).

package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/locks"
	"github.com/simplyblock/atlas/lvol"
	export "github.com/simplyblock/atlas/nfsexport"
	"github.com/simplyblock/atlas/nfsexport/nfsexportrpc"
)

// ErrNotActive refuses a CreateExport on a guest that is not the active one.
// It carries gRPC's FailedPrecondition, a permanent code the runner passes on
// without retrying.
var ErrNotActive = status.Error(codes.FailedPrecondition, "the guest is not the active metadata server")

// Connector connects one volume as hostNQN over every path of conn and returns
// the namespace's block device.
type Connector interface {
	Connect(ctx context.Context, conn lvol.Connection, hostNQN string) (blockdev.Device, error)
}

// StateMounter mounts the state volume's device at dir, formatting it first
// when it carries no filesystem.
type StateMounter interface {
	Mount(ctx context.Context, dev blockdev.Device, dir string) error
	Unmount(ctx context.Context, dir string) error
}

// KeyWriter sets nfsd's reservation key before nfsd starts.
type KeyWriter interface {
	Write(ctx context.Context, key uint64) error
}

// Units starts and stops the guest's units and runs its tmpfiles.
type Units interface {
	Start(ctx context.Context, unit string) error
	Stop(ctx context.Context, unit string) error
	// CreateTmpfiles runs systemd-tmpfiles --create on conf.
	CreateTmpfiles(ctx context.Context, conf string) error
	// AllowNFSD lets the nfsd units start, and RevokeNFSD stops them from
	// starting again. The image gates them so nothing starts nfsd at boot.
	AllowNFSD(ctx context.Context) error
	RevokeNFSD(ctx context.Context) error
}

// Tracker keeps a connection's paths up for the guest's path repair.
type Tracker interface {
	Track(name string, conn lvol.Connection, hostNQN string)
	Forget(name string)
}

// GuestConfig is everything the role machine touches outside itself.
type GuestConfig struct {
	Connector Connector
	Open      Opener
	HostID    func(hostNQN string) ([16]byte, error)
	State     StateMounter
	Key       KeyWriter
	Units     Units
	Tracker   Tracker
	StateDir  string
	Log       Logger

	// ConnectAttempts is how many times a volume's connect is tried, at least
	// one; a connect right after boot sometimes fails transiently.
	ConnectAttempts int
	// ConnectDelay is the wait between two attempts.
	ConnectDelay time.Duration
	// Sleep waits for d or until ctx ends. It defaults to a timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Units Promote starts, in this order: nfsd reads the client-recovery database
// through nfsdcld the moment its threads start.
const (
	unitNFSDCLD = "nfsdcld.service"
	unitNFSD    = "nfs-server.service"

	// tmpfilesConf recreates what the state mount hides; it must run before
	// nfsd starts.
	tmpfilesConf = "/usr/lib/tmpfiles.d/pnfs.conf"
)

// Guest is the role machine. It implements nfsexportrpc.MDS.
//
// promoteMu serializes Promote calls. mu guards the fields Describe reads, so
// Describe answers Promoting while a promotion runs.
type Guest struct {
	cfg       GuestConfig
	promoteMu sync.Mutex

	mu        sync.Mutex
	role      nfsexportrpc.Role
	epoch     uint64
	key       uint64
	attempted uint64
	hostNQN   string
	held      map[string]bool
}

// NewGuest returns a standby guest.
func NewGuest(cfg GuestConfig) *Guest {
	return &Guest{cfg: cfg, role: nfsexportrpc.RoleStandby, held: map[string]bool{}}
}

// Role returns the guest's current role.
func (g *Guest) Role() nfsexportrpc.Role {
	var role nfsexportrpc.Role
	locks.ViaLock(&g.mu, func() { role = g.role })
	return role
}

// Describe reports the role, the accepted epoch, and the key.
func (g *Guest) Describe(context.Context) (nfsexportrpc.Description, error) {
	return locks.WithLockValue(&g.mu, func() (nfsexportrpc.Description, error) {
		return nfsexportrpc.Description{Role: g.role, Epoch: g.epoch, Key: g.key}, nil
	})
}

func (g *Guest) logf(format string, args ...any) {
	if g.cfg.Log != nil {
		g.cfg.Log.Infof(format, args...)
	}
}

// Promote turns a standby into the active guest: connect every volume, fence
// every device, mount the state volume, set nfsd's key, start nfsd. It is
// accepted at most once per boot. A failure returns the guest to a standby,
// and devices already fenced stay fenced.
func (g *Guest) Promote(ctx context.Context, req nfsexportrpc.PromoteRequest) (nfsexportrpc.PromoteResult, error) {
	if err := validatePromote(req); err != nil {
		return nfsexportrpc.PromoteResult{}, err
	}
	return locks.WithLockValue(&g.promoteMu, func() (nfsexportrpc.PromoteResult, error) {
		if res, done := g.admit(req); done {
			return res, nil
		}
		res, err := g.run(ctx, req)
		locks.ViaLock(&g.mu, func() {
			if err != nil || res.Outcome != nfsexportrpc.PromoteActive {
				g.role, g.epoch, g.key = nfsexportrpc.RoleStandby, 0, 0
				return
			}
			g.role = nfsexportrpc.RoleActive
		})
		return res, err
	})
}

func validatePromote(req nfsexportrpc.PromoteRequest) error {
	if req.Epoch == 0 || req.HostNQN == "" {
		return fmt.Errorf("promote: an epoch and a host NQN are required")
	}
	want, err := export.MDSReservationKey(req.StatefulSetUID, req.Epoch)
	if err != nil {
		return fmt.Errorf("promote: deriving the key of epoch %d: %w", req.Epoch, err)
	}
	if req.Key != want {
		return fmt.Errorf("promote: key %x is not the key of epoch %d (%x)", req.Key, req.Epoch, want)
	}
	if req.StateVolume.Connection == nil {
		return fmt.Errorf("promote: the state volume carries no connection")
	}
	for _, e := range req.Exports {
		if e.Connection == nil {
			return fmt.Errorf("promote: export %s carries no connection", e.Path)
		}
	}
	return nil
}

// admit decides whether this call may run, and answers it when it may not. A
// call it admits has moved the guest to Promoting.
func (g *Guest) admit(req nfsexportrpc.PromoteRequest) (res nfsexportrpc.PromoteResult, done bool) {
	locks.ViaLock(&g.mu, func() { res, done = g.admitLocked(req) })
	return res, done
}

// admitLocked is admit with g.mu held.
func (g *Guest) admitLocked(req nfsexportrpc.PromoteRequest) (nfsexportrpc.PromoteResult, bool) {
	stale := nfsexportrpc.PromoteResult{Outcome: nfsexportrpc.PromoteStaleEpoch,
		Message: fmt.Sprintf("epoch %d, the guest is at %d", req.Epoch, max(g.epoch, g.attempted))}
	switch {
	case g.role == nfsexportrpc.RoleActive && req.Epoch == g.epoch:
		return nfsexportrpc.PromoteResult{Outcome: nfsexportrpc.PromoteActive}, true
	case g.role == nfsexportrpc.RoleActive, req.Epoch < g.attempted:
		return stale, true
	}
	g.role, g.epoch, g.key = nfsexportrpc.RolePromoting, req.Epoch, req.Key
	g.attempted = req.Epoch
	g.hostNQN = req.HostNQN
	return nfsexportrpc.PromoteResult{}, false
}

// volume is one device of a promotion: the name the path keeper keeps it
// under, its connection, and the device once connected.
type volume struct {
	name string
	conn lvol.Connection
	dev  blockdev.Device
}

func (g *Guest) run(ctx context.Context, req nfsexportrpc.PromoteRequest) (nfsexportrpc.PromoteResult, error) {
	hostID, err := g.cfg.HostID(req.HostNQN)
	if err != nil {
		return nfsexportrpc.PromoteResult{}, fmt.Errorf("promote: the host id of %s: %w", req.HostNQN, err)
	}
	vols := []*volume{{name: g.cfg.StateDir, conn: *req.StateVolume.Connection}}
	for _, e := range req.Exports {
		vols = append(vols, &volume{name: e.Path, conn: *e.Connection})
	}

	// Connect everything first: a device that does not connect is found before
	// anything is fenced. The volumes connect at once, so a dead node's path
	// costs one connect timeout rather than one per volume.
	errs := make([]error, len(vols))
	var wg sync.WaitGroup
	for i, v := range vols {
		wg.Go(func() { v.dev, errs[i] = g.connect(ctx, v.conn, req.HostNQN) })
	}
	wg.Wait()
	for i, v := range vols {
		if errs[i] != nil {
			return nfsexportrpc.PromoteResult{Outcome: nfsexportrpc.PromoteFenceFailed,
				Device: v.conn.NQN, Step: "connect", Message: errs[i].Error()}, nil
		}
	}

	paths := make([]string, len(vols))
	for i, v := range vols {
		paths[i] = v.dev.Path
	}
	if e := g.fencer(hostID, req.Key).Fence(ctx, paths); e != nil {
		return nfsexportrpc.PromoteResult{Outcome: e.Outcome, Device: e.Device, Step: e.Step, Message: e.Error()}, nil
	}

	for _, v := range vols {
		g.cfg.Tracker.Track(v.name, v.conn, req.HostNQN)
	}
	if err := g.start(ctx, req, vols[0].dev); err != nil {
		for _, v := range vols {
			g.cfg.Tracker.Forget(v.name)
		}
		return nfsexportrpc.PromoteResult{}, err
	}

	locks.ViaLock(&g.mu, func() {
		for _, v := range vols[1:] {
			g.held[v.name] = true
		}
	})
	g.logf("promoted at epoch %d with key %x", req.Epoch, req.Key)
	return nfsexportrpc.PromoteResult{Outcome: nfsexportrpc.PromoteActive}, nil
}

// start is what follows the fence: mount the state volume, set the key, start
// nfsd. A failure undoes what it did, so the standby is as it booted.
func (g *Guest) start(ctx context.Context, req nfsexportrpc.PromoteRequest, state blockdev.Device) error {
	if err := g.cfg.State.Mount(ctx, state, g.cfg.StateDir); err != nil {
		return fmt.Errorf("promote: mounting the state volume: %w", err)
	}
	undo := func() {
		if err := g.cfg.State.Unmount(ctx, g.cfg.StateDir); err != nil {
			g.logf("promote: unmounting the state volume after a failure: %v", err)
		}
	}
	if err := g.cfg.Units.CreateTmpfiles(ctx, tmpfilesConf); err != nil {
		undo()
		return fmt.Errorf("promote: recreating the state volume's files: %w", err)
	}
	if err := g.cfg.Key.Write(ctx, req.Key); err != nil {
		undo()
		return fmt.Errorf("promote: setting nfsd's key: %w", err)
	}
	if err := g.cfg.Units.AllowNFSD(ctx); err != nil {
		undo()
		return fmt.Errorf("promote: letting the nfsd units start: %w", err)
	}
	for _, unit := range []string{unitNFSDCLD, unitNFSD} {
		if err := g.cfg.Units.Start(ctx, unit); err != nil {
			if unit == unitNFSD {
				_ = g.cfg.Units.Stop(ctx, unit)
			}
			if rerr := g.cfg.Units.RevokeNFSD(ctx); rerr != nil {
				g.logf("promote: closing the nfsd gate after a failure: %v", rerr)
			}
			undo()
			return fmt.Errorf("promote: starting %s: %w", unit, err)
		}
	}
	return nil
}

// Guard refuses CreateExport unless the guest is active, and fences an export
// the guest does not hold yet before inner creates it. Check and Delete always
// pass.
func (g *Guest) Guard(inner Assembler) Assembler { return activeGuard{g: g, inner: inner} }

type activeGuard struct {
	g     *Guest
	inner Assembler
}

func (a activeGuard) Create(ctx context.Context, spec export.Spec) error {
	g := a.g
	var role nfsexportrpc.Role
	var held bool
	var hostNQN string
	var key uint64
	locks.ViaLock(&g.mu, func() {
		role, held, hostNQN, key = g.role, g.held[spec.Path], g.hostNQN, g.key
	})
	if role != nfsexportrpc.RoleActive {
		return ErrNotActive
	}
	if !held {
		if err := g.fenceNew(ctx, spec, hostNQN, key); err != nil {
			return err
		}
	}
	if err := a.inner.Create(ctx, spec); err != nil {
		return err
	}
	locks.ViaLock(&g.mu, func() { g.held[spec.Path] = true })
	return nil
}

// connect connects one volume, trying again after ConnectDelay when it fails, up
// to ConnectAttempts times in all.
func (g *Guest) connect(ctx context.Context, conn lvol.Connection, hostNQN string) (blockdev.Device, error) {
	attempts := max(g.cfg.ConnectAttempts, 1)
	var err error
	for i := 1; i <= attempts; i++ {
		var dev blockdev.Device
		if dev, err = g.cfg.Connector.Connect(ctx, conn, hostNQN); err == nil {
			return dev, nil
		}
		if i == attempts {
			break
		}
		g.logf("promote: connecting %s failed on attempt %d of %d: %v", conn.NQN, i, attempts, err)
		if g.sleep(ctx, g.cfg.ConnectDelay) != nil {
			break
		}
	}
	return blockdev.Device{}, err
}

func (g *Guest) sleep(ctx context.Context, d time.Duration) error {
	if g.cfg.Sleep != nil {
		return g.cfg.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *Guest) fenceNew(ctx context.Context, spec export.Spec, hostNQN string, key uint64) error {
	if spec.Connection == nil {
		return fmt.Errorf("export %s: a new export carries no connection to fence it through", spec.Path)
	}
	hostID, err := g.cfg.HostID(hostNQN)
	if err != nil {
		return fmt.Errorf("export %s: the host id of %s: %w", spec.Path, hostNQN, err)
	}
	dev, err := g.connect(ctx, *spec.Connection, hostNQN)
	if err != nil {
		return fmt.Errorf("export %s: connecting before the fence: %w", spec.Path, err)
	}
	if ferr := g.fencer(hostID, key).Fence(ctx, []string{dev.Path}); ferr != nil {
		return fmt.Errorf("export %s: %w", spec.Path, ferr)
	}
	return nil
}

func (g *Guest) fencer(hostID [16]byte, key uint64) *Fencer {
	return &Fencer{Open: g.cfg.Open, HostID: hostID, Key: key, Log: g.cfg.Log}
}

func (a activeGuard) Delete(ctx context.Context, spec export.Spec) error {
	if err := a.inner.Delete(ctx, spec); err != nil {
		return err
	}
	locks.ViaLock(&a.g.mu, func() { delete(a.g.held, spec.Path) })
	return nil
}

func (a activeGuard) Check(ctx context.Context, spec export.Spec) error {
	return a.inner.Check(ctx, spec)
}

var _ nfsexportrpc.MDS = (*Guest)(nil)
