// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"strings"
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// The floor a run proposes is the pages it read, counted in binary gigabytes, so
// it carries the binary unit. Written with a bare G the cluster reads it as
// decimal, a floor about 7% under what the worker has.
func TestTheProposedHugePagesFloorIsWhatWasRead(t *testing.T) {
	device := disk("nvme0n1", "0000:5e:00.0", 0, 3*tib)
	plan := Plan{Class: ClassNVMe, Workers: []Worker{{
		Name:    "worker-1",
		Class:   ClassNVMe,
		Devices: []nodeprobe.Device{device},
		// 16 pages of 1 GiB free on memory node 0, where the device is.
		Report: report("worker-1", device),
	}}}

	size, note := hugePagesFor(plan)
	if size != "16Gi" {
		t.Fatalf("the run proposes %q, want 16Gi", size)
	}
	if !strings.Contains(note, "16Gi") || !strings.Contains(note, "worker-1") {
		t.Errorf("the note does not state the floor and where it was read: %q", note)
	}

	bytes, err := utils.ParseHugePagesSize(size)
	if err != nil {
		t.Fatalf("the cluster would refuse the proposed floor: %v", err)
	}
	if bytes != 16<<30 {
		t.Errorf("the cluster reads the proposed floor as %d bytes, want %d", bytes, 16<<30)
	}
}
