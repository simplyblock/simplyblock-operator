// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The plugin's DaemonSet as the operator renders it, created on a real
// apiserver. Scenario I-20 of test-plan-controlplane-storage.md.
//
// The fake client stores whatever it is given, so a rendering the API server
// refuses passes every test written against it. That is how one matchFields
// requirement naming two nodes reached a release: the unit test asserted the
// shape the code produced, and only the API server knew a requirement on
// metadata.name takes exactly one value. The holders are selected by a label
// now, and the rendering is still created here for the same reason.

package controlplane

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
)

// The DaemonSet the operator renders for a constrained placement, with the
// holders' term on their label, is one the API server admits (I-20).
func TestTheAPIServerAdmitsThePluginWithTheHoldersTerm(t *testing.T) {
	apiClient := apiServer(t)
	t.Setenv(ownimage.Env, testOperatorImage)

	cp := placedControlPlane(map[string]string{"role": "cp"}, map[string]string{"role": "fdb"})
	cp.Namespace = freshNamespace(t, apiClient)

	ds, err := localStorageDaemonSet(cp)
	if err != nil {
		t.Fatal(err)
	}
	if terms := requiredTerms(ds); len(terms) != 3 {
		t.Fatalf("terms = %+v, want the two placements and the holders' term", terms)
	}
	if err := apiClient.Create(context.Background(), ds); err != nil {
		t.Fatalf("the API server refused the plugin's DaemonSet: %v", err)
	}

	// The control: the shape that was shipped, which this test has to be able
	// to tell from the one above.
	refused := ds.DeepCopy()
	refused.ResourceVersion = ""
	refused.Name += "-two-values"
	affinity := refused.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	affinity.NodeSelectorTerms = append(affinity.NodeSelectorTerms[:2], corev1.NodeSelectorTerm{
		MatchFields: []corev1.NodeSelectorRequirement{{
			Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"worker-a", "worker-b"},
		}},
	})
	if err := apiClient.Create(context.Background(), refused); err == nil {
		t.Fatal("the API server admitted a metadata.name requirement with two values, so this test checks nothing")
	}
}
