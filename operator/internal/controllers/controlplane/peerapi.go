// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The peer API: the management API published to the control plane of another
// site, for replication between two sites that each run their own control
// plane.
//
// Three things make it usable without an administrator handing material
// between the sites. The Service publishes the API and status.peerAPI.endpoint
// reports where the other site reaches it. The serving certificate names that
// address, so the other site's handshake verifies. Under mutual TLS, the API
// accepts client certificates signed by the CA of every peer a ReplicationPair
// names, read from the "ca.crt" of the pair's credentials Secret, so the other
// site's control plane can present its own certificate. A client certificate
// authenticates the connection only: every request is still authorized by its
// bearer token, so trusting a peer's CA admits no caller on its own.
//
// It lives beside the install because the Service, the certificate, and the
// management API's Deployment are all objects the install writes.

package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=replicationpairs,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete

const (
	// PeerServiceName is the Service that publishes the management API to
	// another site.
	PeerServiceName = "simplyblock-webappapi-peer"

	// PeerTrustSecret holds the CA bundle the management API verifies client
	// certificates against while a peer is named: its own CA and every peer's.
	PeerTrustSecret = "simplyblock-webappapi-peer-trust"

	peerTrustVolumeName = "peer-trust"
	peerTrustMountPath  = "/etc/simplyblock/peer-trust"

	// peerTrustHashAnnotation carries a digest of the bundle on the management
	// API's pod template. The API loads its CA file once, at start, so a changed
	// bundle reaches it only through a new pod.
	peerTrustHashAnnotation = "storage.simplyblock.io/peer-trust-hash"
)

func peerAPISpec(cp *simplyblockv1alpha2.ControlPlane) *simplyblockv1alpha2.ControlPlanePeerAPI {
	if cp.Spec.Source.Local == nil {
		return nil
	}
	return cp.Spec.Source.Local.PeerAPI
}

// peerAPIService is the Service publishing the management API to another
// site, or nil when the control plane publishes none.
func peerAPIService(cp *simplyblockv1alpha2.ControlPlane) *corev1.Service {
	peer := peerAPISpec(cp)
	if peer == nil {
		return nil
	}
	svcType := corev1.ServiceTypeLoadBalancer
	if peer.PeerExposure() == simplyblockv1alpha2.ControlPlanePeerExposureNodePort {
		svcType = corev1.ServiceTypeNodePort
	}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: PeerServiceName, Namespace: cp.Namespace},
		Spec: corev1.ServiceSpec{
			Type:     svcType,
			Selector: map[string]string{appLabel: ComponentWebAPI},
			Ports: []corev1.ServicePort{
				{Name: "api", Port: peer.PeerPort(), TargetPort: intstrFromInt(webAPIPort)},
			},
		},
	}
}

// peerAddress is the host and port another site connects to, read from the
// advertised address first and from the live Service second. An empty host or
// port is one not known yet, and the message says what makes it known.
func peerAddress(cp *simplyblockv1alpha2.ControlPlane, svc *corev1.Service) (host, port, message string) {
	peer := peerAPISpec(cp)
	if adv := peer.AdvertisedAddress; adv != "" {
		if h, p, err := net.SplitHostPort(adv); err == nil {
			return h, p, ""
		}
		host = adv
	}
	nodePort := peer.PeerExposure() == simplyblockv1alpha2.ControlPlanePeerExposureNodePort
	if host == "" && svc != nil && !nodePort {
		for _, in := range svc.Status.LoadBalancer.Ingress {
			if in.IP != "" {
				host = in.IP
				break
			}
			if in.Hostname != "" {
				host = in.Hostname
				break
			}
		}
	}
	if host == "" {
		return "", "", fmt.Sprintf("Service %s has no load-balancer address yet. "+
			"Install a load-balancer implementation, or set spec.source.local.peerAPI.advertisedAddress "+
			"to the address the other site reaches this cluster on.", PeerServiceName)
	}
	if !nodePort {
		return host, strconv.Itoa(int(peer.PeerPort())), ""
	}
	if svc != nil && len(svc.Spec.Ports) > 0 && svc.Spec.Ports[0].NodePort != 0 {
		return host, strconv.Itoa(int(svc.Spec.Ports[0].NodePort)), ""
	}
	return host, "", fmt.Sprintf("Service %s has no node port assigned yet.", PeerServiceName)
}

// peerAPIStatus is status.peerAPI: the endpoint the other site calls, or why
// there is none yet. Nil when the control plane publishes no peer API.
func peerAPIStatus(cp *simplyblockv1alpha2.ControlPlane, svc *corev1.Service) *simplyblockv1alpha2.ControlPlanePeerAPIStatus {
	if peerAPISpec(cp) == nil {
		return nil
	}
	host, port, message := peerAddress(cp, svc)
	if message != "" {
		return &simplyblockv1alpha2.ControlPlanePeerAPIStatus{Message: message}
	}
	return &simplyblockv1alpha2.ControlPlanePeerAPIStatus{
		Endpoint: servingScheme(cp) + "://" + net.JoinHostPort(host, port),
	}
}

// livePeerService reads the peer Service as the cluster holds it, with the
// address and node port only the cluster assigns. Nil when it does not exist.
func (r *ControlPlaneReconciler) livePeerService(ctx context.Context, namespace string) (*corev1.Service, error) {
	var svc corev1.Service
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: PeerServiceName}, &svc)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &svc, nil
}

// namePeerAddress adds the peer hosts to the serving Certificate among
// objects, so the other site's handshake verifies the name it dialed. An
// address the load balancer has not assigned yet is added on the pass after it
// is.
func (r *ControlPlaneReconciler) namePeerAddress(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, objects []client.Object,
) error {
	if peerAPISpec(cp) == nil || !cp.Spec.Source.Local.ServesTLS() {
		return nil
	}
	svc, err := r.livePeerService(ctx, cp.Namespace)
	if err != nil {
		return err
	}
	hosts := peerHosts(cp, svc)
	for _, obj := range objects {
		cert, ok := obj.(*unstructured.Unstructured)
		if !ok || cert.GetKind() != "Certificate" || cert.GetName() != ComponentWebAPI {
			continue
		}
		for _, host := range hosts {
			field := "dnsNames"
			if net.ParseIP(host) != nil {
				field = "ipAddresses"
			}
			names, _, _ := unstructured.NestedSlice(cert.Object, "spec", field)
			if slices.Contains(names, any(host)) {
				continue
			}
			if err := unstructured.SetNestedSlice(cert.Object, append(names, host), "spec", field); err != nil {
				return err
			}
		}
	}
	return nil
}

// peerHosts is every host the other site may dial: the advertised one and the
// load balancer's, which stays reachable inside a network that does not go
// through the advertised address.
func peerHosts(cp *simplyblockv1alpha2.ControlPlane, svc *corev1.Service) []string {
	var hosts []string
	if adv := peerAPISpec(cp).AdvertisedAddress; adv != "" {
		if h, _, err := net.SplitHostPort(adv); err == nil {
			hosts = append(hosts, h)
		} else {
			hosts = append(hosts, adv)
		}
	}
	if svc != nil {
		for _, in := range svc.Status.LoadBalancer.Ingress {
			for _, h := range []string{in.IP, in.Hostname} {
				if h != "" && !slices.Contains(hosts, h) {
					hosts = append(hosts, h)
				}
			}
		}
	}
	return hosts
}

// peerCAs is the distinct CA certificates of every peer a ReplicationPair
// names, in a stable order. A pair whose Secret is missing or carries no
// "ca.crt" contributes nothing: its peer is reached in plaintext or verified
// against the system trust store, and presents no certificate this API needs to
// verify.
func (r *ControlPlaneReconciler) peerCAs(ctx context.Context) ([]string, error) {
	var pairs simplyblockv1alpha1.ReplicationPairList
	if err := r.List(ctx, &pairs); err != nil {
		return nil, fmt.Errorf("list ReplicationPairs: %w", err)
	}
	var cas []string
	for _, pair := range pairs.Items {
		if pair.Spec.Peer == nil || pair.Spec.Peer.CredentialsSecretRef == "" {
			continue
		}
		var secret corev1.Secret
		key := client.ObjectKey{Namespace: pair.Namespace, Name: pair.Spec.Peer.CredentialsSecretRef}
		if err := r.Get(ctx, key, &secret); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("read Secret %s: %w", key, err)
		}
		ca := strings.TrimSpace(string(secret.Data["ca.crt"]))
		if ca != "" && !slices.Contains(cas, ca) {
			cas = append(cas, ca)
		}
	}
	slices.Sort(cas)
	return cas, nil
}

// peerTrust is the CA bundle the management API verifies client certificates
// against: its own CA, then every peer's that differs from it. Nil without
// mutual TLS, without a peer, or before cert-manager has issued the API's own
// certificate, whose CA the bundle cannot leave out.
func (r *ControlPlaneReconciler) peerTrust(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (bundle []byte, peers int, err error) {
	if !cp.Spec.Source.Local.RequiresClientCertificate() {
		return nil, 0, nil
	}
	cas, err := r.peerCAs(ctx)
	if err != nil || len(cas) == 0 {
		return nil, 0, err
	}
	var serving corev1.Secret
	err = r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: ServingCertSecret}, &serving)
	if apierrors.IsNotFound(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	own := strings.TrimSpace(string(serving.Data["ca.crt"]))
	if own == "" {
		return nil, 0, nil
	}
	parts := []string{own}
	for _, ca := range cas {
		if ca != own {
			parts = append(parts, ca)
		}
	}
	return []byte(strings.Join(parts, "\n") + "\n"), len(parts) - 1, nil
}

// peerAPIReport is status.peerAPI as the cluster holds it now.
func (r *ControlPlaneReconciler) peerAPIReport(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (*simplyblockv1alpha2.ControlPlanePeerAPIStatus, error) {
	if peerAPISpec(cp) == nil {
		return nil, nil
	}
	svc, err := r.livePeerService(ctx, cp.Namespace)
	if err != nil {
		return nil, err
	}
	report := peerAPIStatus(cp, svc)
	n, err := r.trustedPeerCAs(ctx, cp)
	if err != nil {
		return nil, err
	}
	report.TrustedPeerCAs = int32(n)
	return report, nil
}

// trustedPeerCAs is status.peerAPI.trustedPeerCAs.
func (r *ControlPlaneReconciler) trustedPeerCAs(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) (int, error) {
	_, n, err := r.peerTrust(ctx, cp)
	return n, err
}

// trustPeers adds the peer trust bundle to objects and points the management
// API at it. Without a bundle it adds nothing, and the API keeps verifying
// clients against its own CA alone.
func (r *ControlPlaneReconciler) trustPeers(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, objects []client.Object,
) ([]client.Object, error) {
	bundle, _, err := r.peerTrust(ctx, cp)
	if err != nil || bundle == nil {
		return objects, err
	}
	sum := sha256.Sum256(bundle)
	hash := hex.EncodeToString(sum[:8])
	for _, obj := range objects {
		d, ok := obj.(*appsv1.Deployment)
		if !ok || d.Name != ComponentWebAPI {
			continue
		}
		mountPeerTrust(d, hash)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: PeerTrustSecret, Namespace: cp.Namespace},
		Data:       map[string][]byte{"ca.crt": bundle},
	}
	return append([]client.Object{secret}, objects...), nil
}

// mountPeerTrust mounts the bundle into the management API, names it as the CA
// file the API verifies clients against, and stamps the template with its hash.
func mountPeerTrust(d *appsv1.Deployment, hash string) {
	spec := &d.Spec.Template.Spec
	spec.Volumes = append(spec.Volumes, corev1.Volume{
		Name: peerTrustVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: PeerTrustSecret},
		},
	})
	// The Deployment runs the API's container alone.
	for i := range spec.Containers {
		c := &spec.Containers[i]
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name: peerTrustVolumeName, MountPath: peerTrustMountPath, ReadOnly: true,
		})
		c.Env = append(c.Env, corev1.EnvVar{
			Name: "SB_TLS_CERTIFICATE_AUTHORITY", Value: peerTrustMountPath + "/ca.crt",
		})
	}
	annotations := make(map[string]string, len(d.Spec.Template.Annotations)+1)
	for k, v := range d.Spec.Template.Annotations {
		annotations[k] = v
	}
	annotations[peerTrustHashAnnotation] = hash
	d.Spec.Template.Annotations = annotations
}

// removePeerObjects deletes the peer Service once the control plane publishes
// no peer API, and the trust bundle once no peer needs it, each only when this
// control plane created it. A pod still mounting
// the bundle is rolled by the same pass, whose template no longer names it.
func (r *ControlPlaneReconciler) removePeerObjects(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, objects []client.Object,
) error {
	var remove []client.Object
	if peerAPISpec(cp) == nil {
		remove = append(remove, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: PeerServiceName, Namespace: cp.Namespace}})
	}
	if !slices.ContainsFunc(objects, func(o client.Object) bool {
		_, ok := o.(*corev1.Secret)
		return ok && o.GetName() == PeerTrustSecret
	}) {
		remove = append(remove, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: PeerTrustSecret, Namespace: cp.Namespace}})
	}
	for _, obj := range remove {
		// Only what this control plane created: an admin who published the
		// API by hand under the same name, before peerAPI existed, keeps it.
		err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", obj.GetName(), err)
		}
		if !metav1.IsControlledBy(obj, cp) {
			continue
		}
		if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s: %w", obj.GetName(), err)
		}
	}
	return nil
}
