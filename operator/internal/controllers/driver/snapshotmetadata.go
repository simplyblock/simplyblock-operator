// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Changed block tracking for backup tools: the external-snapshot-metadata
// sidecar on the controller plugin, the Service and serving certificate it is
// reached through, the RBAC it and its clients need, and the cluster-scoped
// SnapshotMetadataService object that tells a backup tool where the sidecar
// is and which CA signed it.
//
// A backup tool reads a VolumeSnapshot's allocated or changed blocks from the
// sidecar over TLS. The sidecar authenticates the tool's audience-scoped
// token, checks that it may read the snapshots, and passes the request on to
// the plugin's CSI SnapshotMetadata service on the controller socket.

package driver

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	// snapshotMetadataComponent names the sidecar's Service, Certificate,
	// ClusterRole, and binding. snapshotMetadataClientComponent names the
	// ClusterRole a backup tool's account is bound to.
	snapshotMetadataComponent       = "snapshot-metadata"
	snapshotMetadataClientComponent = "snapshot-metadata-client"

	snapshotMetadataContainer = "csi-snapshot-metadata"

	// snapshotMetadataPort is where the sidecar serves gRPC, its own default,
	// and snapshotMetadataServicePort is what the Service and the published
	// address expose, the port upstream's examples use.
	snapshotMetadataPort        int32 = 50051
	snapshotMetadataServicePort int32 = 6443

	// snapshotMetadataHTTPEndpoint moves the sidecar's health and metrics
	// server off its default :8080, which the health monitor's container
	// declares in the same pod.
	snapshotMetadataHTTPEndpoint = ":8082"

	snapshotMetadataVolumeName = "snapshot-metadata-tls"
	snapshotMetadataCertDir    = "/etc/snapshot-metadata/tls"

	reasonSnapshotMetadataCRDMissing         = "SnapshotMetadataCRDMissing"
	reasonSnapshotMetadataCertManagerMissing = "SnapshotMetadataCertManagerMissing"
)

var (
	snapshotMetadataServiceGVK = schema.GroupVersionKind{
		Group: "cbt.storage.k8s.io", Version: "v1beta1", Kind: "SnapshotMetadataService",
	}
	certificateGVK = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
)

// snapshotMetadataEnabled reports whether the deployment serves changed block
// tracking. The field defaults to false: the sidecar is useless without the
// cbt.storage.k8s.io CRD, which few clusters install.
func snapshotMetadataEnabled(d *simplyblockv1alpha2.SimplyblockDriver) bool {
	return d.Spec.EnableSnapshotMetadata != nil && *d.Spec.EnableSnapshotMetadata
}

// snapshotMetadataAddress is the sidecar's address as backup tools dial it,
// and the host its serving certificate is issued for.
func snapshotMetadataAddress(d *simplyblockv1alpha2.SimplyblockDriver) string {
	return names(d).snapshotMetadataService + "." + d.Namespace + ".svc:" +
		strconv.Itoa(int(snapshotMetadataServicePort))
}

func snapshotMetadataSidecar(d *simplyblockv1alpha2.SimplyblockDriver, image string) corev1.Container {
	return corev1.Container{
		Name:            snapshotMetadataContainer,
		Image:           image,
		ImagePullPolicy: pullPolicy(d),
		Args: []string{
			verbosity,
			"--csi-address=" + controllerSocketPath,
			"--port=" + strconv.Itoa(int(snapshotMetadataPort)),
			"--tls-cert=" + snapshotMetadataCertDir + "/tls.crt",
			"--tls-key=" + snapshotMetadataCertDir + "/tls.key",
			// The audience a backup tool requests its token for. The
			// SnapshotMetadataService object publishes the same value.
			"--audience=" + driverName(d),
			"--http-endpoint=" + snapshotMetadataHTTPEndpoint,
		},
		Ports: []corev1.ContainerPort{
			{ContainerPort: snapshotMetadataPort, Name: "snapshot-meta", Protocol: corev1.ProtocolTCP},
		},
		Resources: d.Spec.ControllerResources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "socket-dir", MountPath: socketDir},
			{Name: snapshotMetadataVolumeName, MountPath: snapshotMetadataCertDir, ReadOnly: true},
		},
	}
}

func snapshotMetadataVolume(d *simplyblockv1alpha2.SimplyblockDriver) corev1.Volume {
	return corev1.Volume{
		Name: snapshotMetadataVolumeName,
		VolumeSource: corev1.VolumeSource{
			// Optional, so that the controller pod starts while the
			// certificate is not issued yet, or never is: only the sidecar
			// waits for it.
			Secret: &corev1.SecretVolumeSource{SecretName: names(d).snapshotMetadataSecret, Optional: ptr.To(true)},
		},
	}
}

// snapshotMetadataSet is what desired applies when the feature is on: the
// Service, then the RBAC, roles before the binding. The Certificate is
// applied by reconcileSnapshotMetadata, which tolerates a cluster without
// cert-manager.
func snapshotMetadataSet(d *simplyblockv1alpha2.SimplyblockDriver) []client.Object {
	return []client.Object{
		snapshotMetadataService(d),
		snapshotMetadataRunnerRole(d),
		snapshotMetadataClientRole(d),
		snapshotMetadataBinding(d),
	}
}

func snapshotMetadataService(d *simplyblockv1alpha2.SimplyblockDriver) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: names(d).snapshotMetadataService, Namespace: d.Namespace},
		Spec: corev1.ServiceSpec{
			// The controller StatefulSet's pod label. Every replica runs the
			// sidecar, and any of them can answer.
			Selector: map[string]string{"app": "csi-controller"},
			Ports: []corev1.ServicePort{{
				Name:       "grpc",
				Port:       snapshotMetadataServicePort,
				TargetPort: intstr.FromInt32(snapshotMetadataPort),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
}

// snapshotMetadataCertificate issues the sidecar's serving certificate from
// the CA issuer the control plane's certificates come from. The Secret's
// ca.crt is what the SnapshotMetadataService object publishes.
func snapshotMetadataCertificate(d *simplyblockv1alpha2.SimplyblockDriver) *unstructured.Unstructured {
	n := names(d)
	svc := n.snapshotMetadataService
	u := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"secretName": n.snapshotMetadataSecret,
			"dnsNames": []any{
				svc,
				svc + "." + d.Namespace,
				svc + "." + d.Namespace + ".svc",
				svc + "." + d.Namespace + ".svc.cluster.local",
			},
			"issuerRef":  map[string]any{"kind": "ClusterIssuer", "name": utils.CertManagerClusterIssuerName},
			"usages":     []any{"digital signature", "server auth"},
			"privateKey": utils.CertificatePrivateKey(),
		},
	}}
	u.SetGroupVersionKind(certificateGVK)
	u.SetName(svc)
	u.SetNamespace(d.Namespace)
	return u
}

var (
	snapshotGroups = []string{"snapshot.storage.k8s.io"}
	cbtGroups      = []string{"cbt.storage.k8s.io"}
	snapshotKinds  = []string{"volumesnapshots", "volumesnapshotcontents"}
)

// snapshotMetadataRunnerRole is upstream's external-snapshot-metadata-runner,
// narrowed to reads on SnapshotMetadataService: the operator writes that
// object, and the sidecar only looks up its own. TokenReview and
// SubjectAccessReview are how it authenticates and authorizes each caller.
func snapshotMetadataRunnerRole(d *simplyblockv1alpha2.SimplyblockDriver) *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: names(d).clusterRole(snapshotMetadataComponent)},
		Rules: []rbacv1.PolicyRule{
			rule([]string{"authentication.k8s.io"}, []string{"tokenreviews"}, "create"),
			rule([]string{"authorization.k8s.io"}, []string{"subjectaccessreviews"}, "create"),
			rule(cbtGroups, []string{"snapshotmetadataservices"}, "get", "list", "watch"),
			rule(snapshotGroups, snapshotKinds, "get", "list"),
		},
	}
}

// snapshotMetadataClientRole is what a backup tool's account needs to find
// the sidecar and name the snapshots it asks about, upstream's
// external-snapshot-metadata-client-runner. Nothing here binds it: the
// backup tool's installation does. A tool that mints its own audience-scoped
// tokens also needs create on serviceaccounts/token for its account, which is
// its own installation's to grant.
func snapshotMetadataClientRole(d *simplyblockv1alpha2.SimplyblockDriver) *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: names(d).clusterRole(snapshotMetadataClientComponent)},
		Rules: []rbacv1.PolicyRule{
			rule(cbtGroups, []string{"snapshotmetadataservices"}, "get", "list"),
			rule(snapshotGroups, snapshotKinds, "get", "list", "watch"),
		},
	}
}

func snapshotMetadataBinding(d *simplyblockv1alpha2.SimplyblockDriver) *rbacv1.ClusterRoleBinding {
	n := names(d)
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: n.clusterRoleBinding(snapshotMetadataComponent)},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      n.controllerServiceAccount,
			Namespace: d.Namespace,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     n.clusterRole(snapshotMetadataComponent),
		},
	}
}

// snapshotMetadataServiceObject is the SnapshotMetadataService a backup tool
// looks up by the CSI driver's name. caCert is the CA that signed the
// sidecar's certificate, base64-encoded as the CRD's byte format requires.
func snapshotMetadataServiceObject(d *simplyblockv1alpha2.SimplyblockDriver, ca []byte) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"address":  snapshotMetadataAddress(d),
			"caCert":   base64.StdEncoding.EncodeToString(ca),
			"audience": driverName(d),
			// The control plane computes a delta from the base snapshot
			// itself, so a backup tool has to keep it until the next backup.
			// A CRD older than external-snapshot-metadata v1.2.0 lacks the
			// field, and the API server drops it with a warning.
			"requireBaseSnapshotForDelta": true,
		},
	}}
	u.SetGroupVersionKind(snapshotMetadataServiceGVK)
	u.SetName(driverName(d))
	return u
}

// reconcileSnapshotMetadata publishes the SnapshotMetadataService once
// cert-manager has issued the sidecar's certificate, or removes everything
// the feature applied once it is turned off. Until the certificate is issued
// there is no CA to publish, and the next resync tries again.
//
// A cluster that serves no cert-manager or no cbt.storage.k8s.io CRD is
// reported in an event rather than failing the reconcile: the rest of the
// driver runs, but no backup tool can reach the sidecar.
func (r *SimplyblockDriverReconciler) reconcileSnapshotMetadata(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) error {
	if !snapshotMetadataEnabled(d) {
		return r.pruneSnapshotMetadata(ctx, d)
	}

	if err := r.applyOwned(ctx, d, snapshotMetadataCertificate(d)); err != nil {
		if meta.IsNoMatchError(err) {
			r.event(d, corev1.EventTypeWarning, reasonSnapshotMetadataCertManagerMissing,
				"the cluster serves no cert-manager.io/v1 Certificate, so the snapshot-metadata sidecar "+
					"has no serving certificate: install cert-manager")
			return nil
		}
		return err
	}

	n := names(d)
	var secret corev1.Secret
	key := client.ObjectKey{Namespace: d.Namespace, Name: n.snapshotMetadataSecret}
	if err := r.Get(ctx, key, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read Secret %s: %w", key.Name, err)
	}
	ca := secret.Data["ca.crt"]
	if len(ca) == 0 {
		return nil
	}

	if err := r.applyOwned(ctx, d, snapshotMetadataServiceObject(d, ca)); err != nil {
		if meta.IsNoMatchError(err) {
			r.event(d, corev1.EventTypeWarning, reasonSnapshotMetadataCRDMissing,
				"the cluster serves no cbt.storage.k8s.io/v1beta1 SnapshotMetadataService, so backup "+
					"tools cannot find the snapshot-metadata sidecar: install the external-snapshot-metadata CRD")
			return nil
		}
		return err
	}
	return nil
}

// pruneSnapshotMetadata removes what the feature applied. desired stops
// applying it, but an apply never deletes, and left behind the
// SnapshotMetadataService sends backup tools to a sidecar that no longer runs.
func (r *SimplyblockDriverReconciler) pruneSnapshotMetadata(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) error {
	n := names(d)
	if err := r.deleteOwned(ctx, d, &corev1.Service{}, n.snapshotMetadataService); err != nil {
		return err
	}
	certificate := &unstructured.Unstructured{}
	certificate.SetGroupVersionKind(certificateGVK)
	if err := r.deleteOwned(ctx, d, certificate, n.snapshotMetadataService); err != nil && !meta.IsNoMatchError(err) {
		return err
	}
	for _, obj := range snapshotMetadataClusterScoped(d) {
		if err := r.deleteMarked(ctx, obj); err != nil {
			return err
		}
	}
	return nil
}

// snapshotMetadataClusterScoped is the feature's cluster-scoped half, which
// the garbage collector does not remove: the finalizer and the prune do.
func snapshotMetadataClusterScoped(d *simplyblockv1alpha2.SimplyblockDriver) []client.Object {
	return []client.Object{
		snapshotMetadataServiceObject(d, nil),
		snapshotMetadataBinding(d),
		snapshotMetadataRunnerRole(d),
		snapshotMetadataClientRole(d),
	}
}

// deleteMarked deletes a cluster-scoped object if this controller's label is
// on it. An object that is absent, or of a kind the cluster does not serve,
// has nothing to delete.
func (r *SimplyblockDriverReconciler) deleteMarked(ctx context.Context, obj client.Object) error {
	kind := fmt.Sprintf("%T %s", obj, obj.GetName())
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", kind, err)
	}
	if !mayDelete(obj) {
		return nil
	}
	if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s: %w", kind, err)
	}
	return nil
}
