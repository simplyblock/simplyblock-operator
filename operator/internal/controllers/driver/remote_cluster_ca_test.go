// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Remote storage clusters whose management API is signed by a private CA,
// named by spec.remoteClusters[].caBundleSecretRef.

package driver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// privateManagementAPI is managementAPI served over TLS. httptest signs it with
// a certificate no system store trusts, and returns that certificate's PEM.
func privateManagementAPI(t *testing.T, secret string) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") != secret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	return srv, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

// unrelatedCA is a self-signed CA that signed nothing the tests serve. Every
// httptest TLS server shares one certificate, so a wrong CA must be made.
func unrelatedCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(7),
		Subject:               pkix.Name{CommonName: "unrelated-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// caSecret is the Secret eu-ca, holding bundle under key.
func caSecret(key, bundle string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: "eu-ca"},
		Data:       map[string][]byte{key: []byte(bundle)},
	}
}

// withCA names the Secret eu-ca as the last item's CA bundle.
func withCA(d *simplyblockv1alpha2.SimplyblockDriver) *simplyblockv1alpha2.SimplyblockDriver {
	last := &d.Spec.RemoteClusters[len(d.Spec.RemoteClusters)-1]
	last.CABundleSecretRef = &corev1.LocalObjectReference{Name: "eu-ca"}
	return d
}

// A private CA named on the item lets the probe verify the endpoint, and the
// bundle is written into the entry so the CSI driver verifies it the same way.
func TestAPrivateCAEndpointIsConnectedAndItsCAIsWritten(t *testing.T) {
	eu, bundle := privateManagementAPI(t, "eu-secret")
	d := withCA(withRemote(testDriver("simplyblock"), euClusterID, eu.URL, "eu-creds"))

	c, _ := reconcileRemote(t, d, credentialsSecret("eu-creds", "eu-secret"), caSecret("ca.crt", bundle))

	got := readDriver(t, c, d)
	if s := remoteState(got, euClusterID); s != simplyblockv1alpha2.RemoteStorageClusterConnected {
		t.Errorf("state = %q (%+v), want Connected", s, got.Status.RemoteClusters)
	}
	if e := readCSIEntries(t, c)[euClusterID]; e.ClusterCA != bundle {
		t.Errorf("entry cluster_ca = %q, want the bundle", e.ClusterCA)
	}
}

// The bundle replaces every other trust: a CA that did not sign the endpoint
// leaves it unverified.
func TestACABundleOfAnotherCAIsNotTrusted(t *testing.T) {
	eu, _ := privateManagementAPI(t, "eu-secret")
	d := withCA(withRemote(testDriver("simplyblock"), euClusterID, eu.URL, "eu-creds"))

	c, _ := reconcileRemote(t, d, credentialsSecret("eu-creds", "eu-secret"), caSecret("ca.crt", unrelatedCA(t)))

	got := readDriver(t, c, d)
	if s := remoteState(got, euClusterID); s != simplyblockv1alpha2.RemoteStorageClusterUnreachable {
		t.Errorf("state = %q, want Unreachable", s)
	}
}

// A missing CA Secret, or one with no certificate under ca.crt, is
// CredentialsMissing and writes no entry.
func TestAnUnusableCABundleWritesNoEntry(t *testing.T) {
	for name, objs := range map[string][]*corev1.Secret{
		"missing Secret": nil,
		"missing key":    {caSecret("other", "x")},
		"no certificate": {caSecret("ca.crt", "not a pem")},
	} {
		t.Run(name, func(t *testing.T) {
			eu, _ := privateManagementAPI(t, "eu-secret")
			d := withCA(withRemote(testDriver("simplyblock"), euClusterID, eu.URL, "eu-creds"))
			seed := []*corev1.Secret{credentialsSecret("eu-creds", "eu-secret"), csiSecretWith()}
			seed = append(seed, objs...)
			var clientObjs []client.Object
			for _, s := range seed {
				clientObjs = append(clientObjs, s)
			}

			c, rec := reconcileRemote(t, d, clientObjs...)

			if _, ok := readCSIEntries(t, c)[euClusterID]; ok {
				t.Errorf("an entry was written with an unusable CA bundle")
			}
			if s := remoteState(readDriver(t, c, d), euClusterID); s != simplyblockv1alpha2.RemoteStorageClusterCredentialsMissing {
				t.Errorf("state = %q, want CredentialsMissing", s)
			}
			if evs := strings.Join(drainEvents(rec), "\n"); !strings.Contains(evs, "RemoteClusterCredentialsMissing") {
				t.Errorf("events = %q, want RemoteClusterCredentialsMissing", evs)
			}
		})
	}
}

// A change to the CA Secret reconciles the drivers that name it.
func TestACABundleSecretEventReachesItsDriver(t *testing.T) {
	d := withCA(withRemote(testDriver("simplyblock"), euClusterID, "https://eu.example.com", "eu-creds"))
	c := fake.NewClientBuilder().WithScheme(reconcilerScheme(t)).WithObjects(d).Build()
	r := &SimplyblockDriverReconciler{Images: testResolver(t), Client: c}

	reqs := r.driversReferencingSecret(context.Background(), caSecret("ca.crt", ""))
	if len(reqs) != 1 || reqs[0].Name != d.Name {
		t.Errorf("requests = %v, want the driver", reqs)
	}
}

// The state volume of a private-CA cluster is managed over the same bundle.
func TestTheStateVolumeOfAPrivateCAClusterTrustsItsBundle(t *testing.T) {
	eu, bundle := privateManagementAPI(t, "remote-secret")
	d := withCA(withRemote(testDriver("simplyblock"), euClusterID, eu.URL, "eu-creds"))
	c := fake.NewClientBuilder().WithScheme(reconcilerScheme(t)).
		WithObjects(d, credentialsSecret("eu-creds", "remote-secret"), caSecret("ca.crt", bundle)).Build()

	api, err := StateVolumeAPI(c, localVolumeAPI{})(context.Background(), euClusterID)
	if err != nil {
		t.Fatalf("StateVolumeAPI: %v", err)
	}
	if _, err := api.ListVolumes(context.Background(), euClusterID, "922d8ed3-b95f-4a91-9037-5c80aba8b499"); err != nil {
		t.Fatalf("ListVolumes: %v", err)
	}
}

// The mds-proxy's listener ports of a private-CA cluster are asked over the
// cluster_ca its entry carries, as the CSI driver dials it.
func TestTheListenerPortsOfAPrivateCAClusterTrustItsBundle(t *testing.T) {
	var tokens []string
	srv := httptest.NewTLSServer(storageNodesHandler(&tokens, []int{4432}))
	t.Cleanup(srv.Close)
	bundle := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	payload, err := json.Marshal(map[string]any{"clusters": []map[string]any{{
		"cluster_id": remoteClusterID, "cluster_endpoint": srv.URL, "cluster_secret": "eu-secret",
		"cluster_ca": bundle,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	creds := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: "simplyblock-csi-secret-v2"},
		Data:       map[string][]byte{"secret.json": payload},
	}

	c := reconcileDriver(t, withMDS(testDriver("simplyblock")), creds)

	if got := publishedPorts(t, c); got != "4432\n" {
		t.Errorf("ports = %q, want 4432 from the private-CA control plane", got)
	}
}

// The status message names what is wrong with the CA bundle Secret: a missing
// Secret or key is not reported as a bundle with no certificate.
func TestAnUnusableCABundleSaysWhatIsWrong(t *testing.T) {
	for name, tc := range map[string]struct {
		objs []client.Object
		want string
	}{
		"missing Secret": {nil, "Secret eu-ca does not exist"},
		"missing key":    {[]client.Object{caSecret("other", "x")}, "Secret eu-ca has no ca.crt key"},
		"no certificate": {[]client.Object{caSecret("ca.crt", "not a pem")}, "no PEM certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			eu, _ := privateManagementAPI(t, "eu-secret")
			d := withCA(withRemote(testDriver("simplyblock"), euClusterID, eu.URL, "eu-creds"))
			objs := append([]client.Object{credentialsSecret("eu-creds", "eu-secret")}, tc.objs...)

			c, _ := reconcileRemote(t, d, objs...)

			for _, s := range readDriver(t, c, d).Status.RemoteClusters {
				if s.ClusterID != euClusterID {
					continue
				}
				if !strings.Contains(s.Message, tc.want) {
					t.Errorf("message = %q, want it to say %q", s.Message, tc.want)
				}
				if tc.want != "no PEM certificate" && strings.Contains(s.Message, "no PEM certificate") {
					t.Errorf("message = %q, reports the %s case as a bundle with no certificate", s.Message, name)
				}
			}
		})
	}
}
