// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The relay serves TLS 1.3 only: post-quantum key exchange does not exist in
// earlier versions, so a TLS 1.2 handshake is refused and a TLS 1.3 one is not.
func TestTheRelayRefusesTLS12(t *testing.T) {
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	cert, caPEM, err := LoadOrCreateTLS(context.Background(), cl, "simplyblock", []string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("certificate: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("no PEM certificate in the relay's CA")
	}

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	elected := make(chan struct{})
	close(elected)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv := &Server{
		ListenAddr: addr,
		Cert:       cert,
		Hub:        kubefake.NewSimpleClientset(),
		Elected:    elected,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	go func() { _ = srv.Start(ctx) }()

	dial := func(maxVersion uint16) error {
		var err error
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			var conn *tls.Conn
			conn, err = tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{
				RootCAs:    roots,
				ServerName: "127.0.0.1",
				MinVersion: tls.VersionTLS12,
				MaxVersion: maxVersion,
			})
			if err == nil {
				_ = conn.Close()
				return nil
			}
			var opErr *net.OpError
			if errors.As(err, &opErr) && opErr.Op == "dial" {
				continue // not listening yet
			}
			return err
		}
		return err
	}

	if err := dial(tls.VersionTLS13); err != nil {
		t.Fatalf("a TLS 1.3 handshake failed: %v", err)
	}
	if err := dial(tls.VersionTLS12); err == nil {
		t.Fatal("the relay accepted a TLS 1.2 handshake")
	}
}
