// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package config holds the CSI driver's parsed command-line configuration. It
// is a leaf: the flags are bound in cmd/, and every other package reads the
// struct without reaching back for anything else.
package config

// Config stores parsed command line parameters
type Config struct {
	DriverName    string
	DriverVersion string
	Endpoint      string
	NodeID        string

	IsControllerServer bool
	IsNodeServer       bool

	// MaxAttachedVolumesPerWorker is how many volumes the node plugin lets the
	// scheduler place on its worker at a time. Zero is no limit.
	MaxAttachedVolumesPerWorker int64

	// Link to the operator. The driver dials out and holds the connection, and the
	// operator issues its RPCs back down it. Disabled by default, since the driver
	// serves CSI whether or not it is linked.
	LinkEnabled bool
	// LinkHubAddress is the operator's link endpoint, `host:port`.
	LinkHubAddress string
	// LinkCAFile signs the operator's serving certificate. Empty dials
	// plaintext.
	LinkCAFile string
	// LinkCertFile and LinkKeyFile are the client keypair presented to an
	// operator that requires mutual TLS. Both or neither.
	LinkCertFile string
	LinkKeyFile  string
	// LinkServerName overrides the name verified against that certificate.
	LinkServerName string
	// LinkTokenFile is the projected ServiceAccount token presented to the
	// operator. It must be projected with the audience the operator expects.
	LinkTokenFile string

	// SiteLinkEnabled links a controller plugin to its site's fleet agent too,
	// on a member of a stretched cluster.
	SiteLinkEnabled bool
	// SiteLinkAddress is the site's fleet agent, `host:port`.
	SiteLinkAddress string
	// SiteLinkNamespace is the agent's namespace, where it publishes its CA.
	SiteLinkNamespace string
	// SiteLinkTokenFile is the projected token with the site link's audience.
	SiteLinkTokenFile string

	// PodUID identifies this process lifetime to the operator, so a restarted
	// pod supersedes the session its predecessor left behind. From the
	// downward API (metadata.uid).
	PodUID string
	// PodName is this pod's name, which is how a controller plugin is
	// identified on the link (a node plugin is identified by NodeID).
	PodName string

	// LeaderElection holds the work the controller plugin starts by itself,
	// the consistency-group label watcher, behind a Lease, so that of several
	// controller replicas one does it. The CSI calls need no lease here: the
	// sidecars elect their own leader and call only their own pod's plugin.
	LeaderElection bool
	// LeaderElectionNamespace is where that Lease lives, the pod's own
	// namespace (downward API, POD_NAMESPACE).
	LeaderElectionNamespace string
}
