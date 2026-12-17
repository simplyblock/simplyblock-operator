// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a discovery run reports about the draft it wrote beyond the draft
// itself: the generator's findings, such as topology only some workers carry,
// reach the reviewer as Warning events on the run under their own reasons.

package deployment

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	discoverypkg "github.com/simplyblock/simplyblock-operator/internal/discovery"
)

func TestAFleetWithSomeZonesReportsTheWorkersWithout(t *testing.T) {
	var fleet *discoveryCase
	for _, c := range loadDiscoveryCases(t) {
		if c.Name == "fleet/fleet-02-three-uniform-workers" {
			fleet = &c
		}
	}
	if fleet == nil {
		t.Fatal("the fleet-02 case is missing")
	}
	// Two zones, so the labels separate something, and worker-02 without one.
	zones := map[string]string{"worker-01": "zone-a", "worker-03": "zone-b"}
	for _, object := range fleet.Objects {
		if node, ok := object.(*corev1.Node); ok && zones[node.Name] != "" {
			node.Labels = map[string]string{corev1.LabelTopologyZone: zones[node.Name]}
		}
	}

	scheme := opsScheme(t)
	ops := fleet.Ops.DeepCopy()
	recorder := events.NewFakeRecorder(1024)
	reconciler := &OperatorOpsReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(fleet.Objects, ops)...).
			WithStatusSubresource(ops).Build(),
		Scheme: scheme, Recorder: recorder, ProbeImage: opsImage,
	}
	if _, err := reconciler.write(context.Background(), ops); err != nil {
		t.Fatalf("write: %v", err)
	}

	var reported []string
	for len(recorder.Events) > 0 {
		if line := <-recorder.Events; strings.Contains(line, discoverypkg.TopologyIncomplete) {
			reported = append(reported, line)
		}
	}
	if len(reported) != 1 || !strings.HasPrefix(reported[0], corev1.EventTypeWarning) ||
		!strings.Contains(reported[0], "worker-02") || strings.Contains(reported[0], "worker-01") ||
		strings.Contains(reported[0], "worker-03") {
		t.Errorf("%s events = %v, want one Warning naming the unlabeled workers", discoverypkg.TopologyIncomplete, reported)
	}
}

// A disk the draft records by its slot is drafted, and the run warns about it
// twice: as a Warning event on the run, where a reviewer reads it, and in the
// operator's log, where somebody reading why a cluster was deployed onto a
// replaced disk looks first.
func TestADiskNamedByItsSlotIsWarnedAboutInAnEventAndTheLog(t *testing.T) {
	var slotCase *discoveryCase
	for _, c := range loadDiscoveryCases(t) {
		if c.Name == "dev/dev-23-a-disk-named-by-its-slot" {
			slotCase = &c
		}
	}
	if slotCase == nil {
		t.Fatal("the dev-23 case is missing")
	}

	scheme := opsScheme(t)
	ops := slotCase.Ops.DeepCopy()
	recorder := events.NewFakeRecorder(1024)
	reconciler := &OperatorOpsReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(slotCase.Objects, ops)...).
			WithStatusSubresource(ops).Build(),
		Scheme: scheme, Recorder: recorder, ProbeImage: opsImage,
	}
	var logged []string
	logger := funcr.New(func(prefix, args string) { logged = append(logged, args) }, funcr.Options{})
	if _, err := reconciler.write(logf.IntoContext(context.Background(), logger), ops); err != nil {
		t.Fatalf("write: %v", err)
	}

	var reported []string
	for len(recorder.Events) > 0 {
		if line := <-recorder.Events; strings.Contains(line, discoverypkg.DeviceNamedBySlot) {
			reported = append(reported, line)
		}
	}
	if len(reported) != 1 || !strings.HasPrefix(reported[0], corev1.EventTypeWarning) ||
		!strings.Contains(reported[0], "/dev/disk/by-path/pci-0000:00:08.0") {
		t.Errorf("%s events = %v, want one Warning naming vdb's slot", discoverypkg.DeviceNamedBySlot, reported)
	}

	var warned []string
	for _, line := range logged {
		if strings.Contains(line, discoverypkg.DeviceNamedBySlot) {
			warned = append(warned, line)
		}
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "/dev/disk/by-path/pci-0000:00:08.0") {
		t.Errorf("logged %v, want one line naming the %s finding and vdb's slot", warned, discoverypkg.DeviceNamedBySlot)
	}
}
