// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Every name the SimplyblockDriver's deployment uses, derived in one place.
//
// The derivation is `<object name>-csi-<component>`, and the chart writes the same
// strings literally, so a SimplyblockDriver named "simplyblock" lands on the
// objects a chart install left behind and adoption is a Get on each rather than
// a mapping table maintained against chart history. names_test.go is what holds
// the two sides together.
//
// Specified by operator/docs/designs/crd-redesign/design-simplyblockdriver.md
// §4.3.

package driver

import (
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// clusterRoleComponents are the six ClusterRole and ClusterRoleBinding pairs the
// plugins need: one for each plugin itself, and one per controller-plugin
// sidecar that talks to the API server.
var clusterRoleComponents = []string{
	nodeComponent, controllerComponent, "provisioner", "attacher", "resizer", "health-monitor",
}

// nodeComponent is the one component whose role binds the node plugin's account
// rather than the controller plugin's.
const nodeComponent = "node"

// csiAddonsComponent is not a clusterRoleComponents entry: CSIAddonsNode is a
// namespaced kind (helm-charts' csiaddons.openshift.io_csiaddonsnodes.yaml
// sets scope: Namespaced), so its sidecar gets a namespaced Role instead of a
// sixth ClusterRole, per rbac-hardening's preference for the narrowest scope
// that works. See rbac.go's csiAddonsRoleRules.
const csiAddonsComponent = "csi-addons"

// leaderElectionComponent is the namespaced Role every controller sidecar and
// the controller plugin hold their Leases through. It is one Role for all of
// them because each Lease is in the same namespace, under the same account,
// and with the same verbs.
const leaderElectionComponent = "leader-election"

// controllerComponent is the controller plugin's own role, separate from the
// sidecars that share its account, so a rule added for one is not granted to
// the other.
const controllerComponent = "controller"

// objectNames is the whole naming surface of one deployment.
type objectNames struct {
	prefix string

	nodeDaemonSet            string
	controllerStatefulSet    string
	nodeServiceAccount       string
	controllerServiceAccount string
	// mdsServiceAccount is the pNFS metadata server pod's, the only one the
	// operator lets link as the MDS kind.
	mdsServiceAccount string
	// mdsProxyServiceAccount is the mds-proxy's, which holds no permissions and
	// mounts no token: it exists so the proxy does not run as the metadata
	// server, whose account is created only with the first export.
	mdsProxyServiceAccount string
	configMap              string
	nodeServerConfigMap    string
	secret                 string
	secretV2               string
	snapshotClass          string

	// controllerClientSecret and nodeClientSecret name each plugin's TLS
	// client certificate, mounted by tls.go's tlsVolume. clientCertificates in
	// tls.go issues them through cert-manager; this chart's own
	// controlplane_certificates.yaml writes the same Secrets for an install the
	// chart still manages.
	controllerClientSecret string
	nodeClientSecret       string

	// csiDriver is spec.driverName rather than a derived string. It is the name
	// every PersistentVolume records in spec.csi.driver, so it is the cluster's
	// to know and not this object's to pick.
	csiDriver string

	// csiAddonsRole names the one namespaced Role the deployment applies. The
	// suffix matches clusterRole's, because the two are different kinds and
	// share no namespace.
	csiAddonsRole string

	// leaderElectionRole names the controller's Lease Role.
	leaderElectionRole string

	// The Service the snapshot-metadata sidecar is reached through, which
	// also names its serving Certificate, and the Secret that holds it.
	snapshotMetadataService string
	snapshotMetadataSecret  string
}

// ControllerServiceAccountName is the service account the CSI controller of d
// runs as, in d's namespace. The operator-managed-fields webhook admits it as
// the `csi` writer.
func ControllerServiceAccountName(d *simplyblockv1alpha2.SimplyblockDriver) string {
	return names(d).controllerServiceAccount
}

func names(d *simplyblockv1alpha2.SimplyblockDriver) objectNames {
	p := d.Name + "-csi-"
	return objectNames{
		prefix:                   p,
		nodeDaemonSet:            p + "node",
		controllerStatefulSet:    p + "controller",
		nodeServiceAccount:       p + "node-sa",
		controllerServiceAccount: p + "controller-sa",
		mdsServiceAccount:        p + "mds-sa",
		mdsProxyServiceAccount:   p + "mds-proxy-sa",
		configMap:                p + "cm",
		nodeServerConfigMap:      p + "nodeservercm",
		secret:                   p + "secret",
		secretV2:                 p + "secret-v2",
		snapshotClass:            p + "snapshotclass",
		controllerClientSecret:   p + "controller-client-tls",
		nodeClientSecret:         p + "node-client-tls",
		csiDriver:                driverName(d),
		csiAddonsRole:            p + csiAddonsComponent + "-role",
		leaderElectionRole:       p + leaderElectionComponent + "-role",
		snapshotMetadataService:  p + snapshotMetadataComponent,
		snapshotMetadataSecret:   p + snapshotMetadataComponent + "-tls",
	}
}

func (n objectNames) clusterRole(component string) string {
	return n.prefix + component + "-role"
}

func (n objectNames) clusterRoleBinding(component string) string {
	return n.prefix + component + "-binding"
}

// roleBinding names a namespaced binding; the suffix matches
// clusterRoleBinding's, because the two are different kinds.
func (n objectNames) roleBinding(component string) string {
	return n.prefix + component + "-binding"
}

// driverName is spec.driverName with the CRD's default applied, so that code
// reading it does not have to care whether admission had a chance to default it.
func driverName(d *simplyblockv1alpha2.SimplyblockDriver) string {
	if d.Spec.DriverName != "" {
		return d.Spec.DriverName
	}
	return DefaultDriverName
}

// DriverName is the CSI driver name d registers, with the CRD's default
// applied: the provisioner of every StorageClass this driver serves.
func DriverName(d *simplyblockv1alpha2.SimplyblockDriver) string {
	return driverName(d)
}

// DefaultDriverName is the CRD's default for spec.driverName, and the name the
// chart registers under.
const DefaultDriverName = "csi.simplyblock.io"
