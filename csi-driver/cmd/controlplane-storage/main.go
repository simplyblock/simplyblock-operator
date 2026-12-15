// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The control-plane storage driver, controlplane-storage.csi.simplyblock.io:
// the CSI driver that serves the simplyblock control plane's own volumes from
// the node's root filesystem (design-controlplane-storage.md §5). It ships in
// the spdkcsi image as /app/controlplane-storage, a binary of its own so that
// neither driver's flags or logs can be mistaken for the other's.
//
// One process serves the identity, controller, and node services on one
// socket. Every node runs it beside its own external-provisioner in
// distributed mode, so there is no central controller.

package main

import (
	"flag"
	"os"

	"k8s.io/klog"
	"k8s.io/mount-utils"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/loopdev"

	"github.com/simplyblock/csi-driver/internal/controlplanestorage"
	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

// version is set at build time through the linker flag -X main.version.
var version = "dev"

func main() {
	cfg := controlplanestorage.Config{Version: version}
	endpoint := flag.String("endpoint", "unix:///csi/csi.sock", "CSI endpoint")
	flag.StringVar(&cfg.NodeID, "node-id", "", "This node's name, its topology value and identity")
	flag.StringVar(&cfg.Root, "root", "/var/lib/simplyblock/controlplane-storage",
		"Where volumes live, the same path inside the container and on the host")
	flag.StringVar(&cfg.AllowedNamespace, "allowed-namespace", "",
		"The only namespace whose claims CreateVolume accepts")
	flag.IntVar(&cfg.ReservePercent, "reserve-percent", 15,
		"Share of the filesystem holding --root that volumes never take, in percent")

	klog.InitFlags(nil)
	if err := flag.Set("logtostderr", "true"); err != nil {
		klog.Exitf("set logtostderr: %v", err)
	}
	flag.Parse()

	if err := cfg.Validate(); err != nil {
		klog.Errorf("invalid configuration: %v", err)
		os.Exit(2)
	}
	if err := os.MkdirAll(cfg.Root, 0o700); err != nil {
		klog.Exitf("create %s: %v", cfg.Root, err)
	}

	d := controlplanestorage.New(cfg, controlplanestorage.Deps{
		FS:      controlplanestorage.HostFS{},
		Run:     blockdev.Exec,
		Loops:   controlplanestorage.HostLoops(loopdev.New()),
		Mounter: mount.New(""),
	})
	klog.Infof("%s %s serving node %s from %s, reserve %d%%, claims from namespace %s",
		controlplanestorage.DriverName, version, cfg.NodeID, cfg.Root, cfg.ReservePercent, cfg.AllowedNamespace)

	server := csicommon.NewNonBlockingGRPCServer()
	server.Start(*endpoint, d.Identity(), d.Controller(), d.Node())
	server.Wait()
}
