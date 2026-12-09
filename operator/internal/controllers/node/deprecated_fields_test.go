// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A StorageNode that still sets a deprecated field reports it: a Deprecated
// condition naming the fields, and one Warning event when it starts. The fields
// are removed in the next release, and a node that relies on one has to be
// found before then.

package node

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
)

func TestANodeWithDeprecatedFieldsReportsThem(t *testing.T) {
	r, apiClient := aSteadyNode(t, aControlPlane())
	node := nodeRead(t, apiClient)
	node.Spec.Config.PcieDenyList = []string{"0000:09:00.0"} //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	node.Spec.Config.SpdkSystemMemory = "8G"                 //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	if err := apiClient.Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}

	settle(t, r)

	cond := meta.FindStatusCondition(nodeRead(t, apiClient).Status.Conditions, ConditionDeprecated)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("%s condition = %+v, want True", ConditionDeprecated, cond)
	}
	for _, field := range []string{"spec.config.pcieDenyList", "spec.config.spdkSystemMemory"} {
		if !strings.Contains(cond.Message, field) {
			t.Errorf("the condition does not name %s: %s", field, cond.Message)
		}
	}

	recorder := r.Recorder.(*events.FakeRecorder)
	warnings := drain(recorder)
	if !strings.Contains(warnings, DeprecatedFields) {
		t.Errorf("no %s event was raised: %q", DeprecatedFields, warnings)
	}
	settle(t, r)
	if again := drain(recorder); strings.Contains(again, DeprecatedFields) {
		t.Errorf("the event was raised again on an unchanged node: %q", again)
	}
}

func TestANodeWithoutDeprecatedFieldsCarriesNoCondition(t *testing.T) {
	r, apiClient := aSteadyNode(t, aControlPlane())
	node := nodeRead(t, apiClient)
	node.Spec.Config.PcieModel = "Samsung PM1733" //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	if err := apiClient.Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	settle(t, r)

	node = nodeRead(t, apiClient)
	node.Spec.Config.PcieModel = "" //nolint:staticcheck // SA1019: the deprecated field is kept, and read, for one release
	if err := apiClient.Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	settle(t, r)

	if cond := meta.FindStatusCondition(nodeRead(t, apiClient).Status.Conditions, ConditionDeprecated); cond != nil {
		t.Errorf("a node with nothing deprecated set still carries %+v", cond)
	}
}

// drain returns every event the recorder holds, one per line.
func drain(recorder *events.FakeRecorder) string {
	var out []string
	for {
		select {
		case e := <-recorder.Events:
			out = append(out, e)
		default:
			return strings.Join(out, "\n")
		}
	}
}
