// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The two install steps at the head of the machine, ApplyingStorage and
// AwaitingStorage, on the fake client. Scenarios U-84 to U-94 of
// test-plan-controlplane-storage.md.

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"reflect"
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
	"sigs.k8s.io/controller-runtime/pkg/event"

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

// heldVolume is a PV of the driver on a node.
func heldVolume(name, node string) *corev1.PersistentVolume {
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

func labeledNode(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

// isHolder reads the Node and reports whether it carries the holder label.
func isHolder(t *testing.T, r *ControlPlaneReconciler, name string) bool {
	t.Helper()
	var node corev1.Node
	if err := r.Get(context.Background(), client.ObjectKey{Name: name}, &node); err != nil {
		t.Fatal(err)
	}
	_, labeled := node.Labels[LabelLocalStorageHolder]
	return labeled
}

// A volume's node is labeled as a holder, and the plugin's DaemonSet selects
// the label: the plugin stays there when the placement no longer names the
// node (simplyblock-operator#1336).
func TestTheDriversVolumesPlaceThePlugin(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "cp"}
	r, _ := storageReconciler(t, cp, heldVolume("pvc-1", "old-worker"),
		labeledNode("old-worker", map[string]string{"role": "storage"}), labeledNode("spare", nil))
	ctx := context.Background()
	if err := r.applyLocalStorage(ctx, cp); err != nil {
		t.Fatal(err)
	}
	if !isHolder(t, r, "old-worker") || isHolder(t, r, "spare") {
		t.Fatal("want the holder label on old-worker, which holds a volume, and not on spare")
	}
	var ds appsv1.DaemonSet
	if err := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: localStorageName}, &ds); err != nil {
		t.Fatal(err)
	}
	terms := requiredTerms(&ds)
	if len(terms) != 2 || terms[1].MatchExpressions[0].Key != LabelLocalStorageHolder {
		t.Fatalf("terms = %+v, want the placement and the holders' term", terms)
	}
}

// A holder the placement selects is labeled as well: the label is what keeps
// the plugin on it at the moment someone takes its placement label off, with
// no pass of the operator in between (U-229).
func TestAHolderThePlacementSelectsIsLabeledToo(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "cp"}
	r, _ := storageReconciler(t, cp, heldVolume("pvc-1", "cp-1"), labeledNode("cp-1", map[string]string{"role": "cp"}))
	if err := r.applyLocalStorage(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	if !isHolder(t, r, "cp-1") {
		t.Fatal("cp-1 holds a volume and carries no holder label")
	}
}

// Holders that come and go leave the plugin's DaemonSet as it is: a changed
// pod template restarts the plugin on every node (U-230).
func TestHoldersComeAndGoWithoutAChangeToThePlugin(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "cp"}
	r, _ := storageReconciler(t, cp, labeledNode("old-worker", nil))
	ctx := context.Background()
	template := func() corev1.PodTemplateSpec {
		t.Helper()
		if err := r.applyLocalStorage(ctx, cp); err != nil {
			t.Fatal(err)
		}
		var ds appsv1.DaemonSet
		if err := r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: localStorageName}, &ds); err != nil {
			t.Fatal(err)
		}
		return ds.Spec.Template
	}
	before := template()
	if err := r.Create(ctx, heldVolume("pvc-1", "old-worker")); err != nil {
		t.Fatal(err)
	}
	if with := template(); !reflect.DeepEqual(before, with) {
		t.Fatal("a first volume on a node changed the plugin's pod template")
	}
	if !isHolder(t, r, "old-worker") {
		t.Fatal("old-worker holds a volume and carries no holder label")
	}
}

// The label comes off with the node's last volume, and stays while one is
// left (U-231).
func TestTheHolderLabelComesOffWithTheLastVolume(t *testing.T) {
	cp := localClassControlPlane()
	first, second := heldVolume("pvc-1", "old-worker"), heldVolume("pvc-2", "old-worker")
	r, _ := storageReconciler(t, cp, first, second, labeledNode("old-worker", nil))
	ctx := context.Background()
	apply := func() {
		t.Helper()
		if err := r.applyLocalStorage(ctx, cp); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	if err := r.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	apply()
	if !isHolder(t, r, "old-worker") {
		t.Fatal("the holder label came off a node that still holds a volume")
	}
	if err := r.Delete(ctx, second); err != nil {
		t.Fatal(err)
	}
	apply()
	if isHolder(t, r, "old-worker") {
		t.Fatal("the holder label stayed on a node that holds no volume")
	}
}

// A holder whose label cannot be written ends the pass before the plugin's
// DaemonSet is written. An earlier operator named the holders in the pod
// template, and the DaemonSet written here does not: written first, it would
// take the plugin off a holder outside both placements (U-232).
func TestAHolderThatCannotBeLabeledHoldsThePluginBack(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "cp"}
	r, tr := storageReconciler(t, cp, heldVolume("pvc-1", "old-worker"), labeledNode("old-worker", nil))
	refused := errors.New("the API server is away")
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Node); ok {
				return refused
			}
			return c.Patch(ctx, obj, p, opts...)
		},
	})
	if err := r.applyLocalStorage(context.Background(), cp); !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the refused label", err)
	}
	if n := tr.wrote("DaemonSet"); n != 0 {
		t.Fatalf("%d writes of the plugin's DaemonSet before its holder was labeled", n)
	}
	if tr.wrote("CSIDriver") == 0 {
		t.Fatal("the rest of the driver was not applied: the label decides only the DaemonSet")
	}
}

// A steady-state pass with a holder it cannot label leaves the plugin's
// DaemonSet as it is and applies the database and the API all the same: they
// do not depend on the label, and a node the API server will not patch must
// not freeze them. The pass returns the failure at its end, so it is retried
// (U-240).
func TestAHolderThatCannotBeLabeledDoesNotStopTheSteadyStatePass(t *testing.T) {
	cp := localClassControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "cp"}
	r, tr := storageReconciler(t, cp, vanillaNode, heldVolume("pvc-1", "old-worker"), labeledNode("old-worker", nil))
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Node); ok {
				return errors.New("a policy refuses label changes on nodes")
			}
			return c.Patch(ctx, obj, p, opts...)
		},
	})
	err := r.applyEverything(context.Background(), cp)
	if !errors.Is(err, errHolderNotLabeled) {
		t.Fatalf("err = %v, want the holder that was not labeled, returned at the end of the pass", err)
	}
	if n := tr.wrote("DaemonSet"); n != 0 {
		t.Fatalf("%d writes of the plugin's DaemonSet before its holder was labeled", n)
	}
	if tr.wrote("FoundationDBCluster") == 0 || tr.wrote("Deployment") == 0 {
		t.Fatalf("writes = %v, want the database and the API applied in the same pass", tr.writes)
	}
}

// A holder whose Node is gone is passed over: no plugin can run there, and the
// rest of the driver is still applied (U-233).
func TestAHolderWhoseNodeIsGoneIsPassedOver(t *testing.T) {
	cp := localClassControlPlane()
	r, tr := storageReconciler(t, cp, heldVolume("pvc-1", "gone-worker"))
	if err := r.applyLocalStorage(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	if tr.wrote("DaemonSet") == 0 {
		t.Fatal("the plugin was not applied beside a holder whose Node is gone")
	}
}

// A volume of another driver makes no holder (U-234).
func TestAnotherDriversVolumeMakesNoHolder(t *testing.T) {
	cp := localClassControlPlane()
	foreign := heldVolume("pvc-1", "old-worker")
	foreign.Spec.CSI.Driver = "ebs.csi.aws.com"
	r, tr := storageReconciler(t, cp, foreign, labeledNode("old-worker", nil))
	if err := r.applyLocalStorage(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	if isHolder(t, r, "old-worker") || tr.wrote("Node") != 0 {
		t.Fatal("a volume of another driver labeled its node as a holder")
	}
}

// A holder the API server will not patch ends the pass only where the label
// decides the placement. A holder a placement selects, and any holder of an
// unconstrained placement, keeps the plugin without the label, so the driver
// is applied and the rest of the control plane's pass goes on (U-238).
func TestAHolderThePluginReachesAnywayDoesNotHoldThePassBack(t *testing.T) {
	for name, selector := range map[string]map[string]string{
		"selected by the placement":  {"role": "cp"},
		"an unconstrained placement": nil,
	} {
		t.Run(name, func(t *testing.T) {
			cp := localClassControlPlane()
			cp.Spec.Source.Local.NodeSelector = selector
			r, tr := storageReconciler(t, cp, heldVolume("pvc-1", "cp-1"),
				labeledNode("cp-1", map[string]string{"role": "cp"}),
				labeledNode("spare", map[string]string{LabelLocalStorageHolder: ""}))
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.Node); ok {
						return errors.New("the API server is away")
					}
					return c.Patch(ctx, obj, p, opts...)
				},
			})
			if err := r.applyLocalStorage(context.Background(), cp); err != nil {
				t.Fatalf("err = %v, want the pass to go on", err)
			}
			if tr.wrote("DaemonSet") == 0 {
				t.Fatal("the plugin was not applied")
			}
		})
	}
}

// heldClaim is the claim the pods of these tests name.
const heldClaim = "data"

// podClaiming is a pod on a node that names heldClaim.
func podClaiming(name, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: corev1.PodSpec{
			NodeName: node,
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: heldClaim},
			}}},
		},
	}
}

func claimOfClass(class string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: heldClaim, Namespace: testNamespace},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
}

// The label stays on a node with no PV left while a pod that has not ended
// still names a claim of the driver's class, or a claim that is gone in the
// control plane's namespace: its volume can still be mounted, and the plugin
// has to be there to unmount it. A pod that has ended, a gone claim in a
// namespace the driver does not serve, another class's claim, and a pod on
// another node hold nothing (U-239).
func TestTheHolderLabelStaysWhileAPodStillUsesAVolume(t *testing.T) {
	holder := map[string]string{LabelLocalStorageHolder: ""}
	ended := func(pod *corev1.Pod, phase corev1.PodPhase) *corev1.Pod {
		pod.Status.Phase = phase
		return pod
	}
	elsewhere := podClaiming("other-0", "old-worker")
	elsewhere.Namespace = "another-namespace"
	for name, tc := range map[string]struct {
		objs []client.Object
		want bool
	}{
		"a pod on a claim of the class": {[]client.Object{
			podClaiming("prometheus-0", "old-worker"), claimOfClass(LocalStorageClassName)}, true},
		"a pod on a claim that is gone": {[]client.Object{podClaiming("prometheus-0", "old-worker")}, true},
		"an evicted pod on a claim of the class": {[]client.Object{
			ended(podClaiming("prometheus-0", "old-worker"), corev1.PodFailed), claimOfClass(LocalStorageClassName)}, false},
		"a finished pod on a claim that is gone": {[]client.Object{
			ended(podClaiming("job-x", "old-worker"), corev1.PodSucceeded)}, false},
		"a gone claim in a namespace the driver does not serve": {[]client.Object{elsewhere}, false},
		"a pod on another class's claim": {[]client.Object{
			podClaiming("other-0", "old-worker"), claimOfClass("gp3")}, false},
		"a pod on another node": {[]client.Object{
			podClaiming("prometheus-0", "spare"), claimOfClass(LocalStorageClassName)}, false},
		"no pod": {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			cp := localClassControlPlane()
			r, tr := storageReconciler(t, append(tc.objs, cp, labeledNode("old-worker", holder))...)
			if err := r.applyLocalStorage(context.Background(), cp); err != nil {
				t.Fatal(err)
			}
			if got := isHolder(t, r, "old-worker"); got != tc.want {
				t.Fatalf("holder label = %v, want %v", got, tc.want)
			}
			if n := tr.read("PodList"); n != 1 {
				t.Fatalf("%d lists of the pods in one pass, want one", n)
			}
		})
	}
}

// A pass in which no label can come off reads no pods (U-241).
func TestAPassWithNoFormerHolderReadsNoPods(t *testing.T) {
	cp := localClassControlPlane()
	r, tr := storageReconciler(t, cp, heldVolume("pvc-1", "old-worker"), labeledNode("old-worker", nil))
	if err := r.applyLocalStorage(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	if n := tr.read("PodList"); n != 0 {
		t.Fatalf("%d lists of the pods with no former holder, want none", n)
	}
}

// Only a holder label that was put on or taken off wakes the control plane,
// and a Node that appears carrying it. Every other update of a Node passes
// nothing, so a label a pass cannot set right is not retried at the rate the
// Node is updated, and no Node event reads the volumes (U-235).
func TestOnlyAChangedHolderLabelReachesTheControlPlane(t *testing.T) {
	holder := map[string]string{LabelLocalStorageHolder: ""}
	with, without := labeledNode("old-worker", holder), labeledNode("old-worker", nil)
	p := holderLabelChanged()
	for name, tc := range map[string]struct {
		got, want bool
	}{
		"the label taken off":      {p.Update(event.UpdateEvent{ObjectOld: with, ObjectNew: without}), true},
		"the label put on":         {p.Update(event.UpdateEvent{ObjectOld: without, ObjectNew: with}), true},
		"an update with the label": {p.Update(event.UpdateEvent{ObjectOld: with, ObjectNew: with}), false},
		"an update without it":     {p.Update(event.UpdateEvent{ObjectOld: without, ObjectNew: without}), false},
		"a Node appearing with it": {p.Create(event.CreateEvent{Object: with}), true},
		"a Node appearing without": {p.Create(event.CreateEvent{Object: without}), false},
		"a Node deleted":           {p.Delete(event.DeleteEvent{Object: with}), false},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: passed = %v, want %v", name, tc.got, tc.want)
		}
	}

	cp := localClassControlPlane()
	r, tr := storageReconciler(t, cp, heldVolume("pvc-1", "old-worker"))
	if got := r.holderNodeRequests(context.Background(), without); len(got) != 1 {
		t.Fatalf("requests = %v, want the control plane", got)
	}
	if n := tr.read("PersistentVolume"); n != 0 {
		t.Fatalf("%d reads of the volumes for a Node event, want none", n)
	}
}

// A control plane on a platform class is not woken for the driver's label
// (U-236).
func TestAPlatformClassIsNotWokenForAHolder(t *testing.T) {
	cp := localControlPlane()
	cp.Status.StorageClassName = "gp3"
	r, _ := storageReconciler(t, cp, heldVolume("pvc-1", "old-worker"))
	if got := r.holderNodeRequests(context.Background(), labeledNode("old-worker", nil)); len(got) != 0 {
		t.Fatalf("requests = %v, want none for a control plane that does not use the driver", got)
	}
}

// A volume of the driver coming or going reaches the control plane, so the
// node of a first volume is labeled at once. Another driver's volume and an
// update reach nothing (U-237).
func TestAVolumeOfTheDriverReachesTheControlPlane(t *testing.T) {
	cp := localClassControlPlane()
	r, _ := storageReconciler(t, cp)
	ctx := context.Background()
	if got := r.volumeRequests(ctx, heldVolume("pvc-1", "old-worker")); len(got) != 1 {
		t.Fatalf("requests = %v, want the control plane", got)
	}
	foreign := heldVolume("pvc-2", "old-worker")
	foreign.Spec.CSI.Driver = "ebs.csi.aws.com"
	if got := r.volumeRequests(ctx, foreign); len(got) != 0 {
		t.Fatalf("requests = %v, want none for another driver's volume", got)
	}
	p := volumeComesOrGoes()
	if !p.Create(event.CreateEvent{}) || !p.Delete(event.DeleteEvent{}) || p.Update(event.UpdateEvent{}) {
		t.Fatal("want the creation and the deletion of a volume to pass, and no update")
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
