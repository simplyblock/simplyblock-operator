// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package tlsutil holds TLS plumbing shared by other internal packages. It is
// a leaf package — keep it free of imports from utils or webapi to avoid
// creating an import cycle.
package tlsutil

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// ServiceCABundlePath is where the operator pod mounts the CA bundle that
// signs the in-cluster simplyblock service serving certificates. Overridable
// for tests.
var ServiceCABundlePath = "/etc/simplyblock/tls/ca.crt"

// ServiceClientCertificatePath is where the operator pod mounts its client
// certificate for mutually authenticated TLS to the simplyblock webapp.
// Overridable for tests.
var ServiceClientCertificatePath = "/etc/simplyblock/tls/tls.crt"

// ServiceClientKeyPath is where the operator pod mounts its client private key
// for mutually authenticated TLS to the simplyblock webapp. Overridable for
// tests.
var ServiceClientKeyPath = "/etc/simplyblock/tls/tls.key"

// OperatorNamespacePath holds the path the in-pod service-account namespace
// is mounted at. Overridable for tests.
var OperatorNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// BuildStorageNodeSetAPIClient returns an *http.Client that trusts the CA at
// caPath, pins ServerName to the DNS name of the storage-node API Service
// serviceName in the given namespace, and optionally presents the client certificate pair at
// certPath/keyPath when both paths are provided. This lets the operator dial
// a pod/host IP directly while still passing hostname verification against
// the service-ca-issued cert, whose SAN is the service DNS name. Timeout is
// short (3s) since this is used for reachability probes.
func BuildStorageNodeSetAPIClient(serviceName, namespace, caPath, certPath, keyPath string) (*http.Client, error) {
	c, err := buildServiceAPIClient(serviceName, namespace, caPath)
	if err != nil {
		return nil, err
	}
	if err := applyClientCertificate(c, certPath, keyPath); err != nil {
		return nil, err
	}
	c.Timeout = 3 * time.Second
	return c, nil
}

// BuildWebAPIClient returns an *http.Client that trusts the CA at caPath,
// pins ServerName to the simplyblock-webappapi service DNS name, and
// optionally presents the client certificate pair at certPath/keyPath when
// both paths are provided. Timeout matches the previous default for the
// cluster control-plane API client.
func BuildWebAPIClient(namespace, caPath, certPath, keyPath string) (*http.Client, error) {
	c, err := buildServiceAPIClient("simplyblock-webappapi", namespace, caPath)
	if err != nil {
		return nil, err
	}
	if err := applyClientCertificate(c, certPath, keyPath); err != nil {
		return nil, err
	}
	c.Timeout = 30 * time.Second
	return c, nil
}

// BuildEndpointClient returns an *http.Client for a control plane reached by an
// address other than the in-cluster webappapi Service. Its certificate is
// verified against the address's own hostname and against the system trust
// store plus the CA at caPath when that file exists. The client certificate
// pair is presented when both paths are provided.
func BuildEndpointClient(caPath, certPath, keyPath string) (*http.Client, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if caPEM, err := os.ReadFile(caPath); err == nil {
		pool.AppendCertsFromPEM(caPEM)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// TLS 1.2 floor: the endpoint is user-supplied and may sit behind a TLS 1.2-only
	// proxy. TLS 1.3 and post-quantum key exchange are still negotiated when offered.
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	c := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	if err := applyClientCertificate(c, certPath, keyPath); err != nil {
		return nil, err
	}
	return c, nil
}

func applyClientCertificate(c *http.Client, certPath, keyPath string) error {
	if certPath == "" && keyPath == "" {
		return nil
	}
	clientCert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return fmt.Errorf("load client certificate pair %q/%q: %w", certPath, keyPath, err)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		return fmt.Errorf("unexpected transport type %T", c.Transport)
	}
	tr.TLSClientConfig.Certificates = []tls.Certificate{clientCert}
	// A renewed or reissued pair is presented from the next connection on, and
	// the pair read here while the files are being replaced.
	tr.TLSClientConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		if current, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
			return &current, nil
		}
		return &clientCert, nil
	}
	return nil
}

func buildServiceAPIClient(serviceName, namespace, caPath string) (*http.Client, error) {
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read CA bundle %q: %w", caPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("CA bundle at %q contains no usable certificates", caPath)
	}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    pool,
			ServerName: fmt.Sprintf("%s.%s.svc", serviceName, namespace),
		},
	}
	// The CA is read again for each connection, because the callers keep their
	// clients for the life of the process and the CA can be replaced under
	// them. Connections are reused, so the read is rare. The CA read above
	// stands in while the file is missing or incomplete.
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		cfg := transport.TLSClientConfig.Clone()
		if current, err := os.ReadFile(caPath); err == nil {
			if fresh := x509.NewCertPool(); fresh.AppendCertsFromPEM(current) {
				cfg.RootCAs = fresh
			}
		}
		return (&tls.Dialer{Config: cfg}).DialContext(ctx, network, addr)
	}
	return &http.Client{Transport: transport}, nil
}

// DetectOperatorNamespace reads the namespace this pod is running in from the
// projected service-account namespace file.
func DetectOperatorNamespace() (string, error) {
	b, err := os.ReadFile(OperatorNamespacePath)
	if err != nil {
		return "", fmt.Errorf("read operator namespace from %q: %w", OperatorNamespacePath, err)
	}
	ns := strings.TrimSpace(string(b))
	if ns == "" {
		return "", fmt.Errorf("operator namespace file %q is empty", OperatorNamespacePath)
	}
	return ns, nil
}
