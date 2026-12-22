// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the deprecated-fields check: every StorageNode and StorageNodeSet
// that sets a field deprecated in v1alpha2 is listed, and nothing else is.

package check

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/retired"
)

func nodeWith(name string, overrides *simplyblockv1alpha1.StorageNodeOverrides) *simplyblockv1alpha1.StorageNode {
	return &simplyblockv1alpha1.StorageNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "simplyblock"},
		Spec:       simplyblockv1alpha1.StorageNodeSpec{Overrides: overrides},
	}
}

func TestDeprecated_ANodeSettingOneIsListed(t *testing.T) {
	scope := scopeOver(t,
		nodeWith("filtered", &simplyblockv1alpha1.StorageNodeOverrides{
			PcieDenyList: []string{"0000:09:00.0"}, SpdkSystemMemory: "8G",
		}),
		nodeWith("plain", &simplyblockv1alpha1.StorageNodeOverrides{SpdkImage: "spdk:v1"}),
		nodeWith("bare", nil),
	)

	findings := runCheck(t, []upgrade.Check{DeprecatedFields()}, IDDeprecatedFields, scope)
	if len(findings) != 1 {
		t.Fatalf("got %d findings, want 1:\n%v", len(findings), findings)
	}
	f := findings[0]
	if f.Severity != upgrade.SeverityWarning {
		t.Errorf("severity = %s, want a warning: the fields are still applied", f.Severity)
	}
	for _, want := range []string{"filtered", "spec.overrides.pcieDenyList", "spec.overrides.spdkSystemMemory"} {
		if !strings.Contains(f.String(), want) {
			t.Errorf("the finding does not name %s:\n%s", want, f)
		}
	}
}

func TestDeprecated_ASetSettingOneIsListed(t *testing.T) {
	set := &retired.StorageNodeSet{
		ObjectMeta: metav1.ObjectMeta{Name: "fleet", Namespace: "simplyblock"},
		Spec: retired.StorageNodeSetSpec{
			PcieModel: "Samsung PM1733", DriveSizeRange: "1T-4T",
		},
	}

	findings := runCheck(t, []upgrade.Check{DeprecatedFields()}, IDDeprecatedFields, scopeOver(t, set))
	if len(findings) != 1 {
		t.Fatalf("got %d findings, want 1:\n%v", len(findings), findings)
	}
	for _, want := range []string{"fleet", "spec.pcieModel", "spec.driveSizeRange"} {
		if !strings.Contains(findings[0].String(), want) {
			t.Errorf("the finding does not name %s:\n%s", want, findings[0])
		}
	}
}
