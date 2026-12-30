// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of spec.discover.mode, the stated intent of a discovery run: what it
// does to the warning about a new cluster beside an existing one, and what the
// run does with a mode that contradicts its clusterRef. The admission rules
// for the same two shapes are tested in config/crd/bases.
package deployment

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	discoverypkg "github.com/simplyblock/simplyblock-operator/internal/discovery"
)

// The warning is for a run that may have left its clusterRef out. One that
// states mode New has said the second cluster is wanted.
func TestARunThatStatesANewClusterCarriesNoWarningBesideAnExistingOne(t *testing.T) {
	found := draftFindings(t,
		&simplyblockv1alpha2.DiscoverSpec{Mode: simplyblockv1alpha2.DiscoverModeNew},
		storageClusterNamed(opsNamespace, "cluster-a"))
	if len(found) != 0 {
		t.Fatalf("findings = %+v, want none for a run that states mode New", found)
	}
}

// A run that states nothing is told of the field that states it.
func TestTheWarningNamesTheModeThatAnswersIt(t *testing.T) {
	found := draftFindings(t, &simplyblockv1alpha2.DiscoverSpec{},
		storageClusterNamed(opsNamespace, "cluster-a"))
	if len(found) != 1 {
		t.Fatalf("findings = %+v, want one", found)
	}
	if !strings.Contains(found[0].Message, "spec.discover.mode New") {
		t.Errorf("the finding is %q, and it does not name spec.discover.mode New", found[0].Message)
	}
}

// Admission refuses both shapes. A run that got past it must not draft the
// cluster it said it did not want, nor grow one it said it would not.
func TestAModeThatContradictsTheClusterRefDraftsNothing(t *testing.T) {
	cases := []struct {
		name string
		spec simplyblockv1alpha2.DiscoverSpec
		want string
	}{
		{
			name: "Grow without a cluster",
			spec: simplyblockv1alpha2.DiscoverSpec{Mode: simplyblockv1alpha2.DiscoverModeGrow},
			want: "names no cluster to grow",
		},
		{
			name: "New with a cluster",
			spec: simplyblockv1alpha2.DiscoverSpec{
				Mode: simplyblockv1alpha2.DiscoverModeNew, ClusterRef: "cluster-a",
			},
			want: "names cluster cluster-a",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &OperatorOpsReconciler{Client: fake.NewClientBuilder().WithScheme(opsScheme(t)).Build()}
			ops := &simplyblockv1alpha2.OperatorOps{ObjectMeta: metav1.ObjectMeta{Name: "discover-1"}}

			config, _, err := r.draftFor(context.Background(), ops, &c.spec, &discoverypkg.Plan{})
			if err == nil {
				t.Fatalf("the run drafted %+v, want a refusal", config.Spec)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("the refusal is %q, and it does not say %q", err, c.want)
			}
		})
	}
}

// A mode that agrees with the clusterRef changes nothing about the draft.
func TestAStatedModeThatHoldsDraftsAsBefore(t *testing.T) {
	r := &OperatorOpsReconciler{Client: fake.NewClientBuilder().WithScheme(opsScheme(t)).Build()}
	ops := &simplyblockv1alpha2.OperatorOps{ObjectMeta: metav1.ObjectMeta{Name: "discover-1"}}

	fresh, _, err := r.draftFor(context.Background(), ops,
		&simplyblockv1alpha2.DiscoverSpec{Mode: simplyblockv1alpha2.DiscoverModeNew}, &discoverypkg.Plan{})
	if err != nil {
		t.Fatalf("mode New: %v", err)
	}
	if fresh.Spec.Cluster == nil || fresh.Spec.ClusterRef != "" {
		t.Errorf("mode New drafted %+v, want a cluster of its own", fresh.Spec)
	}
}
