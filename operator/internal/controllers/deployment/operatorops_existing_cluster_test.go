// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of what a discovery run says when it drafts a new cluster in a
// namespace that already holds one. They sit apart from the run's other unit
// tests because they are about one finding and the three ways not to raise it.
package deployment

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	discoverypkg "github.com/simplyblock/simplyblock-operator/internal/discovery"
	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

func storageClusterNamed(namespace, name string) *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	}
}

// draftFindings asks a run in opsNamespace what it has to say about the
// clusters already there, and returns the findings of the reason under test.
func draftFindings(t *testing.T, spec *simplyblockv1alpha2.DiscoverSpec, existing ...client.Object) []discoverypkg.Finding {
	t.Helper()
	r := &OperatorOpsReconciler{
		Client: fake.NewClientBuilder().WithScheme(opsScheme(t)).WithObjects(existing...).Build(),
	}
	ops := &simplyblockv1alpha2.OperatorOps{
		ObjectMeta: metav1.ObjectMeta{Name: "discover-1", Namespace: opsNamespace},
	}
	finding, err := r.findClustersBeside(context.Background(), ops, spec)
	if err != nil {
		t.Fatalf("the namespace's clusters could not be read: %v", err)
	}
	if finding == nil {
		return nil
	}
	return []discoverypkg.Finding{finding.finding()}
}

// A run that names no cluster drafts a new one. Beside a cluster that already
// exists that is as likely a growth run missing its clusterRef as a second
// cluster somebody wants, and the draft is valid either way, so the run says
// which cluster is there and which field grows it.
func TestADraftOfANewClusterBesideAnExistingOneSaysSo(t *testing.T) {
	found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{},
		storageClusterNamed(opsNamespace, "cluster-b"),
		storageClusterNamed(opsNamespace, "cluster-a"))

	if len(found) != 1 {
		t.Fatalf("findings = %+v, want one naming the existing clusters", found)
	}
	message := found[0].Message
	for _, want := range []string{"cluster-a, cluster-b", "spec.discover.clusterRef"} {
		if !strings.Contains(message, want) {
			t.Errorf("the finding is %q, and it does not carry %q", message, want)
		}
	}
}

func TestADraftOfTheFirstClusterCarriesNoSuchFinding(t *testing.T) {
	if found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{}); len(found) != 0 {
		t.Fatalf("findings = %+v, want none in a namespace with no cluster", found)
	}
}

// A cluster of another namespace is not one this run could have grown.
func TestAClusterOfAnotherNamespaceIsNotReported(t *testing.T) {
	found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{},
		storageClusterNamed("another-namespace", "cluster-a"))
	if len(found) != 0 {
		t.Fatalf("findings = %+v, want none for a cluster of another namespace", found)
	}
}

// A growth run named its cluster, which is the answer the finding asks for.
func TestAGrowthDraftCarriesNoSuchFinding(t *testing.T) {
	found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{ClusterRef: "cluster-a"},
		storageClusterNamed(opsNamespace, "cluster-a"))
	if len(found) != 0 {
		t.Fatalf("findings = %+v, want none for a run that names its cluster", found)
	}
}

// A cluster stuck in deletion is not one to grow, and the run that follows its
// removal is the redeployment the finding would argue against.
func TestAClusterBeingDeletedIsNotReported(t *testing.T) {
	leaving := storageClusterNamed(opsNamespace, "old")
	leaving.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	leaving.Finalizers = []string{"test.simplyblock.io/held"}

	if found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{}, leaving); len(found) != 0 {
		t.Errorf("a cluster that is being deleted was reported: %v", found)
	}
}

// aRunThatWrites is the fleet-02 run, about to write its draft into a namespace
// that holds whatever existing lists.
func aRunThatWrites(
	t *testing.T, existing ...client.Object,
) (*OperatorOpsReconciler, *simplyblockv1alpha2.OperatorOps, *events.FakeRecorder) {
	t.Helper()
	var fleet *discoveryCase
	for _, c := range loadDiscoveryCases(t) {
		// The name is a path, and it is read with the separators of the
		// machine the tests run on.
		if strings.HasSuffix(filepath.ToSlash(c.Name), "fleet/fleet-02-three-uniform-workers") {
			fleet = &c
		}
	}
	if fleet == nil {
		t.Fatal("the fleet-02 case is missing")
	}
	scheme := opsScheme(t)
	ops := fleet.Ops.DeepCopy()
	for _, object := range existing {
		object.SetNamespace(ops.Namespace)
	}
	recorder := events.NewFakeRecorder(1024)
	objects := append(append(fleet.Objects, ops), existing...)
	return &OperatorOpsReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
			WithStatusSubresource(ops).Build(),
		Scheme: scheme, Recorder: recorder, ProbeImage: opsImage,
	}, ops, recorder
}

func warnedBeside(recorder *events.FakeRecorder) bool {
	for len(recorder.Events) > 0 {
		line := <-recorder.Events
		if strings.HasPrefix(line, corev1.EventTypeWarning) && strings.Contains(line, NewClusterBesideExisting) {
			return true
		}
	}
	return false
}

// The finding is on the run where a reviewer reads it: in status.message, which
// stays, and as a Warning event, which is gone within the hour.
func TestTheRunsMessageCarriesTheWarningBesideAnExistingCluster(t *testing.T) {
	r, ops, recorder := aRunThatWrites(t, storageClusterNamed("", "cluster-a"))

	if _, err := r.write(context.Background(), ops); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, want := range []string{"WARNING", "cluster-a", "spec.discover.clusterRef"} {
		if !strings.Contains(ops.Status.Message, want) {
			t.Errorf("status.message is %q, and it does not carry %q", ops.Status.Message, want)
		}
	}
	if strings.Contains(ops.Status.Message, ". the draft") {
		t.Errorf("status.message carries the event's sentence: %q", ops.Status.Message)
	}
	if !warnedBeside(recorder) {
		t.Error("no Warning event carried the finding")
	}
}

// Regression: review of simplyblock-operator#1317. The usual way to find the
// document already there is this same run: it created the draft, its status
// update failed, and write ran again. The second pass dropped the warning, so
// status.message never carried it.
func TestTheWarningSurvivesAPassThatFindsTheRunsOwnDraft(t *testing.T) {
	r, ops, recorder := aRunThatWrites(t, storageClusterNamed("", "cluster-a"))
	again := ops.DeepCopy()

	if _, err := r.write(context.Background(), ops); err != nil {
		t.Fatalf("write: %v", err)
	}
	for len(recorder.Events) > 0 {
		<-recorder.Events
	}
	// The pass after a status update that failed: the run as it was read
	// before, and the draft in place.
	if _, err := r.write(context.Background(), again); err != nil {
		t.Fatalf("write again: %v", err)
	}
	if !strings.Contains(again.Status.Message, "WARNING") || !strings.Contains(again.Status.Message, "cluster-a") {
		t.Errorf("status.message after the second pass is %q, and the warning is gone", again.Status.Message)
	}
	if !warnedBeside(recorder) {
		t.Error("the second pass raised no Warning event for the finding")
	}
}

// A document under the run's name that is not its unapproved draft of a new
// cluster is another matter: it may be approved, and the cluster it made may be
// the one the finding would name.
func TestADocumentThatIsNotTheRunsDraftCarriesNoWarning(t *testing.T) {
	for name, change := range map[string]func(*simplyblockv1alpha2.ClusterDeploymentConfig){
		"approved":            func(c *simplyblockv1alpha2.ClusterDeploymentConfig) { c.Spec.Approved = true },
		"another run's":       func(c *simplyblockv1alpha2.ClusterDeploymentConfig) { c.Labels[nodeprobe.LabelRun] = "another-run" },
		"a growth document's": func(c *simplyblockv1alpha2.ClusterDeploymentConfig) { c.Spec.ClusterRef = "cluster-a" },
	} {
		t.Run(name, func(t *testing.T) {
			r, ops, recorder := aRunThatWrites(t, storageClusterNamed("", "cluster-a"))
			standing := &simplyblockv1alpha2.ClusterDeploymentConfig{ObjectMeta: metav1.ObjectMeta{
				Name: configNamePrefix + ops.Name, Namespace: ops.Namespace,
				Labels: map[string]string{nodeprobe.LabelRun: ops.Name},
			}}
			change(standing)
			if err := r.Create(context.Background(), standing); err != nil {
				t.Fatalf("write the standing document: %v", err)
			}

			if _, err := r.write(context.Background(), ops); err != nil {
				t.Fatalf("write: %v", err)
			}
			if strings.Contains(ops.Status.Message, "WARNING") {
				t.Errorf("status.message warns about a document the run did not draft: %q", ops.Status.Message)
			}
			if warnedBeside(recorder) {
				t.Error("a Warning event was raised for a document the run did not draft")
			}
		})
	}
}

// An approved document of a new cluster whose StorageCluster does not exist yet
// is a cluster on its way. A growth run started right after the approval is
// when the missing clusterRef is most likely.
func TestAnApprovedDocumentWhoseClusterIsNotThereYetIsReported(t *testing.T) {
	approved := &simplyblockv1alpha2.ClusterDeploymentConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: opsNamespace, Name: "discovered-first"},
		Spec:       simplyblockv1alpha2.ClusterDeploymentConfigSpec{Approved: true},
	}
	draft := &simplyblockv1alpha2.ClusterDeploymentConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: opsNamespace, Name: "discovered-draft"},
	}
	growth := &simplyblockv1alpha2.ClusterDeploymentConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: opsNamespace, Name: "discovered-growth"},
		Spec:       simplyblockv1alpha2.ClusterDeploymentConfigSpec{Approved: true, ClusterRef: "cluster-a"},
	}
	built := &simplyblockv1alpha2.ClusterDeploymentConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: opsNamespace, Name: "discovered-built"},
		Spec:       simplyblockv1alpha2.ClusterDeploymentConfigSpec{Approved: true},
		Status:     simplyblockv1alpha2.ClusterDeploymentConfigStatus{ClusterRef: "cluster-gone"},
	}

	found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{}, approved, draft, growth, built)

	if len(found) != 1 {
		t.Fatalf("findings = %+v, want one naming the approved document", found)
	}
	if !strings.Contains(found[0].Message, "discovered-first") {
		t.Errorf("the finding is %q, and it does not name the approved document", found[0].Message)
	}
	for _, other := range []string{"discovered-draft", "discovered-growth", "discovered-built"} {
		if strings.Contains(found[0].Message, other) {
			t.Errorf("the finding names %s, which is no cluster on its way: %q", other, found[0].Message)
		}
	}
}

// The message of a run is one line in a column, so a long list is cut.
func TestALongListOfClustersIsCut(t *testing.T) {
	letters := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	existing := make([]client.Object, 0, len(letters))
	for _, name := range letters {
		existing = append(existing, storageClusterNamed(opsNamespace, "cluster-"+name))
	}

	found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{}, existing...)

	if len(found) != 1 {
		t.Fatalf("findings = %+v, want one", found)
	}
	if !strings.Contains(found[0].Message, "cluster-e, and 3 more") || strings.Contains(found[0].Message, "cluster-f") {
		t.Errorf("the finding is %q, want the first five names and a count of the rest", found[0].Message)
	}
}

// Regression: second review of simplyblock-operator#1317. The standing
// document is read through the operator's cache, which a pass a few
// milliseconds after the create does not hold yet. Not found was answered as not
// this run's draft, so the warning was dropped for good on exactly the retry
// it was kept for. The pass is repeated instead.
func TestAStandingDraftTheCacheDoesNotHoldYetRepeatsThePass(t *testing.T) {
	r, ops, _ := aRunThatWrites(t, storageClusterNamed("", "cluster-a"))
	again := ops.DeepCopy()
	if _, err := r.write(context.Background(), ops); err != nil {
		t.Fatalf("write: %v", err)
	}
	// The fake client reads its own writes, so the draft is hidden from Get as
	// a cache that lags would hide it.
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, hidden := obj.(*simplyblockv1alpha2.ClusterDeploymentConfig); hidden {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "clusterdeploymentconfigs"}, key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	done, err := r.write(context.Background(), again)

	if err == nil || done {
		t.Fatalf("write = %v, %v; want an error that repeats the pass", done, err)
	}
	var refusal *refusedError
	if errors.As(err, &refusal) {
		t.Errorf("the run is refused (%v) over a read that only has to be repeated", err)
	}
	if again.Status.Message != "" {
		t.Errorf("status.message was written without the warning: %q", again.Status.Message)
	}
}

// A document that was approved and failed before it made a cluster makes none,
// and stays where it is. Named as a cluster on its way, it warned every later
// run of the namespace about a cluster that never comes.
func TestAnApprovedDocumentThatFailedWithoutAClusterIsNotReported(t *testing.T) {
	failed := &simplyblockv1alpha2.ClusterDeploymentConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: opsNamespace, Name: "discovered-failed"},
		Spec:       simplyblockv1alpha2.ClusterDeploymentConfigSpec{Approved: true},
		Status: simplyblockv1alpha2.ClusterDeploymentConfigStatus{
			Phase: simplyblockv1alpha2.ClusterDeploymentConfigPhaseFailed,
		},
	}

	if found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{}, failed); len(found) != 0 {
		t.Errorf("a failed document without a cluster was reported: %v", found)
	}
}
