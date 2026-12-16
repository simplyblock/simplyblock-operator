// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The transport for a control plane whose certificate a private CA signs: a
// remote cluster declared with its own CA bundle. The operator and the CSI
// driver both reach such a cluster, so the bundle is parsed in one place.
package controlplane

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
)

// ErrInvalidCABundle is what ParseCABundle returns for a bundle with no
// certificate.
var ErrInvalidCABundle = errors.New("invalid CA bundle: no PEM certificate")

// ParseCABundle returns the certificate pool of a PEM bundle.
func ParseCABundle(bundle []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		return nil, ErrInvalidCABundle
	}
	return pool, nil
}

// CATransport is a transport that verifies the server against bundle alone,
// not the system store, and presents no client certificate.
func CATransport(bundle []byte) (http.RoundTripper, error) {
	pool, err := ParseCABundle(bundle)
	if err != nil {
		return nil, err
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	// TLS 1.2 floor: the endpoint is user-supplied and may sit behind a TLS 1.2-only
	// proxy. TLS 1.3 and post-quantum key exchange are still negotiated when offered.
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return t, nil
}
