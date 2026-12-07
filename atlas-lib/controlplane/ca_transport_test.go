// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the CA-pinned transport a private-CA control plane is reached over.
package controlplane

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func selfSignedCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestParseCABundleRefusesABundleWithNoCertificate(t *testing.T) {
	for name, bundle := range map[string][]byte{
		"empty":       nil,
		"not PEM":     []byte("not a pem"),
		"broken cert": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")}),
	} {
		if _, err := ParseCABundle(bundle); !errors.Is(err, ErrInvalidCABundle) {
			t.Errorf("%s: err = %v, want ErrInvalidCABundle", name, err)
		}
	}
	if _, err := ParseCABundle(append(selfSignedCA(t), selfSignedCA(t)...)); err != nil {
		t.Errorf("two certificates: %v", err)
	}
}

func TestCATransportTrustsOnlyItsBundle(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	serverCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	for name, tc := range map[string]struct {
		bundle []byte
		ok     bool
	}{"its CA": {serverCA, true}, "another CA": {selfSignedCA(t), false}} {
		rt, err := CATransport(tc.bundle)
		if err != nil {
			t.Fatalf("%s: CATransport: %v", name, err)
		}
		resp, err := (&http.Client{Transport: rt}).Get(srv.URL)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want success %v", name, err, tc.ok)
		}
	}
}
