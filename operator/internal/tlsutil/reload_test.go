// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether a client built once follows the mounted TLS files when they change.

package tlsutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// servingIdentity is a self-signed certificate for the management API's Service
// name, and its PEM, which is also the CA that verifies it.
func servingIdentity(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "simplyblock-webappapi"},
		DNSNames:              []string{"simplyblock-webappapi.simplyblock.svc"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func serve(t *testing.T, cert tls.Certificate) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func reach(c *http.Client, url string) error {
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Regression: 2026-12-16-self-signed-ca-issuer: the operator read the CA once
// and kept that client for the life of the process, so after the certificates
// were reissued from another CA it refused the management API until it was
// restarted.
func TestABuiltClientFollowsAReplacedCA(t *testing.T) {
	oldCert, oldCA := servingIdentity(t)
	newCert, newCA := servingIdentity(t)
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caPath, oldCA, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := BuildWebAPIClient("simplyblock", caPath, "", "")
	if err != nil {
		t.Fatal(err)
	}
	before, after := serve(t, oldCert), serve(t, newCert)
	if err := reach(c, before.URL); err != nil {
		t.Fatalf("the original certificate is refused: %v", err)
	}
	if err := reach(c, after.URL); err == nil {
		t.Fatal("a certificate the mounted CA did not sign was accepted")
	}

	if err := os.WriteFile(caPath, newCA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reach(c, after.URL); err != nil {
		t.Errorf("the replaced CA is not used: %v", err)
	}
}

// The pair of the reread: while the file is missing or half-written, the CA
// read last still verifies the control plane.
func TestABuiltClientKeepsItsCAWhileTheFileIsUnreadable(t *testing.T) {
	cert, ca := servingIdentity(t)
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caPath, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := BuildWebAPIClient("simplyblock", caPath, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(caPath); err != nil {
		t.Fatal(err)
	}
	if err := reach(c, serve(t, cert).URL); err != nil {
		t.Errorf("no CA while the file is gone: %v", err)
	}
}
