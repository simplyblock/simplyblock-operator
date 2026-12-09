// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What bringing a stack up and down has to guarantee.
//
// Most of these are about order and about what is not called. A failed bring-up
// that reached for Destroy would remove a volume group holding data that a
// misfiring format check failed to see, and a record written after the first
// side effect leaves paths attached that nothing will ever release.

package volstack

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/simplyblock/atlas/blockdev"
)

// fakeLayer records what was called on it and answers what a test told it to.
type fakeLayer struct {
	name  string
	log   *[]string
	state State

	observeErr error
	ensureErr  error
	releaseErr error

	// exposes is the device this layer hands upward, so a test can assert that
	// each layer received what the one below it produced.
	exposes string

	healthy  bool
	healErr  error
	grownTo  string
	observed []string // the device names this layer was handed, per Observe
	ensured  []string // the device names this layer was handed, per Ensure
}

func (f *fakeLayer) Name() string { return f.name }

func (f *fakeLayer) note(verb string) { *f.log = append(*f.log, f.name+":"+verb) }

func (f *fakeLayer) Observe(_ context.Context, below Artifact) (State, Artifact, error) {
	f.note("observe")
	if d, ok := below.Device(); ok {
		f.observed = append(f.observed, d.Name)
	} else {
		f.observed = append(f.observed, "")
	}
	if f.observeErr != nil {
		return f.state, Artifact{}, f.observeErr
	}
	return f.state, f.exposed(below), f.observeErr
}

// exposed is what this layer reports it currently exposes, which is the same
// artifact Ensure would produce. A layer at StateAbsent exposes nothing.
func (f *fakeLayer) exposed(below Artifact) Artifact {
	if f.state == StateAbsent {
		return Artifact{}
	}
	if f.exposes == "" {
		return below
	}
	return Artifact{Devices: []blockdev.Device{{Name: f.exposes, Path: "/dev/" + f.exposes, SizeBytes: 1 << 30}}}
}

func (f *fakeLayer) Ensure(_ context.Context, below Artifact) (Artifact, error) {
	f.note("ensure")
	if d, ok := below.Device(); ok {
		f.ensured = append(f.ensured, d.Name)
	} else {
		f.ensured = append(f.ensured, "")
	}
	if f.ensureErr != nil {
		return Artifact{}, f.ensureErr
	}
	if f.exposes == "" {
		return below, nil
	}
	return Artifact{Devices: []blockdev.Device{{Name: f.exposes, Path: "/dev/" + f.exposes, SizeBytes: 1 << 30}}}, nil
}

func (f *fakeLayer) Release(_ context.Context, _ Artifact) error {
	f.note("release")
	return f.releaseErr
}

func (f *fakeLayer) Destroy(_ context.Context, _ Artifact) error {
	f.note("destroy")
	return nil
}

// healingLayer adds the optional Healer interface.
type healingLayer struct {
	*fakeLayer
}

func (h healingLayer) Healthy(context.Context, Artifact) (bool, error) {
	h.note("healthy")
	return h.healthy, nil
}

func (h healingLayer) Heal(context.Context, Artifact, Artifact) error {
	h.note("heal")
	if h.healErr != nil {
		return h.healErr
	}
	// A heal that worked leaves a layer that can be read and is serving, which
	// is what the layer under test does: the filesystem layer clears the dead
	// mount and mounts the device again, after which its own Observe answers.
	h.observeErr = nil
	h.healthy = true
	return nil
}

// growingLayer adds the optional Grower interface.
type growingLayer struct {
	*fakeLayer
}

func (g growingLayer) Grow(_ context.Context, below Artifact) (Artifact, error) {
	g.note("grow")
	if g.grownTo == "" {
		return below, nil
	}
	return Artifact{Devices: []blockdev.Device{{Name: g.grownTo}}}, nil
}

func newRunner(t *testing.T) *Runner {
	t.Helper()
	return NewRunner(NewStore(t.TempDir()))
}

// Up walks the plan bottom to top, and asks each layer once.
//
// It does not observe separately: Ensure has to observe in order to know what to
// converge, and for a layer whose observation is a read of the device that would
// be two reads per stage and two answers to one question.
func TestUpWalksBottomToTop(t *testing.T) {
	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1"},
		&fakeLayer{name: "filesystem", log: &log},
	}

	r := newRunner(t)
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}

	want := "fabric:ensure filesystem:ensure"
	if got := strings.Join(log, " "); got != want {
		t.Errorf("call order:\n got %s\nwant %s", got, want)
	}
}

// Each layer receives what the layer below it produced, which is the whole point
// of the artifact traveling upward rather than each layer resolving a path.
func TestUpPassesTheArtifactUpward(t *testing.T) {
	var log []string
	bottom := &fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1"}
	top := &fakeLayer{name: "filesystem", log: &log}

	r := newRunner(t)
	if _, err := r.Up(context.Background(), testHandle, Plan{bottom, top}); err != nil {
		t.Fatalf("Up: %v", err)
	}

	if len(top.ensured) != 1 || top.ensured[0] != "nvme0n1" {
		t.Fatalf("the top layer was handed %v, want the device the bottom exposed", top.ensured)
	}
}

// The record is written before the first Ensure. A crash between a fabric
// connect and the recording of it leaves paths attached that nothing will ever
// release, which this repository has already paid for once.
func TestUpWritesTheRecordBeforeTheFirstSideEffect(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)

	var log []string
	var recordAtEnsure *Record
	probe := &recordingLayer{
		fakeLayer: &fakeLayer{name: "fabric", log: &log},
		onEnsure: func() {
			rec, err := store.Load(testHandle)
			if err == nil {
				recordAtEnsure = &rec
			}
		},
	}

	if _, err := r.Up(context.Background(), testHandle, Plan{probe}); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if recordAtEnsure == nil {
		t.Fatal("no record existed when the first Ensure ran, so a crash there would strand the stack")
	}
	if len(recordAtEnsure.Plan) != 1 || recordAtEnsure.Plan[0].Layer != "fabric" {
		t.Errorf("the record written before the first Ensure did not hold the plan: %+v", recordAtEnsure.Plan)
	}
	if !recordAtEnsure.Plan[0].Attempted {
		t.Error("the layer was not marked attempted before its own Ensure ran")
	}
}

// recordingLayer runs a callback inside Ensure, so a test can look at the world
// as the layer sees it.
type recordingLayer struct {
	*fakeLayer
	onEnsure func()
}

func (l *recordingLayer) Ensure(ctx context.Context, below Artifact) (Artifact, error) {
	if l.onEnsure != nil {
		l.onEnsure()
	}
	return l.fakeLayer.Ensure(ctx, below)
}

// A failed bring-up releases what it brought up, top-down, and never destroys.
// This is the rule the four verbs exist for.
func TestFailedUpUnwindsWithReleaseAndNeverDestroys(t *testing.T) {
	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1"},
		&fakeLayer{name: "lvm", log: &log, exposes: "dm-0"},
		&fakeLayer{name: "filesystem", log: &log, ensureErr: errors.New("mkfs refused the device")},
	}

	r := newRunner(t)
	if _, err := r.Up(context.Background(), testHandle, plan); err == nil {
		t.Fatal("Up returned no error although a layer failed")
	}

	joined := strings.Join(log, " ")
	if strings.Contains(joined, ":destroy") {
		t.Fatalf("a failed bring-up called Destroy, which removes data a failed format check may have misjudged:\n%s", joined)
	}
	if !strings.Contains(joined, "lvm:release") || !strings.Contains(joined, "fabric:release") {
		t.Fatalf("the layers already brought up were not released:\n%s", joined)
	}
	lvmAt, fabricAt := indexOf(log, "lvm:release"), indexOf(log, "fabric:release")
	if lvmAt > fabricAt {
		t.Errorf("unwind released bottom-up; it has to go top-down:\n%s", joined)
	}
}

// The record survives a failed bring-up, so even a process that never retries
// leaves a removable stack behind.
func TestFailedUpKeepsTheRecord(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)
	var log []string
	plan := Plan{&fakeLayer{name: "fabric", log: &log, ensureErr: errors.New("no path")}}

	if _, err := r.Up(context.Background(), testHandle, plan); err == nil {
		t.Fatal("Up returned no error")
	}
	if _, err := store.Load(testHandle); err != nil {
		t.Fatalf("the record is gone after a failed bring-up: %v", err)
	}
}

// Down walks top-down and releases, and removes the record when it is finished.
func TestDownReleasesTopDownAndRemovesTheRecord(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)

	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		&fakeLayer{name: "filesystem", log: &log, state: StateReady},
	}
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	log = nil

	if err := r.Down(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Down: %v", err)
	}

	joined := strings.Join(log, " ")
	if indexOf(log, "filesystem:release") > indexOf(log, "fabric:release") {
		t.Errorf("Down released bottom-up:\n%s", joined)
	}
	if strings.Contains(joined, ":destroy") {
		t.Fatalf("Down called Destroy, which an unstage must never reach:\n%s", joined)
	}
	if _, err := store.Load(testHandle); !errors.Is(err, ErrNoRecord) {
		t.Errorf("the record survived a completed teardown: %v", err)
	}
}

// A layer whose Observe reports StateAbsent has nothing to release, and skipping
// it is what lets a teardown run against a stack that was never fully built.
func TestDownSkipsAbsentLayers(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)

	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		&fakeLayer{name: "filesystem", log: &log, state: StateAbsent},
	}
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	log = nil

	if err := r.Down(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Down: %v", err)
	}
	joined := strings.Join(log, " ")
	if strings.Contains(joined, "filesystem:release") {
		t.Errorf("an absent layer was released:\n%s", joined)
	}
	if !strings.Contains(joined, "fabric:release") {
		t.Errorf("the layer that was present was not released:\n%s", joined)
	}
}

// Regression: a teardown is not abandoned because a layer cannot be observed.
//
// Total path loss is the ordinary way this happens rather than an exotic one:
// the device goes, the mount above it answers EIO, and the filesystem layer's
// Observe reports that as an error rather than as a state. The survey ran before
// any Release, so one unobservable layer refused the whole teardown, leaving the
// dead mount in place and the fabric beneath it connected — the one situation
// every layer's force path was written for.
func TestDownReleasesWhatItCannotObserve(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)

	var log []string
	filesystem := &fakeLayer{name: "filesystem", log: &log, state: StateReady}
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		filesystem,
	}
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	log = nil

	// The device went away under the stack after it was staged.
	filesystem.observeErr = errors.New("the mount is dead, because the device behind it is gone")

	if err := r.Down(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Down refused a teardown it could not survey: %v", err)
	}

	joined := strings.Join(log, " ")
	if !strings.Contains(joined, "filesystem:release") {
		t.Errorf("the dead mount was left in place:\n%s", joined)
	}
	if !strings.Contains(joined, "fabric:release") {
		t.Errorf("the layer under the dead mount was never released:\n%s", joined)
	}
	if indexOf(log, "filesystem:release") > indexOf(log, "fabric:release") {
		t.Errorf("Down released bottom-up:\n%s", joined)
	}
	if _, err := store.Load(testHandle); !errors.Is(err, ErrNoRecord) {
		t.Errorf("the record survived a completed teardown: %v", err)
	}
}

// The same teardown still reports a release that fails, because a stack that is
// still up is not one whose record may go.
func TestDownReportsAFailedReleaseAfterASurveyItCouldNotFinish(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)

	var log []string
	filesystem := &fakeLayer{name: "filesystem", log: &log, state: StateReady}
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		filesystem,
	}
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	filesystem.observeErr = errors.New("the mount is dead")
	filesystem.releaseErr = errors.New("umount: target is busy")

	if err := r.Down(context.Background(), testHandle, plan); err == nil {
		t.Fatal("Down reported success while the mount it could not release is still there")
	}
	if _, err := store.Load(testHandle); err != nil {
		t.Errorf("the record was removed although the stack is still up: %v", err)
	}
}

// Heal asks each Healer whether it is serving and repairs only what is not. A
// layer that implements no Healer is skipped rather than special-cased.
func TestHealRepairsOnlyUnhealthyLayers(t *testing.T) {
	var log []string
	fabric := &fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady, healthy: false}
	plain := &fakeLayer{name: "plain", log: &log, state: StateReady}
	fs := &fakeLayer{name: "filesystem", log: &log, state: StateReady, healthy: true}

	plan := Plan{healingLayer{fabric}, plain, healingLayer{fs}}
	r := newRunner(t)
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	log = nil

	if err := r.Heal(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Heal: %v", err)
	}

	// Matched as whole entries, because `filesystem:heal` is a prefix of
	// `filesystem:healthy` and a substring test passes for the wrong reason.
	joined := strings.Join(log, " ")
	if indexOf(log, "fabric:heal") < 0 {
		t.Errorf("the unhealthy layer was not healed:\n%s", joined)
	}
	if indexOf(log, "filesystem:heal") >= 0 {
		t.Errorf("a healthy layer was healed anyway:\n%s", joined)
	}
	if indexOf(log, "plain:heal") >= 0 || indexOf(log, "plain:healthy") >= 0 {
		t.Errorf("a layer implementing no Healer was asked to heal:\n%s", joined)
	}
}

// Grow runs bottom to top and skips layers that implement no Grower, which is
// what makes a plan with no Grower at all the correct answer for a volume that
// needs no node-side expansion.
func TestGrowSkipsLayersThatCannotGrow(t *testing.T) {
	var log []string
	bottom := &fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1"}
	middle := &fakeLayer{name: "plain", log: &log}
	top := &fakeLayer{name: "filesystem", log: &log}

	plan := Plan{growingLayer{bottom}, middle, growingLayer{top}}
	r := newRunner(t)
	if err := r.Grow(context.Background(), plan); err != nil {
		t.Fatalf("Grow: %v", err)
	}

	joined := strings.Join(log, " ")
	if !strings.Contains(joined, "fabric:grow") || !strings.Contains(joined, "filesystem:grow") {
		t.Fatalf("a Grower was skipped:\n%s", joined)
	}
	if strings.Contains(joined, "plain:grow") {
		t.Fatalf("a layer implementing no Grower was grown:\n%s", joined)
	}
	if indexOf(log, "fabric:grow") > indexOf(log, "filesystem:grow") {
		t.Errorf("Grow ran top-down; it has to go bottom-up:\n%s", joined)
	}
}

// Destroy is reachable only from a deletion path, and it runs top-down so a
// layer is removed before what it sits on.
func TestDestroyRunsTopDown(t *testing.T) {
	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		&fakeLayer{name: "lvm", log: &log, state: StateReady},
	}
	r := newRunner(t)
	if err := r.Destroy(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	joined := strings.Join(log, " ")
	if indexOf(log, "lvm:destroy") > indexOf(log, "fabric:destroy") {
		t.Errorf("Destroy ran bottom-up:\n%s", joined)
	}
}

func indexOf(log []string, want string) int {
	for i, s := range log {
		if s == want {
			return i
		}
	}
	return -1
}

// Regression: 2026-09-05-teardown-reran-bring-up — Down derived each layer's
// input by calling Ensure on the layers beneath it, so unstaging a volume
// reconnected its fabric and then immediately detached it. On a volume whose
// paths were already gone, which is exactly when an unstage arrives after total
// path loss, that reconnect blocks waiting for a device that is not coming back
// and the teardown fails instead of releasing.
//
// A teardown reads. It brings nothing up.
func TestDownDoesNotBringUpTheLayersBeneath(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)

	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		&fakeLayer{name: "filesystem", log: &log, state: StateReady},
	}
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	log = nil

	if err := r.Down(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Down: %v", err)
	}
	for _, entry := range log {
		if strings.HasSuffix(entry, ":ensure") {
			t.Fatalf("Down brought a layer up while tearing down:\n%s", strings.Join(log, " "))
		}
	}
}

// The same rule for the other two read-shaped walks: a heal repairs what is
// broken and a grow enlarges what is there, and neither may bring up a layer it
// is only passing through.
func TestHealAndGrowDoNotBringUpLayersTheyPassThrough(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*Runner, Plan) error
	}{
		{"heal", func(r *Runner, p Plan) error { return r.Heal(context.Background(), testHandle, p) }},
		{"grow", func(r *Runner, p Plan) error { return r.Grow(context.Background(), p) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			passthrough := &fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady}
			plan := Plan{passthrough, &fakeLayer{name: "plain", log: &log, state: StateReady}}

			if err := tc.run(newRunner(t), plan); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if indexOf(log, "fabric:ensure") >= 0 {
				t.Errorf("%s brought up a layer it was only passing through:\n%s",
					tc.name, strings.Join(log, " "))
			}
		})
	}
}

// A teardown observes each layer once.
//
// Re-deriving every layer's input from scratch on each step costs n(n+1)/2
// observations, and each one is real work: a device scan for fabric, a pvs for a
// physical volume. The consistency matters more than the cost. Every
// re-observation is a fresh look at a world that changes underneath it, so a
// stack walked that way can hand one layer an artifact that disagrees with what
// the layer above it was given.
func TestDownObservesEachLayerOnce(t *testing.T) {
	for _, n := range []int{2, 4, 6} {
		var log []string
		plan := make(Plan, 0, n)
		for i := range n {
			plan = append(plan, &fakeLayer{
				name:    string(rune('a' + i)),
				log:     &log,
				exposes: "dev" + string(rune('0'+i)),
				state:   StateReady,
			})
		}

		r := NewRunner(NewStore(t.TempDir()))
		if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
			t.Fatalf("Up: %v", err)
		}
		log = nil

		if err := r.Down(context.Background(), testHandle, plan); err != nil {
			t.Fatalf("Down: %v", err)
		}

		observations := 0
		for _, entry := range log {
			if strings.HasSuffix(entry, ":observe") {
				observations++
			}
		}
		if observations != n {
			t.Errorf("a %d-layer teardown made %d observations, want %d: the layers beneath are being re-observed per step",
				n, observations, n)
		}
	}
}

// A layer with nothing to record implements no Recorder, and its entry carries
// no parameters rather than an empty object. The physical-volume layer is the
// case: a pvcreate needs only the device below it.
func TestALayerWithNoParamsRecordsNone(t *testing.T) {
	store := NewStore(t.TempDir())
	var log []string
	plan := Plan{&fakeLayer{name: "lvmPV", log: &log, exposes: "dm-0"}}

	if _, err := NewRunner(store).Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	rec, err := store.Load(testHandle)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(rec.Plan[0].Params) != 0 {
		t.Errorf("params = %s, want none for a layer that declares none", rec.Plan[0].Params)
	}
}

// compositeLayer is a fan-in layer for the record test: it reports a sub-plan
// the runner has to write down in order.
type compositeLayer struct {
	*fakeLayer
	members Plan
}

func (c compositeLayer) Members() Plan { return c.members }

// A fan-in layer's sub-plan is recorded, in order and as a field of its own.
// The order cannot be recovered from a set, and a failover that reassembles the
// members differently assembles a different device.
func TestCompositeSubPlanIsRecordedInOrder(t *testing.T) {
	store := NewStore(t.TempDir())
	var log []string

	members := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1"},
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme1n1"},
	}
	plan := Plan{
		compositeLayer{fakeLayer: &fakeLayer{name: "members", log: &log, exposes: "nvme0n1"}, members: members},
		&fakeLayer{name: "filesystem", log: &log},
	}

	if _, err := NewRunner(store).Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}

	rec, err := store.Load(testHandle)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(rec.Plan) != 2 || rec.Plan[0].Layer != "members" {
		t.Fatalf("recorded plan is %+v", rec.Plan)
	}
	if len(rec.Plan[0].Members) != 2 {
		t.Fatalf("the composite recorded %d members, want 2: the sub-plan is what a teardown replays",
			len(rec.Plan[0].Members))
	}
	for _, m := range rec.Plan[0].Members {
		if m.Layer != "fabric" {
			t.Errorf("member recorded as %q", m.Layer)
		}
	}
	if len(rec.Plan[1].Members) != 0 {
		t.Errorf("a layer that is not a composite recorded members: %+v", rec.Plan[1].Members)
	}
}

// Observe walks a live stack without converging any of it, and reports what the
// topmost layer currently exposes. A raw block volume's publish needs the device
// under a stack it must not bring up, and deriving it with Up would attach a
// fabric a publish has no business attaching.
func TestObserveReadsTheStackWithoutBuildingIt(t *testing.T) {
	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, state: StateReady, exposes: "nvme0n1"},
		&fakeLayer{name: "filesystem", log: &log, state: StateReady},
	}

	r := newRunner(t)
	top, err := r.Observe(context.Background(), plan)
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}

	want := "fabric:observe filesystem:observe"
	if got := strings.Join(log, " "); got != want {
		t.Errorf("call order:\n got %s\nwant %s", got, want)
	}
	dev, ok := top.Device()
	if !ok || dev.Name != "nvme0n1" {
		t.Fatalf("Observe reported %+v, want the device the stack exposes", top.Devices)
	}
}

// A layer that cannot be read stops the walk and names itself, because a caller
// acting on a partial reading acts on a stack it cannot see.
func TestObserveReportsTheLayerItCouldNotRead(t *testing.T) {
	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, state: StateReady, exposes: "nvme0n1"},
		&fakeLayer{name: "filesystem", log: &log, observeErr: errors.New("blkid: no such device")},
	}

	if _, err := newRunner(t).Observe(context.Background(), plan); err == nil {
		t.Fatal("Observe reported a stack it could not read")
	} else if !strings.Contains(err.Error(), "filesystem") {
		t.Errorf("the error does not name the layer that failed: %v", err)
	}
}

// Regression: a layer that cannot be observed is healed rather than reported.
//
// This is the case the whole verb exists for. Total path loss removes the
// device, the mount above it answers EIO, and the filesystem layer's Observe
// reports that as an error rather than as a state — deliberately, because its
// Healthy answers "not healthy" for the same mount so that a heal runs. The
// runner asked Observe first and returned its error, so the heal never ran: the
// CSI node service reported "observe filesystem while healing: the mount is
// dead" on every retry, the volume was never republished, and the workload
// stayed down.
func TestHealRepairsALayerItCannotObserve(t *testing.T) {
	r := NewRunner(NewStore(t.TempDir()))

	var log []string
	filesystem := healingLayer{&fakeLayer{
		name: "filesystem", log: &log, state: StateReady, healthy: false,
		observeErr: errors.New("the mount is dead, because the device behind it is gone"),
	}}
	plan := Plan{
		healingLayer{&fakeLayer{
			name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady, healthy: true,
		}},
		filesystem,
	}

	if err := r.Heal(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Heal refused a layer it could not observe: %v", err)
	}
	if joined := strings.Join(log, " "); !strings.Contains(joined, "filesystem:heal") {
		t.Errorf("the unobservable layer was never healed:\n%s", joined)
	}
}

// A layer that cannot be observed and cannot heal itself is still an error,
// because nothing in the plan can repair it and continuing would build the
// layers above it on a reading nobody has.
func TestHealReportsAnUnobservableLayerThatCannotHeal(t *testing.T) {
	r := NewRunner(NewStore(t.TempDir()))

	var log []string
	plan := Plan{&fakeLayer{
		name: "fabric", log: &log, state: StateReady,
		observeErr: errors.New("sysfs is unreadable"),
	}}

	if err := r.Heal(context.Background(), testHandle, plan); err == nil {
		t.Fatal("Heal reported success for a layer it could neither read nor repair")
	}
}

// Regression: a layer whose Observe reports StateAbsent has nothing to destroy
// either, and Destroy surveyed for that and then threw the answer away.
//
// NodeUnstageVolume releases the stack and then, for a volume being deleted,
// destroys it — and the release is what detaches the fabric. So every layer
// standing on that fabric reports absent by the time Destroy walks them, and
// destroying them anyway means removing an object whose metadata lives on a
// device that is no longer there. On an LVM stack that surfaced as `lvremove:
// Volume group "vol-..." not found`, which failed the RPC on a volume that had
// in fact been torn down correctly.
//
// Down has always skipped absent layers. This is the same rule, in the verb that
// surveyed for it and discarded the result.
func TestDestroySkipsAbsentLayers(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)

	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		&fakeLayer{name: "lvmVolumeGroup", log: &log, state: StateAbsent},
		&fakeLayer{name: "lvmLogicalVolume", log: &log, state: StateAbsent},
	}
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	log = nil

	if err := r.Destroy(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	joined := strings.Join(log, " ")
	for _, absent := range []string{"lvmVolumeGroup:destroy", "lvmLogicalVolume:destroy"} {
		if strings.Contains(joined, absent) {
			t.Errorf("an absent layer was destroyed (%s):\n%s", absent, joined)
		}
	}
	if !strings.Contains(joined, "fabric:destroy") {
		t.Errorf("the layer that was present was not destroyed:\n%s", joined)
	}
}

// A layer that is already down is one a release has nothing to do to, and
// StateAbsent is not the only way to be already down.
//
// StateInactive is the state Release itself leaves behind: the object is
// complete and not mapped on this host. So a teardown resuming over a stack
// something already took part of down meets it, and releasing again is at best
// redundant work against an object that is in the asked-for state.
func TestDownSkipsLayersThatAreAlreadyDown(t *testing.T) {
	store := NewStore(t.TempDir())
	r := NewRunner(store)

	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		&fakeLayer{name: "lvmVolumeGroup", log: &log, exposes: "dm-0", state: StateInactive},
		&fakeLayer{name: "filesystem", log: &log, state: StateAbsent},
	}
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	log = nil

	if err := r.Down(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Down: %v", err)
	}

	joined := strings.Join(log, " ")
	for _, down := range []string{"lvmVolumeGroup:release", "filesystem:release"} {
		if strings.Contains(joined, down) {
			t.Errorf("a layer that was already down was released (%s):\n%s", down, joined)
		}
	}
	if !strings.Contains(joined, "fabric:release") {
		t.Errorf("the layer that was still up was not released:\n%s", joined)
	}
}

// Skipping is said out loud. A teardown that released three layers and a
// teardown that skipped them both report success, and only the log separates a
// stack that was already down from one this never reached.
func TestDownSaysWhichLayersItSkipped(t *testing.T) {
	var said strings.Builder
	Logger = slog.New(slog.NewTextHandler(&said, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() { Logger = nil })

	var log []string
	plan := Plan{
		&fakeLayer{name: "fabric", log: &log, exposes: "nvme0n1", state: StateReady},
		&fakeLayer{name: "lvmVolumeGroup", log: &log, state: StateAbsent},
	}
	r := NewRunner(NewStore(t.TempDir()))
	if _, err := r.Up(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if err := r.Down(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Down: %v", err)
	}

	out := said.String()
	if !strings.Contains(out, "lvmVolumeGroup") {
		t.Errorf("the skipped layer is not named in the log:\n%s", out)
	}
	if !strings.Contains(out, "Absent") {
		t.Errorf("the log does not say why it was skipped:\n%s", out)
	}
}

// interruptedLayer is an unhealthy layer whose device lost every path while it
// was held, which is what dmLinear reports after total path loss.
type interruptedLayer struct {
	healingLayer
}

func (i interruptedLayer) Observe(ctx context.Context, below Artifact) (State, Artifact, error) {
	state, own, err := i.healingLayer.Observe(ctx, below)
	own.Interrupted = !i.healthy
	return state, own, err
}

// yieldingLayer adds the optional Yielder interface. A yield that worked leaves
// the layer unmounted, so the heal walk finds it unhealthy and brings it back.
type yieldingLayer struct {
	healingLayer
	yieldErr error
}

func (y yieldingLayer) Yield(context.Context, Artifact, Artifact) error {
	y.note("yield")
	if y.yieldErr != nil {
		return y.yieldErr
	}
	y.healthy = false
	return nil
}

func interruptedPlan(log *[]string, interrupted bool, yieldErr error) (Plan, *fakeLayer) {
	fabric := &fakeLayer{name: "fabric", log: log, exposes: "nvme1n1", state: StateReady}
	dm := &fakeLayer{name: "dmLinear", log: log, exposes: "dm-1", state: StateReady}
	fs := &fakeLayer{name: "filesystem", log: log, state: StateReady, healthy: true}
	var mid Layer = healingLayer{dm}
	if interrupted {
		mid = interruptedLayer{healingLayer{dm}}
	}
	return Plan{fabric, mid, yieldingLayer{healingLayer{fs}, yieldErr}}, fs
}

// Regression: 2026-11-19-ext4-stays-aborted-behind-dmlinear (e2e run
// 44487645991). The indirection kept the device across total path loss, so the
// ext4 mounted on it kept the journal it aborted during the outage and every
// write after the heal failed read-only. A layer above an Interrupted one lets
// go before the heal and is brought back by it, the way it was remade on the
// new device before the indirection existed.
func TestHealOfAnInterruptedLayerYieldsTheLayersAboveFirst(t *testing.T) {
	var log []string
	plan, _ := interruptedPlan(&log, true, nil)
	if err := newRunner(t).Heal(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Heal: %v", err)
	}
	yield, heal, remount := indexOf(log, "filesystem:yield"), indexOf(log, "dmLinear:heal"), indexOf(log, "filesystem:heal")
	if yield < 0 || heal < 0 || remount < 0 || yield > heal || heal > remount {
		t.Errorf("want filesystem:yield, then dmLinear:heal, then filesystem:heal:\n%s", strings.Join(log, " "))
	}
}

// A re-point without loss, which is the live subsystem flip, keeps the mount:
// keeping it is what the indirection is for.
func TestHealOfALayerThatWasNotInterruptedYieldsNothing(t *testing.T) {
	var log []string
	plan, _ := interruptedPlan(&log, false, nil)
	plan[1].(healingLayer).healthy = false
	if err := newRunner(t).Heal(context.Background(), testHandle, plan); err != nil {
		t.Fatalf("Heal: %v", err)
	}
	if indexOf(log, "filesystem:yield") >= 0 || indexOf(log, "filesystem:heal") >= 0 {
		t.Errorf("a re-point without loss remounted the filesystem:\n%s", strings.Join(log, " "))
	}
	if indexOf(log, "dmLinear:heal") < 0 {
		t.Errorf("the stale layer was not healed:\n%s", strings.Join(log, " "))
	}
}

// A layer that cannot let go yet stops the heal before the layer under it is
// touched, and says why, so the retry finds the interruption still in place.
func TestHealWaitsWhileALayerAboveIsHeldElsewhere(t *testing.T) {
	var log []string
	plan, _ := interruptedPlan(&log, true, fmt.Errorf("mounted at /pods/a: %w", ErrHeldElsewhere))
	err := newRunner(t).Heal(context.Background(), testHandle, plan)
	if !errors.Is(err, ErrHeldElsewhere) {
		t.Fatalf("Heal = %v, want ErrHeldElsewhere", err)
	}
	if indexOf(log, "dmLinear:heal") >= 0 {
		t.Errorf("the interrupted layer was healed under a filesystem still held elsewhere:\n%s", strings.Join(log, " "))
	}
}
