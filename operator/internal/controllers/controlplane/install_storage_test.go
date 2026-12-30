// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The two install steps at the head of the machine, ApplyingStorage and
// AwaitingStorage, on the fake client. Scenarios U-84 to U-94 of
// test-plan-controlplane-storage.md.

package controlplane

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/go-logr/logr/funcr"
	"github.com/simplyblock/atlas/statemachine"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
)

// traffic counts what a step read and wrote, by kind.
type traffic struct {
	mu     sync.Mutex
	reads  map[string]int
	writes map[string]int
}

func (tr *traffic) add(m map[string]int, kind string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	m[kind]++
}

func (tr *traffic) wrote(kind string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	n := 0
	for k, v := range tr.writes {
		if strings.Contains(k, kind) {
			n += v
		}
	}
	return n
}

func (tr *traffic) read(kind string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	n := 0
	for k, v := range tr.reads {
		if strings.Contains(k, kind) {
			n += v
		}
	}
	return n
}

// storageReconciler is a reconciler on a fake client that records its
// traffic, with the operator's image and account set.
func storageReconciler(t *testing.T, objs ...client.Object) (*ControlPlaneReconciler, *traffic) {
	t.Helper()
	t.Setenv(ownimage.Env, testOperatorImage)
	tr := &traffic{reads: map[string]int{}, writes: map[string]int{}}
	base := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&simplyblockv1alpha2.ControlPlane{}, &appsv1.DaemonSet{}).
		Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			tr.add(tr.reads, fmt.Sprintf("%T", obj))
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			tr.add(tr.reads, fmt.Sprintf("%T", list))
			return c.List(ctx, list, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			tr.add(tr.writes, fmt.Sprintf("%T", obj))
			return c.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			tr.add(tr.writes, fmt.Sprintf("%T", obj))
			return c.Patch(ctx, obj, p, opts...)
		},
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			switch u := obj.(type) {
			case interface{ GetKind() string }:
				tr.add(tr.writes, u.GetKind())
			case interface{ GetKind() *string }:
				tr.add(tr.writes, ptr.Deref(u.GetKind(), "unknown"))
			default:
				t.Fatalf("an apply of %T, whose kind the test cannot read", obj)
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	return &ControlPlaneReconciler{
		Client: c, Scheme: testScheme(t), Recorder: &recordingRecorder{},
	}, tr
}

func atStep(cp *simplyblockv1alpha2.ControlPlane, step installStep) *simplyblockv1alpha2.ControlPlane {
	cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseInstalling
	cp.Status.Step = statemachine.KubeSnapshot{State: string(step)}
	return cp
}

func localClassControlPlane() *simplyblockv1alpha2.ControlPlane {
	cp := localControlPlane()
	cp.Status.StorageClassName = LocalStorageClassName
	return cp
}

// pluginDaemonSet is the plugin's DaemonSet with the given counts.
func pluginDaemonSet(desired, ready int32) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: localStorageName, Namespace: testNamespace},
		Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: desired, NumberReady: ready},
	}
}

// capacityOn is the capacity a node publishes for the class.
func capacityOn(node, quantity string) *storagev1.CSIStorageCapacity {
	return &storagev1.CSIStorageCapacity{
		ObjectMeta:       metav1.ObjectMeta{Name: "csisc-" + node, Namespace: testNamespace},
		StorageClassName: LocalStorageClassName,
		NodeTopology: &metav1.LabelSelector{MatchLabels: map[string]string{
			"topology.controlplane-storage.csi.simplyblock.io/node": node,
		}},
		Capacity: ptr.To(resource.MustParse(quantity)),
	}
}

func awaitStorage(t *testing.T, r *ControlPlaneReconciler, cp *simplyblockv1alpha2.ControlPlane) (bool, string) {
	t.Helper()
	done, held, err := r.performInstallStep(context.Background(), cp, stepAwaitingStorage)
	if err != nil {
		t.Fatal(err)
	}
	return done, held
}

func TestTheInstallBeginsWithStorage(t *testing.T) { // U-84
	graph := installGraph()
	if graph.Initial != stepApplyingStorage {
		t.Fatalf("the install starts at %s", graph.Initial)
	}
	for from, to := range map[installStep]installStep{
		stepApplyingStorage: stepAwaitingStorage,
		stepAwaitingStorage: stepApplyingFoundationDB,
	} {
		if s := graph.States[from]; len(s.To) != 1 || s.To[0] != to {
			t.Errorf("%s declares %v, want [%s]", from, s.To, to)
		}
	}
}

func TestAPlatformClassIsRecordedAndNothingOfTheDriverWritten(t *testing.T) { // U-85
	cp := atStep(localControlPlane(), stepApplyingStorage)
	r, tr := storageReconciler(t, cp, gkeNode, class(gkeClass, "pd.csi.storage.gke.io", true, 1))
	done, _, err := r.performInstallStep(context.Background(), cp, stepApplyingStorage)
	if err != nil || !done {
		t.Fatalf("done = %v, err = %v", done, err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.StorageClassName != gkeClass {
		t.Fatalf("recorded class = %q", after.Status.StorageClassName)
	}
	for _, kind := range []string{"DaemonSet", "Namespace", "CSIDriver", "StorageClass", "ValidatingAdmissionPolicy", "Role"} {
		if n := tr.wrote(kind); n != 0 {
			t.Errorf("%d writes of %s", n, kind)
		}
	}
}

func TestTheLocalClassIsRecordedAndItsDriverApplied(t *testing.T) {
	cp := atStep(localControlPlane(), stepApplyingStorage)
	r, _ := storageReconciler(t, cp, vanillaNode)
	ctx := context.Background()
	if done, _, err := r.performInstallStep(ctx, cp, stepApplyingStorage); err != nil || !done {
		t.Fatalf("done = %v, err = %v", done, err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := r.Get(ctx, client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.StorageClassName != LocalStorageClassName {
		t.Fatalf("recorded class = %q", after.Status.StorageClassName)
	}
	var ds appsv1.DaemonSet
	if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: localStorageName}, &ds); err != nil {
		t.Fatalf("the plugin's DaemonSet in the control plane's namespace: %v", err)
	}
	// No owner reference, so deleting the ControlPlane does not collect the
	// plugin while its volumes are still mounted (U-132).
	if len(ds.OwnerReferences) != 0 || ds.Labels[managedByLabel] != managedByValue {
		t.Fatalf("DaemonSet owners %v, labels %v: want no owner and the managed-by label",
			ds.OwnerReferences, ds.Labels)
	}
	var sc storagev1.StorageClass
	if err := r.Get(ctx, client.ObjectKey{Name: LocalStorageClassName}, &sc); err != nil {
		t.Fatalf("the class: %v", err)
	}
}

func TestAPlatformClassIsNotWaitedOn(t *testing.T) { // U-86
	cp := localControlPlane()
	cp.Status.StorageClassName = gkeClass
	r, tr := storageReconciler(t, cp)
	if done, held := awaitStorage(t, r, cp); !done {
		t.Fatalf("held: %s", held)
	}
	if n := tr.read("DaemonSet"); n != 0 {
		t.Fatalf("%d DaemonSet reads", n)
	}
}

func TestAwaitingStorageCountsReadyPlugins(t *testing.T) {
	for _, tc := range []struct {
		id, name       string
		desired, ready int32
		capacities     []client.Object
		done           bool
		message        string
	}{
		{"U-87", "too few ready", 5, 3, nil, false, "ready on 3 of 4"},
		{"U-88", "exactly the needed count", 5, 4, []client.Object{
			capacityOn("a", "20G"), capacityOn("b", "20G"), capacityOn("c", "20G"), capacityOn("d", "20G")}, true, ""},
		{"U-89", "one eligible node", 1, 1, []client.Object{capacityOn("a", "20G")}, true, ""},
		{"U-90", "no node in the placement", 0, 0, nil, false, "no node"},
		{"U-91", "too few with room", 4, 4, []client.Object{
			capacityOn("a", "10G"), capacityOn("b", "20G"), capacityOn("c", "9G"), capacityOn("d", "1G")},
			false, "2 of 4 nodes"},
		{"U-91", "exactly 10G counts", 2, 2, []client.Object{capacityOn("a", "10G"), capacityOn("b", "10G")}, true, ""},
	} {
		t.Run(tc.id+" "+tc.name, func(t *testing.T) {
			cp := localClassControlPlane()
			r, _ := storageReconciler(t, append([]client.Object{cp, pluginDaemonSet(tc.desired, tc.ready)}, tc.capacities...)...)
			done, held := awaitStorage(t, r, cp)
			if done != tc.done || !strings.Contains(held, tc.message) {
				t.Fatalf("done = %v, held = %q, want %v and a message containing %q", done, held, tc.done, tc.message)
			}
		})
	}
}

func TestAnInterruptedInstallChoosesItsClassFirst(t *testing.T) { // U-92
	cp := atStep(localControlPlane(), stepApplyingFoundationDB)
	r, _ := storageReconciler(t, cp, vanillaNode)
	if _, err := r.install(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.Step.State != string(stepApplyingStorage) {
		t.Fatalf("step = %s, want %s", after.Status.Step.State, stepApplyingStorage)
	}
}

func TestAnInstallWithADatabaseKeepsItsStep(t *testing.T) { // U-93
	database := &unstructured.Unstructured{}
	database.SetGroupVersionKind(fdbClusterGVK)
	database.SetNamespace(testNamespace)
	database.SetName(ComponentFDBCluster)
	cp := atStep(localControlPlane(), stepApplyingFoundationDB)
	r, _ := storageReconciler(t, cp, vanillaNode, database)
	if _, err := r.install(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.Step.State == string(stepApplyingStorage) {
		t.Fatal("an install whose database exists was moved back to ApplyingStorage")
	}
	if after.Status.StorageClassName != "" {
		t.Fatalf("a class was recorded for an existing database: %q", after.Status.StorageClassName)
	}
}

func TestTheStorageStepsCarryTheirBudgets(t *testing.T) { // U-94
	if got := installStepBudgets[stepApplyingStorage]; got.Minutes() != 10 {
		t.Errorf("ApplyingStorage budget = %s", got)
	}
	if got := installStepBudgets[stepAwaitingStorage]; got.Minutes() != 15 {
		t.Errorf("AwaitingStorage budget = %s", got)
	}
}

// The steady state keeps the driver's objects in place while its class is in
// use, and leaves them alone otherwise.
func TestSteadyStateReappliesTheDriverOnlyForItsClass(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		class string
		want  bool
	}{
		{"local class", LocalStorageClassName, true},
		{"platform class", gkeClass, false},
		{"no class", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := localControlPlane()
			cp.Status.StorageClassName = tc.class
			r, tr := storageReconciler(t, cp, vanillaNode)
			if err := r.applyEverything(ctx, cp); err != nil {
				t.Fatal(err)
			}
			if got := tr.wrote("DaemonSet") > 0 && tr.wrote("CSIDriver") > 0; got != tc.want {
				t.Fatalf("driver applied = %v, want %v", got, tc.want)
			}
			if !tc.want && tr.read("PersistentVolumeList") != 0 {
				t.Fatal("the driver's volumes were read for another class")
			}
		})
	}
}

// A volume's node keeps the plugin even when the placement no longer names it.
func TestTheDriversVolumesPlaceThePlugin(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "cp"}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
				Driver: LocalStorageDriverName, VolumeHandle: "pvc-1",
			}},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key: localStorageTopologyKey, Operator: corev1.NodeSelectorOpIn, Values: []string{"old-worker"},
				}}}},
			}},
		},
	}
	r, _ := storageReconciler(t, cp, pv)
	ctx := context.Background()
	if err := r.applyLocalStorage(ctx, cp); err != nil {
		t.Fatal(err)
	}
	var ds appsv1.DaemonSet
	if err := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: localStorageName}, &ds); err != nil {
		t.Fatal(err)
	}
	terms := requiredTerms(&ds)
	if len(terms) != 2 || len(terms[1].MatchFields) != 1 || terms[1].MatchFields[0].Values[0] != "old-worker" {
		t.Fatalf("terms = %+v, want the placement and old-worker", terms)
	}
}

// A holder the placement already selects gets no term of its own. Each term is
// part of the pod template, so one for every FoundationDB volume would restart
// the plugin on every node as each volume is provisioned (U-229).
func TestAHolderThePlacementSelectsAddsNoTerm(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "cp"}
	held := func(name, node string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
					Driver: LocalStorageDriverName, VolumeHandle: name,
				}},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key: localStorageTopologyKey, Operator: corev1.NodeSelectorOpIn, Values: []string{node},
					}}}},
				}},
			},
		}
	}
	placed := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Labels: map[string]string{"role": "cp"}}}
	moved := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old-worker", Labels: map[string]string{"role": "storage"}}}
	r, _ := storageReconciler(t, cp, placed, moved, held("pvc-1", "cp-1"), held("pvc-2", "old-worker"))
	ctx := context.Background()
	if err := r.applyLocalStorage(ctx, cp); err != nil {
		t.Fatal(err)
	}
	var ds appsv1.DaemonSet
	if err := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: localStorageName}, &ds); err != nil {
		t.Fatal(err)
	}
	terms := requiredTerms(&ds)
	if len(terms) != 2 || len(terms[1].MatchFields) != 1 || terms[1].MatchFields[0].Values[0] != "old-worker" {
		t.Fatalf("terms = %+v, want the placement and only old-worker, which it no longer selects", terms)
	}
}

// A selector may ask for a label with an empty value, and a node without the
// label reads as empty too. The term rendered from the selector needs the
// label to be there, so a holder without it is not selected and keeps a term
// of its own (U-230).
func TestAHolderWithoutAnEmptyValuedLabelKeepsItsTerm(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"example.com/control-plane": ""}
	unlabeled := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old-worker"}}
	r, _ := storageReconciler(t, cp, unlabeled)
	if got := r.holdersOutsidePlacement(context.Background(), cp, []string{"old-worker"}); len(got) != 1 {
		t.Fatalf("outside = %v, want old-worker, which does not carry the label", got)
	}
	labeled := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "cp-1", Labels: map[string]string{"example.com/control-plane": ""},
	}}
	r, _ = storageReconciler(t, cp, labeled)
	if got := r.holdersOutsidePlacement(context.Background(), cp, []string{"cp-1"}); len(got) != 0 {
		t.Fatalf("outside = %v, want none: the node carries the label", got)
	}
}

// A holder whose Node cannot be read keeps its term, and the pass says why at
// verbosity 1: kept silently, a term nobody expected had no explanation
// (U-231).
func TestAHolderWhoseNodeCannotBeReadKeepsItsTermAndSaysWhy(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "cp"}
	r, _ := storageReconciler(t, cp)
	var lines []string
	ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) {
		lines = append(lines, args)
	}, funcr.Options{Verbosity: 1}))
	if got := r.holdersOutsidePlacement(ctx, cp, []string{"gone-worker"}); len(got) != 1 {
		t.Fatalf("outside = %v, want gone-worker, whose Node cannot be read", got)
	}
	if !slices.ContainsFunc(lines, func(line string) bool {
		return strings.Contains(line, "gone-worker") && strings.Contains(line, "not found")
	}) {
		t.Fatalf("log = %q, want a line naming gone-worker and the error", lines)
	}
}

// With either placement unconstrained the plugin runs everywhere and no
// affinity is rendered, so no holder's Node is read to decide a term that is
// never written (U-232).
func TestAnUnconstrainedPlacementReadsNoHolderNodes(t *testing.T) {
	cp := localClassControlPlane()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old-worker"}}
	r, tr := storageReconciler(t, cp, node)
	got := r.holdersOutsidePlacement(context.Background(), cp, []string{"old-worker"})
	if len(got) != 1 || tr.read("Node") != 0 {
		t.Fatalf("outside = %v with %d Node reads, want old-worker and no read", got, tr.read("Node"))
	}
}

// An install waiting for the plugin re-applies it on every pass, so a plugin
// an earlier operator built wrong is repaired by the next one instead of
// holding the install past its deadline (U-130).
func TestAwaitingStorageRepairsAStalePlugin(t *testing.T) {
	cp := atStep(localClassControlPlane(), stepAwaitingStorage)
	stale := pluginDaemonSet(4, 0)
	r, _ := storageReconciler(t, cp, stale)
	if done, _ := awaitStorage(t, r, cp); done {
		t.Fatal("the step finished with no ready plugin")
	}
	var ds appsv1.DaemonSet
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(stale), &ds); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ds.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == "host-etc" }) {
		t.Fatalf("the plugin was not re-applied: volumes %v", ds.Spec.Template.Spec.Volumes)
	}
}

// Every install step after AwaitingStorage applies the plugin again, so a
// wrong setting, such as an unreachable KMIP endpoint the FoundationDB claims
// fail on, is corrected during the install and not only once it is Available
// (U-226). What the step itself returns is not asserted.
func TestTheLaterInstallStepsReapplyThePlugin(t *testing.T) {
	for _, step := range []installStep{
		stepApplyingFoundationDB, stepAwaitingFoundationDB, stepBuildingIndices, stepApplyingAPI, stepAwaitingAPI,
	} {
		t.Run(string(step), func(t *testing.T) {
			cp := atStep(localClassControlPlane(), step)
			stale := pluginDaemonSet(4, 4)
			r, _ := storageReconciler(t, cp, stale)
			_, _, _ = r.performInstallStep(context.Background(), cp, step)
			var ds appsv1.DaemonSet
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(stale), &ds); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(ds.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == "host-etc" }) {
				t.Fatalf("the plugin was not re-applied in %s", step)
			}
		})
	}
}

// An install on a platform class writes no plugin in the later steps (U-227).
func TestTheLaterInstallStepsWriteNoPluginForAPlatformClass(t *testing.T) {
	cp := atStep(localControlPlane(), stepApplyingAPI)
	cp.Status.StorageClassName = "standard"
	r, _ := storageReconciler(t, cp)
	_, _, _ = r.performInstallStep(context.Background(), cp, stepApplyingAPI)
	var ds appsv1.DaemonSet
	err := r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: localStorageName}, &ds)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Get plugin = %v, want NotFound", err)
	}
}
