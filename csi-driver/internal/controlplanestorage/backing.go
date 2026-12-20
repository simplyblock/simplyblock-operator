// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Choosing a volume's backing, and preparing a directory volume for SELinux
// (design-controlplane-storage.md §5.3.2 and §5.3.3).

package controlplanestorage

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
)

// selinuxContext is the label a directory volume gets on an enforcing node:
// the type every container may write, which the kubelet narrows to the pod
// with its categories.
const selinuxContext = "system_u:object_r:container_file_t:s0"

// chooseBacking decides a new volume's backing. It runs on every call, so a
// module loaded after the plugin started is used from then on:
//
//  1. /sys/module/loop exists: the module is loaded or built in.
//  2. Otherwise, modprobe loop runs against the host's /lib/modules and the
//     host's /etc/modprobe.d, read below the host's /etc the plugin mounts,
//     so a host that refuses the module keeps it unloaded. The module has to
//     appear.
//  3. /dev/loop-control hands out a free index.
//
// Any failed step chooses Directory, logged with the step's name.
func (d *Driver) chooseBacking(ctx context.Context) Backing {
	if err := d.ensureModule(ctx, "loop"); err != nil {
		klog.Warningf("no loop devices on %s (%v), so the volume is a directory whose size is not enforced",
			d.cfg.NodeID, err)
		return BackingDirectory
	}
	if err := d.deps.Loops.Probe(); err != nil {
		klog.Warningf("no loop devices on %s (probe /dev/loop-control: %v), "+
			"so the volume is a directory whose size is not enforced", d.cfg.NodeID, err)
		return BackingDirectory
	}
	return BackingLoopFile
}

// ensureModule loads a kernel module where it is not loaded yet, obeying the
// host's modprobe configuration.
func (d *Driver) ensureModule(ctx context.Context, name string) error {
	module := filepath.Join(d.deps.Sys, "module", name)
	if _, err := os.Stat(module); err == nil {
		return nil
	}
	args := []string{name}
	if conf := filepath.Join(d.deps.HostEtc, "modprobe.d"); isDir(conf) {
		args = []string{"-C", conf, name}
	}
	if err := d.run(ctx, "modprobe", args...); err != nil {
		return status.Errorf(codes.Unavailable, "load the %s module: %v", name, status.Convert(err).Message())
	}
	if _, err := os.Stat(module); err != nil {
		return status.Errorf(codes.Unavailable, "modprobe %s succeeded and %s is still absent", name, module)
	}
	return nil
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// labelForSELinux labels a directory volume on a node whose SELinux enforces,
// so a pod may write it however the kubelet relabels a bind-mounted directory
// under /var. A node without SELinux, or with it permissive, is left alone.
func (d *Driver) labelForSELinux(ctx context.Context, dir string) error {
	b, err := os.ReadFile(filepath.Join(d.deps.Sys, "fs", "selinux", "enforce"))
	if err != nil || strings.TrimSpace(string(b)) != "1" {
		return nil
	}
	return d.run(ctx, "chcon", selinuxContext, dir)
}
