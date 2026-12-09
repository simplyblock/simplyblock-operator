// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The state volume of a storage cluster's metadata server: created once, in
// the pool of the first export, recorded before any promotion, and deleted with
// the StatefulSet (design-pnfs-mds-standby.md §5.4, O-04 to O-06).

package mdsstate

import (
	"context"
	"errors"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/lvol"
	mdsstatetest "github.com/simplyblock/simplyblock-operator/internal/mdsstate/test"
)

func testSTS(annotations map[string]string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: "mds", Namespace: "simplyblock", UID: testUID, Annotations: annotations,
	}}
}

func kubeFor(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

func reload(t *testing.T, c client.Client, sts *appsv1.StatefulSet) *appsv1.StatefulSet {
	t.Helper()
	var got appsv1.StatefulSet
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(sts), &got); err != nil {
		t.Fatalf("reading the StatefulSet: %v", err)
	}
	return &got
}

// O-04: the volume is created once, 1 GiB, in the export's pool, and recorded.
func TestEnsureStateVolumeCreatesAndRecordsItOnce(t *testing.T) {
	api := mdsstatetest.New()
	sts := testSTS(nil)
	c := kubeFor(t, sts)
	sv := &StateVolume{Client: c, API: api}

	h, err := sv.Ensure(context.Background(), sts, testCluster, testPool)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	got := reload(t, c, sts)
	if got.Annotations[kube.AnnoMDSStateVolume] != string(h) || h == "" {
		t.Errorf("recorded %q, want the created handle %q", got.Annotations[kube.AnnoMDSStateVolume], h)
	}
	if !slices.Contains(got.Finalizers, kube.FinalizerMDSStateVolume) {
		t.Errorf("finalizers = %v, want %s", got.Finalizers, kube.FinalizerMDSStateVolume)
	}
	v := api.Volumes[h]
	if v == nil || v.Vol.SizeBytes != StateVolumeSize || v.Vol.Pool != testPool {
		t.Fatalf("volume = %+v, want %d bytes in pool %s", v, StateVolumeSize, testPool)
	}
	if StateVolumeSize != 1<<30 {
		t.Errorf("state volume size = %d, want 1 GiB", StateVolumeSize)
	}

	// A second pass, on the object as read back, creates nothing.
	if h2, err := sv.Ensure(context.Background(), got, testCluster, testPool); err != nil || h2 != h {
		t.Errorf("second Ensure = %q, %v, want %q", h2, err, h)
	}
	if api.Creates != 1 {
		t.Errorf("%d create calls, want 1", api.Creates)
	}
}

// A recorded handle wins: the recorded volume is returned even when the pool
// of the first export has changed, and nothing is created.
func TestEnsureStateVolumeKeepsTheRecordedHandle(t *testing.T) {
	api := mdsstatetest.New()
	recorded := api.Add("whatever")
	sts := testSTS(map[string]string{kube.AnnoMDSStateVolume: string(recorded)})
	sv := &StateVolume{Client: kubeFor(t, sts), API: api}

	h, err := sv.Ensure(context.Background(), sts, testCluster, "99999999-2222-4333-8444-555555555555")
	if err != nil || h != recorded || api.Creates != 0 {
		t.Errorf("Ensure = %q, %v with %d creates, want the recorded %q", h, err, api.Creates, recorded)
	}
}

// The create succeeds and the record write is lost, as in a crash between the
// two. The next pass finds the volume by its deterministic name and records it,
// instead of creating a second one.
func TestEnsureStateVolumeAdoptsAVolumeCreatedBeforeACrash(t *testing.T) {
	api := mdsstatetest.New()
	sts := testSTS(nil)
	c := kubeFor(t, sts)
	sv := &StateVolume{Client: c, API: api}

	crash := errors.New("operator died")
	api.AfterCreate = func() { api.CreateErr = nil }
	failing := &StateVolume{Client: &failingPatch{Client: c, err: crash}, API: api}
	if _, err := failing.Ensure(context.Background(), sts, testCluster, testPool); err == nil {
		t.Fatal("the lost record write was not reported")
	}
	if api.Creates != 1 || reload(t, c, sts).Annotations[kube.AnnoMDSStateVolume] != "" {
		t.Fatalf("setup: %d creates, record %q", api.Creates, reload(t, c, sts).Annotations[kube.AnnoMDSStateVolume])
	}

	h, err := sv.Ensure(context.Background(), reload(t, c, sts), testCluster, testPool)
	if err != nil {
		t.Fatalf("Ensure after the crash: %v", err)
	}
	if api.Creates != 1 {
		t.Errorf("%d create calls, want the one volume adopted", api.Creates)
	}
	if got := reload(t, c, sts).Annotations[kube.AnnoMDSStateVolume]; got != string(h) || h == "" {
		t.Errorf("recorded %q, want %q", got, h)
	}
}

// failingPatch loses every annotation write, as a crash before the record does.
type failingPatch struct {
	client.Client
	err error
}

func (f *failingPatch) Patch(ctx context.Context, obj client.Object, p client.Patch, o ...client.PatchOption) error {
	if obj.GetAnnotations()[kube.AnnoMDSStateVolume] != "" {
		return f.err
	}
	return f.Client.Patch(ctx, obj, p, o...)
}

// O-05: the control plane fails, nothing is recorded, and the error says the
// state volume is unavailable so the caller can emit MDSStateUnavailable.
func TestEnsureStateVolumeFailureRecordsNothing(t *testing.T) {
	api := mdsstatetest.New()
	api.CreateErr = errors.New("500 internal error")
	sts := testSTS(nil)
	c := kubeFor(t, sts)
	sv := &StateVolume{Client: c, API: api}

	h, err := sv.Ensure(context.Background(), sts, testCluster, testPool)
	if err == nil || h != "" {
		t.Fatalf("Ensure = %q, %v, want a failure", h, err)
	}
	if !errors.Is(err, ErrStateUnavailable) {
		t.Errorf("error %v is not ErrStateUnavailable", err)
	}
	if got := reload(t, c, sts).Annotations[kube.AnnoMDSStateVolume]; got != "" {
		t.Errorf("recorded %q after a failed create", got)
	}
}

// A pool named by a handle written before the v2 API is a name, resolved to its
// ID before the create.
func TestEnsureStateVolumeResolvesAPoolName(t *testing.T) {
	api := mdsstatetest.New()
	api.Pools["fast"] = testPool
	sts := testSTS(nil)
	sv := &StateVolume{Client: kubeFor(t, sts), API: api}
	h, err := sv.Ensure(context.Background(), sts, testCluster, "fast")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got, _ := lvol.ParseHandle(h); got.PoolRef != testPool {
		t.Errorf("handle %q, want pool %s", h, testPool)
	}
}

// O-06: the finalizer deletes the volume and is removed. A 404 counts as done.
func TestFinalizeDeletesTheVolumeAndReleasesTheStatefulSet(t *testing.T) {
	api := mdsstatetest.New()
	h := api.Add("state")
	now := metav1.Now()
	sts := testSTS(map[string]string{kube.AnnoMDSStateVolume: string(h)})
	sts.Finalizers = []string{kube.FinalizerMDSStateVolume}
	sts.DeletionTimestamp = &now
	c := kubeFor(t, sts)
	sv := &StateVolume{Client: c, API: api}

	if err := sv.Finalize(context.Background(), sts); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if _, ok := api.Volumes[h]; ok || api.Deletes != 1 {
		t.Errorf("volume still exists or %d deletes", api.Deletes)
	}
	var gone appsv1.StatefulSet
	err := c.Get(context.Background(), client.ObjectKeyFromObject(sts), &gone)
	if err == nil && slices.Contains(gone.Finalizers, kube.FinalizerMDSStateVolume) {
		t.Errorf("finalizers = %v, want it removed", gone.Finalizers)
	}
}

func TestFinalizeCountsAMissingVolumeAsDone(t *testing.T) {
	api := mdsstatetest.New() // the volume was never there: the delete answers as for a 404
	now := metav1.Now()
	sts := testSTS(map[string]string{kube.AnnoMDSStateVolume: testCluster + ":" + testPool + ":00000000-0000-4000-8000-000000000099"})
	sts.Finalizers = []string{kube.FinalizerMDSStateVolume}
	sts.DeletionTimestamp = &now
	c := kubeFor(t, sts)
	if err := (&StateVolume{Client: c, API: api}).Finalize(context.Background(), sts); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}

// A failed delete keeps the finalizer, so the volume is not orphaned.
func TestFinalizeKeepsTheFinalizerWhenTheDeleteFails(t *testing.T) {
	api := mdsstatetest.New()
	h := api.Add("state")
	api.DeleteErr = errors.New("500")
	now := metav1.Now()
	sts := testSTS(map[string]string{kube.AnnoMDSStateVolume: string(h)})
	sts.Finalizers = []string{kube.FinalizerMDSStateVolume}
	sts.DeletionTimestamp = &now
	c := kubeFor(t, sts)
	if err := (&StateVolume{Client: c, API: api}).Finalize(context.Background(), sts); err == nil {
		t.Fatal("a failed delete was reported as done")
	}
	if !slices.Contains(reload(t, c, sts).Finalizers, kube.FinalizerMDSStateVolume) {
		t.Error("the finalizer was removed while the volume still exists")
	}
}

// Regression: a release upgrade deleted the StatefulSet the operator had
// recorded a state volume on, and the finalizer deleted the volume. The
// control plane deletes a volume in the background and lists it until it is
// gone, so the StatefulSet created next found the dying volume by its name and
// recorded it. No metadata server could be promoted on it afterward.
func TestEnsureStateVolumeDoesNotAdoptAVolumeInDeletion(t *testing.T) {
	api := mdsstatetest.New()
	dying := api.Add(StateVolumeName("mds"))
	api.Volumes[dying].Vol.Status = lvol.StatusInDeletion
	sts := testSTS(nil)
	c := kubeFor(t, sts)

	h, err := (&StateVolume{Client: c, API: api}).Ensure(context.Background(), sts, testCluster, testPool)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if h == dying || api.Creates != 1 {
		t.Errorf("Ensure = %q with %d creates, want a new volume beside the dying %q", h, api.Creates, dying)
	}
	if got := reload(t, c, sts).Annotations[kube.AnnoMDSStateVolume]; got != string(h) {
		t.Errorf("recorded %q, want the new %q", got, h)
	}
}

// A recorded volume the control plane no longer has, or is deleting, is
// replaced: nothing else would ever move the record off it, and every
// promotion fails on a volume that cannot be connected.
func TestEnsureStateVolumeReplacesARecordedVolumeThatIsGone(t *testing.T) {
	for name, prepare := range map[string]func(api *mdsstatetest.API) lvol.VolumeHandle{
		"absent": func(api *mdsstatetest.API) lvol.VolumeHandle {
			h := api.Add(StateVolumeName("mds"))
			delete(api.Volumes, h)
			return h
		},
		"in deletion": func(api *mdsstatetest.API) lvol.VolumeHandle {
			h := api.Add(StateVolumeName("mds"))
			api.Volumes[h].Vol.Status = lvol.StatusInDeletion
			return h
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := mdsstatetest.New()
			gone := prepare(api)
			sts := testSTS(map[string]string{kube.AnnoMDSStateVolume: string(gone)})
			c := kubeFor(t, sts)

			h, err := (&StateVolume{Client: c, API: api}).Ensure(context.Background(), sts, testCluster, testPool)
			if err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			if h == gone || h == "" || api.Creates != 1 {
				t.Errorf("Ensure = %q with %d creates, want a new volume in place of %q", h, api.Creates, gone)
			}
			if got := reload(t, c, sts).Annotations[kube.AnnoMDSStateVolume]; got != string(h) {
				t.Errorf("recorded %q, want the new %q", got, h)
			}
		})
	}
}

// A control plane that does not answer says nothing about the volume, and it
// does not answer for minutes while it is upgraded. The record stays.
func TestEnsureStateVolumeKeepsTheRecordWhileTheControlPlaneIsDown(t *testing.T) {
	api := mdsstatetest.New()
	recorded := api.Add(StateVolumeName("mds"))
	api.VolumeErr = errors.New("connection refused")
	sts := testSTS(map[string]string{kube.AnnoMDSStateVolume: string(recorded)})

	h, err := (&StateVolume{Client: kubeFor(t, sts), API: api}).Ensure(context.Background(), sts, testCluster, testPool)
	if err != nil || h != recorded || api.Creates != 0 {
		t.Errorf("Ensure = %q, %v with %d creates, want the recorded %q kept", h, err, api.Creates, recorded)
	}
}
