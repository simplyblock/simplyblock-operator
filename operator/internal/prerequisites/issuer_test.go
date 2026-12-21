// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the cert-manager issuer chain the operator applies when no chart
// created it.

package prerequisites

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var (
	clusterIssuerGVK = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "ClusterIssuer"}
	certificateGVK   = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
)

func get(t *testing.T, c client.Client, gvk schema.GroupVersionKind, ns, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		return nil
	}
	return u
}

func certManagerController(ns string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "cert-manager", Namespace: ns,
		Labels: map[string]string{"app.kubernetes.io/name": "cert-manager", "app.kubernetes.io/component": "controller"},
	}}
}

// On a cluster with no issuer chain, all four objects are created, the CA
// Certificate in the namespace cert-manager runs in.
func TestIssuerChainIsCreatedWhereMissing(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("security")).Build()
	if err := EnsureCertManagerIssuerChain(context.Background(), c, "simplyblock", CAChain{}); err != nil {
		t.Fatalf("EnsureCertManagerIssuerChain: %v", err)
	}
	if get(t, c, clusterIssuerGVK, "", SelfSignedIssuerName) == nil {
		t.Error("the self-signed ClusterIssuer was not created")
	}
	if get(t, c, certificateGVK, "security", caCertificateName) == nil {
		t.Error("the CA Certificate was not created in cert-manager's namespace")
	}
	if get(t, c, clusterIssuerGVK, "", CAIssuerName) == nil {
		t.Error("the CA ClusterIssuer was not created")
	}
	if b := get(t, c, certificateGVK, "simplyblock", caBundleCertificateName); b == nil {
		t.Error("the CA bundle Certificate was not created in the control plane's namespace")
	} else if s, _, _ := unstructured.NestedString(b.Object, "spec", "secretName"); s != "simplyblock-ca-bundle-tls" {
		t.Errorf("CA bundle secretName = %q, want simplyblock-ca-bundle-tls, which the driver mounts", s)
	}
}

// A ClusterIssuer reads its CA Secret from cert-manager's cluster resource
// namespace, so an explicit --cluster-resource-namespace wins over the
// controller's own namespace.
func TestCACertificateFollowsClusterResourceNamespace(t *testing.T) {
	d := certManagerController("security")
	d.Spec.Template.Spec.Containers = []corev1.Container{{
		Name: "cert-manager-controller",
		Args: []string{"--v=2", "--cluster-resource-namespace=pki"},
	}}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(d).Build()
	if err := EnsureCertManagerIssuerChain(context.Background(), c, "simplyblock", CAChain{}); err != nil {
		t.Fatalf("EnsureCertManagerIssuerChain: %v", err)
	}
	if get(t, c, certificateGVK, "pki", caCertificateName) == nil {
		t.Error("the CA Certificate was not created in the cluster resource namespace")
	}
}

// The chart's default, $(POD_NAMESPACE), means the controller's own namespace.
func TestPodNamespaceReferenceMeansControllerNamespace(t *testing.T) {
	d := certManagerController("certmanager")
	d.Spec.Template.Spec.Containers = []corev1.Container{{
		Name: "cert-manager-controller",
		Args: []string{"--cluster-resource-namespace=$(POD_NAMESPACE)"},
	}}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(d).Build()
	if err := EnsureCertManagerIssuerChain(context.Background(), c, "simplyblock", CAChain{}); err != nil {
		t.Fatalf("EnsureCertManagerIssuerChain: %v", err)
	}
	if get(t, c, certificateGVK, "certmanager", caCertificateName) == nil {
		t.Error("the CA Certificate was not created in the controller's namespace")
	}
}

// An existing CA ClusterIssuer is someone else's chain, chart or customer, and
// is left alone; only the CA bundle in this namespace is ensured.
func TestAnExistingCAIssuerIsLeftAlone(t *testing.T) {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(clusterIssuerGVK)
	existing.SetName(CAIssuerName)
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(existing).Build()
	if err := EnsureCertManagerIssuerChain(context.Background(), c, "simplyblock", CAChain{}); err != nil {
		t.Fatalf("EnsureCertManagerIssuerChain: %v", err)
	}
	if get(t, c, clusterIssuerGVK, "", SelfSignedIssuerName) != nil {
		t.Error("a self-signed ClusterIssuer was created beside an existing chain")
	}
	if get(t, c, certificateGVK, "simplyblock", caBundleCertificateName) == nil {
		t.Error("the CA bundle Certificate was not ensured")
	}
}

// Under the chart, the CA is minted from the issuer the chart's values name,
// the root is created only when asked, and nothing namespaced is applied.
func TestCAChainUsesTheConfiguredRootIssuer(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("certmanager")).Build()
	chain := CAChain{RootIssuer: "customer-root", CreateRoot: false}
	if err := EnsureCAChain(context.Background(), c, chain); err != nil {
		t.Fatalf("EnsureCAChain: %v", err)
	}
	ca := get(t, c, certificateGVK, "certmanager", caCertificateName)
	if ca == nil {
		t.Fatal("the CA Certificate was not created in cert-manager's namespace")
	}
	if n, _, _ := unstructured.NestedString(ca.Object, "spec", "issuerRef", "name"); n != "customer-root" {
		t.Errorf("CA issuerRef = %q, want customer-root", n)
	}
	if get(t, c, clusterIssuerGVK, "", "customer-root") != nil || get(t, c, clusterIssuerGVK, "", SelfSignedIssuerName) != nil {
		t.Error("a root ClusterIssuer was created although CreateRoot is false")
	}
	if get(t, c, clusterIssuerGVK, "", CAIssuerName) == nil {
		t.Error("the CA ClusterIssuer was not created")
	}
	if get(t, c, certificateGVK, "simplyblock", operatorClientCertificateName) != nil {
		t.Error("EnsureCAChain applied a namespaced Certificate the chart owns")
	}
}

func selfSignedCAIssuer() *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"selfSigned": map[string]any{}}}}
	u.SetGroupVersionKind(clusterIssuerGVK)
	u.SetName(CAIssuerName)
	return u
}

// Regression: 2026-12-16-self-signed-ca-issuer: a self-signed ClusterIssuer
// made by hand under the CA issuer's name was taken for a chain somebody owns.
// Every certificate it signed was its own CA, the operator refused the
// management API's, and the ControlPlane waited for the API with nothing
// saying why. It is reported, and nothing is created beside it or changed.
func TestASelfSignedCAIssuerIsReported(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("cert-manager"), selfSignedCAIssuer()).Build()
	err := EnsureCertManagerIssuerChain(context.Background(), c, "simplyblock", CAChain{})
	if !errors.Is(err, ErrSelfSignedCAIssuer) {
		t.Fatalf("EnsureCertManagerIssuerChain = %v, want ErrSelfSignedCAIssuer", err)
	}
	// Deleting the issuer alone leaves the install at the same x509 error:
	// the operator still trusts the bundle the self-signed issuer signed.
	for _, secret := range []string{"simplyblock-ca-bundle-tls", "webhook-server-cert"} {
		if !strings.Contains(err.Error(), secret) {
			t.Errorf("the report does not name the Secret %s, which has to be deleted too", secret)
		}
	}
	issuer := get(t, c, clusterIssuerGVK, "", CAIssuerName)
	if _, still, _ := unstructured.NestedMap(issuer.Object, "spec", "selfSigned"); !still {
		t.Error("the issuer was changed; it is only reported")
	}
	if get(t, c, clusterIssuerGVK, "", SelfSignedIssuerName) != nil ||
		get(t, c, certificateGVK, "cert-manager", caCertificateName) != nil ||
		get(t, c, certificateGVK, "simplyblock", caBundleCertificateName) != nil {
		t.Error("part of a chain was created beside an issuer that cannot use it")
	}
}

// The ControlPlane reconcile builds the chain from the configured root, as
// the keeper does: with the default root, whichever of the two ran first
// decided who signs the CA.
func TestTheReconcileUsesTheConfiguredRoot(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("cert-manager")).Build()
	chain := CAChain{RootIssuer: "corporate-root", CreateRoot: false}
	if err := EnsureCertManagerIssuerChain(context.Background(), c, "simplyblock", chain); err != nil {
		t.Fatalf("EnsureCertManagerIssuerChain: %v", err)
	}
	ca := get(t, c, certificateGVK, "cert-manager", caCertificateName)
	if ca == nil {
		t.Fatal("the CA Certificate was not created")
	}
	if root, _, _ := unstructured.NestedString(ca.Object, "spec", "issuerRef", "name"); root != "corporate-root" {
		t.Errorf("the CA is signed by %q, want the configured root", root)
	}
	if get(t, c, clusterIssuerGVK, "", SelfSignedIssuerName) != nil {
		t.Error("the default self-signed root was created although the configured chain creates none")
	}
}

// Values that name the CA issuer itself as the root would have the CA
// Certificate signed by the issuer that reads it, which never issues.
func TestARootNamedAfterTheCAIssuerIsNotUsedAsTheRoot(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("cert-manager")).Build()
	if err := EnsureCAChain(context.Background(), c, CAChain{RootIssuer: CAIssuerName, CreateRoot: false}); err != nil {
		t.Fatalf("EnsureCAChain: %v", err)
	}
	ca := get(t, c, certificateGVK, "cert-manager", caCertificateName)
	if ca == nil {
		t.Fatal("the CA Certificate was not created")
	}
	if n, _, _ := unstructured.NestedString(ca.Object, "spec", "issuerRef", "name"); n != SelfSignedIssuerName {
		t.Errorf("CA issuerRef = %q, want %q", n, SelfSignedIssuerName)
	}
	if get(t, c, clusterIssuerGVK, "", SelfSignedIssuerName) == nil {
		t.Error("the operator's self-signed root was not created")
	}
}

// The keeper puts the chain back after it disappears, as on the Helm upgrade
// that drops the chart's copy of it.
func TestCAChainKeeperRecreatesADeletedChain(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("cert-manager")).Build()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k := &CAChainKeeper{Client: c, Chain: CAChain{RootIssuer: "selfsigned", CreateRoot: true}, Interval: 10 * time.Millisecond}
	go func() { _ = k.Start(ctx) }()

	waitFor := func(what string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for get(t, c, clusterIssuerGVK, "", CAIssuerName) == nil {
			if time.Now().After(deadline) {
				t.Fatalf("the CA ClusterIssuer was not %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor("created")
	if err := c.Delete(ctx, get(t, c, clusterIssuerGVK, "", CAIssuerName)); err != nil {
		t.Fatal(err)
	}
	waitFor("recreated")
}

// With a Namespace, the keeper issues the namespaced certificates there from
// the configured chain, in every profile. The chart renders none of them, so
// the keeper is what issues them where no ControlPlane controller does
// (managed and empty).
func TestCAChainKeeperIssuesTheNamespacedCertificates(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("cert-manager")).Build()
	k := &CAChainKeeper{Client: c, Chain: CAChain{RootIssuer: "customer-root"}, Namespace: "sb-system"}
	if err := k.ensure(context.Background()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	for _, name := range []string{caBundleCertificateName, operatorClientCertificateName, csiLinkServiceName} {
		cert := get(t, c, certificateGVK, "sb-system", name)
		if cert == nil {
			t.Errorf("Certificate %s was not issued in the operator's namespace", name)
			continue
		}
		if n, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name"); n != CAIssuerName {
			t.Errorf("Certificate %s issuerRef = %q, want %s", name, n, CAIssuerName)
		}
	}
	ca := get(t, c, certificateGVK, "cert-manager", caCertificateName)
	if ca == nil {
		t.Fatal("the CA Certificate was not created")
	}
	if n, _, _ := unstructured.NestedString(ca.Object, "spec", "issuerRef", "name"); n != "customer-root" {
		t.Errorf("CA issuerRef = %q, want the configured root customer-root", n)
	}
}

// Without a Namespace, the keeper keeps the cluster-scoped chain only.
func TestCAChainKeeperWithoutANamespaceIssuesNoNamespacedCertificate(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("cert-manager")).Build()
	k := &CAChainKeeper{Client: c, Chain: DefaultCAChain}
	if err := k.ensure(context.Background()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	var certs unstructured.UnstructuredList
	certs.SetGroupVersionKind(certificateGVK.GroupVersion().WithKind("CertificateList"))
	if err := c.List(context.Background(), &certs); err != nil {
		t.Fatal(err)
	}
	for _, cert := range certs.Items {
		if cert.GetName() != caCertificateName {
			t.Errorf("Certificate %s/%s was issued without a Namespace", cert.GetNamespace(), cert.GetName())
		}
	}
}

// The CA and every Certificate it signs request an ML-DSA key: a classical CA
// key would leave the whole chain signed with a classical algorithm.
func TestEveryChainCertificateRequestsAnMLDSAKey(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).
		WithObjects(certManagerController("cert-manager")).Build()
	k := &CAChainKeeper{Client: c, Chain: DefaultCAChain, Namespace: "sb-system"}
	if err := k.ensure(context.Background()); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	var certs unstructured.UnstructuredList
	certs.SetGroupVersionKind(certificateGVK.GroupVersion().WithKind("CertificateList"))
	if err := c.List(context.Background(), &certs); err != nil {
		t.Fatal(err)
	}
	if len(certs.Items) != 4 {
		t.Fatalf("%d Certificates issued, want the CA and three leaves", len(certs.Items))
	}
	for _, cert := range certs.Items {
		algorithm, _, _ := unstructured.NestedString(cert.Object, "spec", "privateKey", "algorithm")
		if algorithm != "MLDSA" {
			t.Errorf("Certificate %s/%s privateKey.algorithm = %q, want MLDSA",
				cert.GetNamespace(), cert.GetName(), algorithm)
		}
	}
}
