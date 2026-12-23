// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests that NodeExpandVolume does not log the secrets its request carries. It
// has its own file because it redirects klog, which no other test here does.

package node

import (
	"bytes"
	"context"
	"flag"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/klog"
)

// Regression: simplyblock-operator#184 — the request was logged with %+v, and
// its node-expand secrets with it.
func TestExpandDoesNotLogTheRequestSecrets(t *testing.T) {
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	if err := fs.Set("logtostderr", "false"); err != nil {
		t.Fatalf("logtostderr: %v", err)
	}
	t.Cleanup(func() { _ = fs.Set("logtostderr", "true") })
	var out bytes.Buffer
	klog.SetOutputBySeverity("INFO", &out)

	ns, _ := newStackedServer(t, newRecordingRunner())
	parent := stashedAt(t, stagedContext())
	_, _ = ns.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
		VolumeId:          pvcTestHandle,
		StagingTargetPath: parent,
		VolumePath:        filepath.Join(parent, pvcTestHandle),
		VolumeCapability:  mountCapability(),
		Secrets:           map[string]string{"password": "s3cr3t-value"},
	})
	klog.Flush()

	if !strings.Contains(out.String(), "NodeExpandVolume") {
		t.Fatalf("the request was not logged at all:\n%s", out.String())
	}
	if strings.Contains(out.String(), "s3cr3t-value") {
		t.Errorf("the request's secrets reached the log:\n%s", out.String())
	}
}
