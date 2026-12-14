// SPDX-FileCopyrightText: 2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

/*
Copyright (c) Arm Limited and Contributors.
Copyright (c) Simplyblock GmbH

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"flag"
	"os"

	"k8s.io/klog"

	"github.com/simplyblock/csi-driver/internal/config"
	"github.com/simplyblock/csi-driver/internal/driver"
)

const (
	driverName    = "csi.simplyblock.io"
	driverVersion = "0.1.0"
)

var conf = config.Config{
	DriverVersion: driverVersion,
}

func init() {
	flag.StringVar(&conf.DriverName, "drivername", driverName, "Name of the driver")
	flag.StringVar(&conf.Endpoint, "endpoint", "unix://tmp/spdkcsi.sock", "CSI endpoint")
	flag.StringVar(&conf.NodeID, "nodeid", "", "node id")
	flag.BoolVar(&conf.IsControllerServer, "controller", false, "Start controller server")
	flag.BoolVar(&conf.IsNodeServer, "node", false, "Start node server")
	flag.Int64Var(&conf.MaxAttachedVolumesPerWorker, "max-attached-volumes-per-worker", 0,
		"How many simplyblock volumes one worker may have attached at a time (0: no limit)")

	flag.BoolVar(&conf.LinkEnabled, "link", false,
		"Dial the operator and hold the connection open, so it can query this pod's storage state")
	flag.StringVar(&conf.LinkHubAddress, "link-hub-address", "",
		"The operator's link endpoint, host:port")
	flag.StringVar(&conf.LinkCAFile, "link-ca-file", "",
		"CA bundle signing the operator's link certificate, re-read on every attempt; empty dials plaintext")
	flag.StringVar(&conf.LinkCertFile, "link-cert-file", "",
		"Client certificate presented to an operator that requires mutual TLS on the link")
	flag.StringVar(&conf.LinkKeyFile, "link-key-file", "",
		"Key of the client certificate given by --link-cert-file")
	flag.StringVar(&conf.LinkServerName, "link-server-name", "",
		"Name to verify against the operator's link certificate, when it differs from the address dialled")
	flag.StringVar(&conf.LinkTokenFile, "link-token-file",
		"/var/run/secrets/simplyblock.io/link/token",
		"Projected ServiceAccount token presented to the operator; must carry the audience it expects")
	flag.BoolVar(&conf.SiteLinkEnabled, "site-link", false,
		"Link a controller plugin to its site's fleet agent, the site end of a stretched cluster's site link")
	flag.StringVar(&conf.SiteLinkAddress, "site-link-address",
		"simplyblock-site-link.open-cluster-management-agent-addon.svc:9443", "The site's fleet agent, host:port")
	flag.StringVar(&conf.SiteLinkNamespace, "site-link-namespace", "open-cluster-management-agent-addon",
		"The fleet agent's namespace, where it publishes the CA it serves with")
	flag.StringVar(&conf.SiteLinkTokenFile, "site-link-token-file",
		"/var/run/secrets/simplyblock.io/site-link/token",
		"Projected ServiceAccount token presented to the site's fleet agent, with the site link's audience")
	flag.StringVar(&conf.PodUID, "pod-uid", os.Getenv("POD_UID"),
		"This pod's UID (downward API), so a restart supersedes the previous link session")
	flag.StringVar(&conf.PodName, "pod-name", os.Getenv("POD_NAME"),
		"This pod's name (downward API), which identifies a controller plugin on the link")
	flag.BoolVar(&conf.LeaderElection, "leader-election", false,
		"Run the controller plugin's own background work on the replica holding a Lease, "+
			"for a controller with more than one replica")
	flag.StringVar(&conf.LeaderElectionNamespace, "leader-election-namespace", os.Getenv("POD_NAMESPACE"),
		"Namespace of the controller plugin's Lease, normally its own (downward API)")

	klog.InitFlags(nil)
	if err := flag.Set("logtostderr", "true"); err != nil {
		klog.Exitf("failed to set logtostderr flag: %v", err)
	}
	flag.Parse()
}

func main() {
	klog.Infof("Starting SPDK-CSI driver: %v version: %v", conf.DriverName, driverVersion)

	driver.Run(&conf)

	os.Exit(0)
}
