// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of what a discovery run says when it drafts a new cluster in a
// namespace that already holds one. They sit apart from the run's other unit
// tests because they are about one finding and the three ways not to raise it.
package deployment

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	discoverypkg "github.com/simplyblock/simplyblock-operator/internal/discovery"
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
	return []discoverypkg.Finding{*finding}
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
