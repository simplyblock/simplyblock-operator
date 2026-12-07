// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A cluster entry carrying cluster_ca: a remote cluster whose management API
// is signed by a private CA, which the driver trusts for that cluster alone.
package clusters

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplyblock/atlas/lvol"
)

// privateAPI is a TLS management API that counts the requests it serves, and
// the PEM of the certificate that signs it.
func privateAPI(t *testing.T) (*httptest.Server, *atomic.Int32, string) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

// otherCA signed nothing the tests serve; every httptest server shares one
// certificate, so a wrong CA has to be made.
func otherCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: "other-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func secretWithCA(t *testing.T, endpoint, ca string) string {
	t.Helper()
	payload, err := json.Marshal(Info{Clusters: []Config{{
		ClusterID: "test-cluster", ClusterEndpoint: endpoint, ClusterSecret: "s", ClusterCA: ca,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return writeTempFile(t, string(payload))
}

var testHandle = lvol.VolumeHandle("11111111-1111-1111-1111-111111111111:" +
	"22222222-2222-2222-2222-222222222222:33333333-3333-3333-3333-333333333333")

// reachBoth dials the endpoint through both of the package's clients and
// returns how many requests reached it.
func reachBoth(t *testing.T, hits *atomic.Int32) int32 {
	t.Helper()
	c, err := Client(context.Background(), "test-cluster", "")
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	_, _ = c.ListStoragePools(context.Background())
	r, err := ReplicationClient(context.Background(), "test-cluster")
	if err != nil {
		t.Fatalf("ReplicationClient: %v", err)
	}
	_, _ = r.GetVolumeReplicationRelationship(context.Background(), testHandle)
	return hits.Load()
}

// With TLS to the local control plane off, a private-CA cluster is reached
// over its cluster_ca, where the system store alone would refuse it.
func TestAClusterCAIsTrustedForItsCluster(t *testing.T) {
	srv, hits, ca := privateAPI(t)
	t.Setenv("SPDKCSI_SECRET", secretWithCA(t, srv.URL, ca))
	t.Setenv("SPDKCSI_API_TOKEN_PATH", "")
	t.Setenv("SB_TLS_CONNECT", "")

	if got := reachBoth(t, hits); got != 2 {
		t.Errorf("requests reaching the private-CA endpoint = %d, want 2 (one per client)", got)
	}
}

// With mTLS to the local control plane on, a private-CA cluster still uses
// only its cluster_ca: the local CA and client certificate files need not
// exist, because they are for the local control plane.
func TestAClusterCAReplacesTheLocalTLSSettings(t *testing.T) {
	srv, hits, ca := privateAPI(t)
	t.Setenv("SPDKCSI_SECRET", secretWithCA(t, srv.URL, ca))
	t.Setenv("SPDKCSI_API_TOKEN_PATH", "")
	t.Setenv("SB_TLS_CONNECT", "authenticated")
	t.Setenv("SB_TLS_CERTIFICATE_AUTHORITY", "/nonexistent/ca.crt")
	t.Setenv("SB_TLS_CERTIFICATE", "/nonexistent/tls.crt")
	t.Setenv("SB_TLS_KEY", "/nonexistent/tls.key")

	if got := reachBoth(t, hits); got != 2 {
		t.Errorf("requests reaching the private-CA endpoint = %d, want 2 (one per client)", got)
	}
}

// cluster_ca is the only trust for its cluster: a CA that did not sign the
// endpoint is refused even where the local CA setting would accept it.
func TestAClusterCAOfAnotherCAIsRefused(t *testing.T) {
	srv, hits, serverCert := privateAPI(t)
	t.Setenv("SPDKCSI_SECRET", secretWithCA(t, srv.URL, otherCA(t)))
	t.Setenv("SPDKCSI_API_TOKEN_PATH", "")
	t.Setenv("SB_TLS_CONNECT", "anonymous")
	t.Setenv("SB_TLS_CERTIFICATE_AUTHORITY", writeTempFile(t, serverCert))

	if got := reachBoth(t, hits); got != 0 {
		t.Errorf("requests reaching the endpoint = %d, want 0", got)
	}
}
