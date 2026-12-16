// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of the peer API: the Service that publishes the management API to
// another site, the endpoint reported for it, the names its certificate
// carries, and the peer certificate authorities the API accepts client
// certificates from.

package controlplane

import (
	"context"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	ownCA   = "-----BEGIN CERTIFICATE-----\nOWN\n-----END CERTIFICATE-----\n"
	peerCA1 = "-----BEGIN CERTIFICATE-----\nPEER1\n-----END CERTIFICATE-----\n"
	peerCA2 = "-----BEGIN CERTIFICATE-----\nPEER2\n-----END CERTIFICATE-----\n"
)

func peeredControlPlane(peer simplyblockv1alpha2.ControlPlanePeerAPI) *simplyblockv1alpha2.ControlPlane {
	cp := localControlPlane()
	cp.Spec.Source.Local.PeerAPI = &peer
	return cp
}

func plaintext(cp *simplyblockv1alpha2.ControlPlane) *simplyblockv1alpha2.ControlPlane {
	cp.Spec.Source.Local.TLS = simplyblockv1alpha2.ControlPlaneTLS{
		EnableTLS: ptr.To(false), EnableMutualTLS: ptr.To(false),
	}
	return cp
}

func loadBalancerAt(ip, hostname string) *corev1.Service {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: PeerServiceName, Namespace: testNamespace},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Name: "api", Port: 15000}},
		},
	}
	if ip != "" || hostname != "" {
		svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip, Hostname: hostname}}
	}
	return svc
}

func TestNoPeerAPIPublishesNothing(t *testing.T) {
	if svc := peerAPIService(localControlPlane()); svc != nil {
		t.Errorf("a control plane without peerAPI got Service %s", svc.Name)
	}
	if st := peerAPIStatus(localControlPlane(), nil); st != nil {
		t.Errorf("a control plane without peerAPI reports %+v", st)
	}
}

func TestThePeerServicePublishesTheManagementAPI(t *testing.T) {
	svc := peerAPIService(peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{}))
	if svc == nil {
		t.Fatal("no Service for a control plane with peerAPI")
	}
	if svc.Name != PeerServiceName || svc.Namespace != testNamespace {
		t.Errorf("Service %s/%s, want %s/%s", svc.Namespace, svc.Name, testNamespace, PeerServiceName)
	}
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		t.Errorf("type %s, want LoadBalancer by default", svc.Spec.Type)
	}
	if got := svc.Spec.Selector[appLabel]; got != ComponentWebAPI {
		t.Errorf("selector %v does not pick the management API", svc.Spec.Selector)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 15000 ||
		svc.Spec.Ports[0].TargetPort.IntValue() != webAPIPort {
		t.Errorf("ports %+v, want 15000 to the API's port %d", svc.Spec.Ports, webAPIPort)
	}

	np := peerAPIService(peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{
		Expose: simplyblockv1alpha2.ControlPlanePeerExposureNodePort, AdvertisedAddress: "site-a.example.com",
	}))
	if np.Spec.Type != corev1.ServiceTypeNodePort {
		t.Errorf("type %s, want NodePort", np.Spec.Type)
	}
}

func TestThePeerEndpointIsTheLoadBalancersAddress(t *testing.T) {
	cp := peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{})
	st := peerAPIStatus(cp, loadBalancerAt("203.0.113.7", ""))
	if st == nil || st.Endpoint != "https://203.0.113.7:15000" || st.Message != "" {
		t.Errorf("status %+v, want endpoint https://203.0.113.7:15000 and no message", st)
	}

	st = peerAPIStatus(plaintext(cp), loadBalancerAt("", "lb-1.elb.example.com"))
	if st == nil || st.Endpoint != "http://lb-1.elb.example.com:15000" {
		t.Errorf("endpoint %q, want the plaintext scheme and the load balancer's hostname", st.Endpoint)
	}
}

func TestThePeerEndpointWaitsForAnAddressAndSaysWhatToDo(t *testing.T) {
	cp := peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{})
	for name, svc := range map[string]*corev1.Service{
		"no Service yet":          nil,
		"no address assigned yet": loadBalancerAt("", ""),
	} {
		st := peerAPIStatus(cp, svc)
		if st == nil || st.Endpoint != "" {
			t.Errorf("%s: status %+v, want no endpoint", name, st)
			continue
		}
		if !strings.Contains(st.Message, "advertisedAddress") {
			t.Errorf("%s: message %q does not name the field that fixes it", name, st.Message)
		}
	}
}

func TestAnAdvertisedAddressWins(t *testing.T) {
	cp := peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{AdvertisedAddress: "dr.site-a.example.com"})
	if st := peerAPIStatus(cp, loadBalancerAt("10.0.0.9", "")); st.Endpoint != "https://dr.site-a.example.com:15000" {
		t.Errorf("endpoint %q, want the advertised host on the published port", st.Endpoint)
	}

	cp = peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{AdvertisedAddress: "198.51.100.4:443"})
	if st := peerAPIStatus(cp, nil); st.Endpoint != "https://198.51.100.4:443" {
		t.Errorf("endpoint %q, want the advertised host and port as given", st.Endpoint)
	}

	cp = peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{
		Expose: simplyblockv1alpha2.ControlPlanePeerExposureNodePort, AdvertisedAddress: "192.0.2.10",
	})
	svc := &corev1.Service{Spec: corev1.ServiceSpec{
		Type: corev1.ServiceTypeNodePort, Ports: []corev1.ServicePort{{Port: 15000, NodePort: 31234}},
	}}
	if st := peerAPIStatus(cp, svc); st.Endpoint != "https://192.0.2.10:31234" {
		t.Errorf("endpoint %q, want the advertised host on the assigned node port", st.Endpoint)
	}
}

func TestTheCertificateNamesThePeerAddress(t *testing.T) {
	cp := peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{AdvertisedAddress: "dr.site-a.example.com:443"})
	c := newClient(t, cp, loadBalancerAt("203.0.113.7", ""))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	if err := r.applyEverything(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	cert := &unstructured.Unstructured{}
	cert.SetAPIVersion("cert-manager.io/v1")
	cert.SetKind("Certificate")
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: ComponentWebAPI}, cert); err != nil {
		t.Fatalf("read the serving Certificate: %v", err)
	}
	dns, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	ips, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "ipAddresses")
	if !slices.Contains(dns, "dr.site-a.example.com") {
		t.Errorf("dnsNames %v lack the advertised host: the other site's handshake fails on the name", dns)
	}
	if !slices.Contains(dns, ComponentWebAPI) {
		t.Errorf("dnsNames %v lost the in-cluster names", dns)
	}
	if !slices.Contains(ips, "203.0.113.7") {
		t.Errorf("ipAddresses %v lack the load balancer's address", ips)
	}
}

func TestRemovingPeerAPIRemovesTheService(t *testing.T) {
	cp := localControlPlane()
	cp.UID = "cp-uid"
	ours := loadBalancerAt("203.0.113.7", "")
	ours.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "storage.simplyblock.io/v1alpha2", Kind: "ControlPlane", Name: cp.Name, UID: cp.UID,
		Controller: ptr.To(true),
	}}
	c := newClient(t, cp, ours)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	if err := r.applyEverything(context.Background(), cp, tasksHold{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	err := c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: PeerServiceName}, &corev1.Service{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("the peer Service is still there after peerAPI was removed (err %v)", err)
	}
}

// Regression: an admin who published the API by hand, under the same name,
// before peerAPI existed keeps that Service: the operator removes only what
// it created (bed run 20261216-0713, the hand-made Service deleted every pass).
func TestAPeerServiceTheOperatorDidNotCreateIsLeftAlone(t *testing.T) {
	cp := localControlPlane()
	cp.UID = "cp-uid"
	for _, name := range []string{PeerServiceName, PeerTrustSecret} {
		var obj client.Object = loadBalancerAt("10.70.2.21", "")
		if name == PeerTrustSecret {
			obj = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}}
		}
		c := newClient(t, cp, obj)
		r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
		if err := r.applyEverything(context.Background(), cp, tasksHold{}); err != nil {
			t.Fatalf("apply: %v", err)
		}
		fresh := obj.DeepCopyObject().(client.Object)
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, fresh); err != nil {
			t.Errorf("%s, which the operator did not create, was deleted (err %v)", name, err)
		}
	}
}

func peerPair(ns, name, secret string) *simplyblockv1alpha1.ReplicationPair {
	return &simplyblockv1alpha1.ReplicationPair{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: simplyblockv1alpha1.ReplicationPairSpec{
			SourceCluster: "local", TargetCluster: "remote",
			Peer: &simplyblockv1alpha1.ReplicationPeer{Endpoint: "https://198.51.100.4:15000", CredentialsSecretRef: secret},
		},
	}
}

func peerSecret(ns, name, ca string) *corev1.Secret {
	data := map[string][]byte{"secret": []byte("s")}
	if ca != "" {
		data["ca.crt"] = []byte(ca)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Data: data}
}

func servingSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: ServingCertSecret},
		Data:       map[string][]byte{"ca.crt": []byte(ownCA), "tls.crt": []byte("c"), "tls.key": []byte("k")},
	}
}

func webAPIContainer(t *testing.T, c client.Client) (*appsv1.Deployment, *corev1.Container) {
	t.Helper()
	var d appsv1.Deployment
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: ComponentWebAPI}, &d); err != nil {
		t.Fatalf("read the management API: %v", err)
	}
	return &d, &d.Spec.Template.Spec.Containers[0]
}

func envValue(c *corev1.Container, name string) string {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

func TestTheAPITrustsEveryPeerCAAndItsOwn(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	c := newClient(t, cp, servingSecret(),
		peerPair("apps", "to-b", "peer-b"), peerSecret("apps", "peer-b", peerCA1),
		peerPair("other", "to-b-again", "peer-b2"), peerSecret("other", "peer-b2", peerCA1),
		peerPair("apps", "to-c", "peer-c"), peerSecret("apps", "peer-c", peerCA2),
		peerPair("apps", "no-ca", "peer-plain"), peerSecret("apps", "peer-plain", ""),
	)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	if err := r.applyEverything(ctx, cp, tasksHold{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	var trust corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: PeerTrustSecret}, &trust); err != nil {
		t.Fatalf("read the trust bundle: %v", err)
	}
	bundle := string(trust.Data["ca.crt"])
	for name, ca := range map[string]string{"own": ownCA, "peer 1": peerCA1, "peer 2": peerCA2} {
		if strings.Count(bundle, ca) != 1 {
			t.Errorf("the bundle holds the %s CA %d times, want once:\n%s", name, strings.Count(bundle, ca), bundle)
		}
	}

	d, container := webAPIContainer(t, c)
	if got := envValue(container, "SB_TLS_CERTIFICATE_AUTHORITY"); got != peerTrustMountPath+"/ca.crt" {
		t.Errorf("SB_TLS_CERTIFICATE_AUTHORITY = %q, want the bundle's path", got)
	}
	if !slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == peerTrustMountPath }) {
		t.Errorf("the bundle is not mounted at %s", peerTrustMountPath)
	}
	first := d.Spec.Template.Annotations[peerTrustHashAnnotation]
	if first == "" {
		t.Fatal("the pod template carries no hash of the bundle, so a new peer CA never reaches the running API")
	}
	if n, err := r.trustedPeerCAs(ctx, cp); err != nil || n != 2 {
		t.Errorf("trustedPeerCAs = %d, %v, want 2", n, err)
	}

	if err := c.Delete(ctx, peerPair("apps", "to-c", "peer-c")); err != nil {
		t.Fatal(err)
	}
	if err := r.applyEverything(ctx, cp, tasksHold{}); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if d, _ := webAPIContainer(t, c); d.Spec.Template.Annotations[peerTrustHashAnnotation] == first {
		t.Error("the hash did not change when a peer went away")
	}
}

func TestNoPeerTrustWithoutPeersOrWithoutMutualTLS(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		cp      *simplyblockv1alpha2.ControlPlane
		objects []client.Object
	}{
		"no pair names a peer": {cp: localControlPlane()},
		"mutual TLS off": {
			cp:      plaintext(localControlPlane()),
			objects: []client.Object{peerPair("apps", "to-b", "peer-b"), peerSecret("apps", "peer-b", peerCA1)},
		},
	} {
		c := newClient(t, append([]client.Object{tc.cp, servingSecret()}, tc.objects...)...)
		r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
		if err := r.applyEverything(ctx, tc.cp, tasksHold{}); err != nil {
			t.Fatalf("%s: apply: %v", name, err)
		}
		err := c.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: PeerTrustSecret}, &corev1.Secret{})
		if !apierrors.IsNotFound(err) {
			t.Errorf("%s: a trust bundle exists (err %v)", name, err)
		}
		if _, container := webAPIContainer(t, c); envValue(container, "SB_TLS_CERTIFICATE_AUTHORITY") != "" {
			t.Errorf("%s: the API was pointed at a bundle", name)
		}
	}
}

func TestTheStatusReportsTheEndpointAndTheTrustedPeers(t *testing.T) {
	ctx := context.Background()
	cp := peeredControlPlane(simplyblockv1alpha2.ControlPlanePeerAPI{})
	c := newClient(t, cp, servingSecret(), loadBalancerAt("203.0.113.7", ""),
		peerPair("apps", "to-b", "peer-b"), peerSecret("apps", "peer-b", peerCA1))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}

	report, err := r.peerAPIReport(ctx, cp)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if report == nil || report.Endpoint != "https://203.0.113.7:15000" || report.TrustedPeerCAs != 1 {
		t.Errorf("report %+v, want the load balancer's endpoint and one trusted peer CA", report)
	}

	if report, _ := r.peerAPIReport(ctx, localControlPlane()); report != nil {
		t.Errorf("a control plane without peerAPI reports %+v", report)
	}
}
