// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the release check that refuses an upgrade while a ControlPlane, a
// SimplyblockDriver, or a StorageCluster sits outside the operator's namespace,
// where the upgraded operator can no longer write its workloads (#204).

package releases

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
)

func TestAWorkloadOwnerOutsideTheOperatorNamespaceIsRefused(t *testing.T) {
	inPlace := []client.Object{
		&simplyblockv1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "simplyblock", Namespace: ns}},
		&simplyblockv1alpha2.SimplyblockDriver{ObjectMeta: metav1.ObjectMeta{Name: "simplyblock", Namespace: ns}},
		aCluster("in-place", simplyblockv1alpha2.StorageClusterPhaseOnline),
	}
	if f := run(t, scopeWith(t, inPlace...), workloadOwnersInOperatorNamespace); len(f) != 0 {
		t.Fatalf("%v on a deployment whose objects are all in the operator's namespace", f)
	}

	elsewhere := []client.Object{
		&simplyblockv1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "simplyblock", Namespace: "tenant-a"}},
		&simplyblockv1alpha2.SimplyblockDriver{ObjectMeta: metav1.ObjectMeta{Name: "csi", Namespace: "tenant-b"}},
		&simplyblockv1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "cluster-prod"}},
	}
	f := run(t, scopeWith(t, slices.Concat(inPlace, elsewhere)...), workloadOwnersInOperatorNamespace)
	if !f.Blocked() {
		t.Fatalf("no refusal while three objects sit outside the operator's namespace: %v", f)
	}
	rendered := f.String()
	for _, want := range []string{
		"tenant-a/simplyblock", "tenant-b/csi", "cluster-prod/prod",
		ns, // where they have to move
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the finding does not name %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "in-place") {
		t.Errorf("the finding names an object that is in the operator's namespace:\n%s", rendered)
	}
}

// The check runs on every release upgrade, which is what puts it in the
// chart's pre-upgrade hook before Helm changes the operator's roles.
func TestTheWorkloadNamespaceCheckIsGeneric(t *testing.T) {
	if !slices.ContainsFunc(genericChecks(), func(c upgrade.Check) bool { return c.ID() == IDWorkloadOwnersInNamespace }) {
		t.Errorf("%s is not among the generic release checks", IDWorkloadOwnersInNamespace)
	}
}
