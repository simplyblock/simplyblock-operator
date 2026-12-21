// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func clusterWithHugePages(size string) *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "sb"},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			MaxSubsystemCount: ptr.To(int32(10)),
			VCPUCount:         ptr.To(int32(8)),
			MinHugePagesSize:  size,
		},
	}
}

// The floor reaches the control plane in bytes. A bare number is gigabytes, as
// the field documents, and was once sent as that many bytes: a floor of nothing.
func TestCreationParamsCarryTheHugePagesFloorInBytes(t *testing.T) {
	for size, want := range map[string]int64{
		"":     0,
		"16":   16_000_000_000,
		"16G":  16_000_000_000,
		"16Gi": 16 << 30,
	} {
		params, err := (&StorageClusterReconciler{}).creationParams(
			context.Background(), clusterWithHugePages(size))
		if err != nil {
			t.Fatalf("minHugePagesSize %q: %v", size, err)
		}
		if params.HugepagesMemBytes != want {
			t.Errorf("minHugePagesSize %q is sent as %d bytes, want %d",
				size, params.HugepagesMemBytes, want)
		}
	}
}

// A floor that does not read as a size stops the creation and is reported. Sent
// as unset, the nodes would size themselves and nothing would say the stated
// floor was dropped.
func TestCreationParamsRefuseAHugePagesFloorThatIsNotASize(t *testing.T) {
	recorder := events.NewFakeRecorder(4)
	r := &StorageClusterReconciler{Recorder: recorder}

	_, err := r.creationParams(context.Background(), clusterWithHugePages("16 gigs"))
	if err == nil {
		t.Fatal("the cluster would be created without its floor, want an error")
	}
	if !strings.Contains(err.Error(), `spec.minHugePagesSize is "16 gigs"`) {
		t.Errorf("the error does not name the field and its value: %v", err)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, InvalidConfig) || !strings.Contains(event, "16 gigs") {
			t.Errorf("the event does not report the value: %q", event)
		}
	default:
		t.Error("no event was raised for the refused value")
	}
}
