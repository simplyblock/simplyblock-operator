// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The KMIP key store against an in-process KMIP server that holds AES-256
// keys and performs Encrypt and Decrypt with AES-GCM, behind a TLS listener
// that requires a client certificate. Scenarios U-209 to U-216 of
// test-plan-controlplane-storage.md.

package kmipstore

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ovh/kmip-go"
	"github.com/ovh/kmip-go/kmipserver"
	"github.com/ovh/kmip-go/payloads"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/simplyblock/csi-driver/internal/controlplanestorage"
)

const keyName = "cp-kek"

// fakeKey is one symmetric key the fake server holds.
type fakeKey struct {
	name      string
	state     kmip.State
	activated time.Time
	aes       []byte
}

// fakeKMS is the server's key database and what it saw.
type fakeKMS struct {
	mu       sync.Mutex
	keys     map[string]*fakeKey
	encrypts int
	// denyInactive answers PermissionDenied, as PyKMIP does, for an
	// operation on a key that is not active, destroyed included.
	denyInactive bool
	// maxVersion caps the server's TLS version, 0 for the default.
	maxVersion uint16
	// denyAll answers PermissionDenied for every Decrypt.
	denyAll bool
	clients []string
	groups  []tls.CurveID
}

func newKMS() *fakeKMS { return &fakeKMS{keys: map[string]*fakeKey{}} }

func (k *fakeKMS) add(id, name string, state kmip.State, activated time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	k.keys[id] = &fakeKey{name: name, state: state, activated: activated, aes: key}
}

// setState moves the rig's first key, k1, to a state.
func (k *fakeKMS) setState(state kmip.State) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys["k1"].state = state
}

func (k *fakeKMS) locate(
	_ context.Context, req *payloads.LocateRequestPayload,
) (*payloads.LocateResponsePayload, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var ids []string
	for id, key := range k.keys {
		match := true
		for _, a := range req.Attribute {
			switch v := a.AttributeValue.(type) {
			case kmip.Name:
				match = match && v.NameValue == key.name
			case kmip.State:
				match = match && v == key.state
			case kmip.ObjectType:
				match = match && v == kmip.ObjectTypeSymmetricKey
			}
		}
		if match {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return &payloads.LocateResponsePayload{UniqueIdentifier: ids}, nil
}

func (k *fakeKMS) getAttributes(
	_ context.Context, req *payloads.GetAttributesRequestPayload,
) (*payloads.GetAttributesResponsePayload, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	key, ok := k.keys[req.UniqueIdentifier]
	if !ok {
		return nil, kmipserver.Errorf(kmip.ResultReasonItemNotFound, "no object %s", req.UniqueIdentifier)
	}
	resp := &payloads.GetAttributesResponsePayload{UniqueIdentifier: req.UniqueIdentifier}
	for _, n := range req.AttributeName {
		switch n {
		case kmip.AttributeNameState:
			resp.Attribute = append(resp.Attribute, kmip.Attribute{AttributeName: n, AttributeValue: key.state})
		case kmip.AttributeNameActivationDate:
			if !key.activated.IsZero() {
				resp.Attribute = append(resp.Attribute, kmip.Attribute{AttributeName: n, AttributeValue: key.activated})
			}
		}
	}
	return resp, nil
}

func (k *fakeKMS) gcm(id string, encrypt bool) (cipher.AEAD, error) {
	key, ok := k.keys[id]
	switch {
	case ok && k.denyInactive && key.state != kmip.StateActive:
		return nil, kmipserver.Errorf(kmip.ResultReasonPermissionDenied, "object %s is not active", id)
	case !ok:
		return nil, kmipserver.Errorf(kmip.ResultReasonItemNotFound, "no object %s", id)
	case key.state == kmip.StateDestroyed || key.state == kmip.StateDestroyedCompromised:
		return nil, kmipserver.Errorf(kmip.ResultReasonKeyValueNotPresent, "object %s is destroyed", id)
	case encrypt && key.state != kmip.StateActive:
		return nil, kmipserver.Errorf(kmip.ResultReasonIllegalOperation, "object %s is not active", id)
	}
	block, err := aes.NewCipher(key.aes)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func gcmParams(p *kmip.CryptographicParameters) error {
	if p == nil || p.CryptographicAlgorithm != kmip.CryptographicAlgorithmAES ||
		p.BlockCipherMode != kmip.BlockCipherModeGCM {
		return kmipserver.Errorf(kmip.ResultReasonInvalidField, "only AES-GCM is served")
	}
	return nil
}

func (k *fakeKMS) encrypt(
	_ context.Context, req *payloads.EncryptRequestPayload,
) (*payloads.EncryptResponsePayload, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := gcmParams(req.CryptographicParameters); err != nil {
		return nil, err
	}
	aead, err := k.gcm(req.UniqueIdentifier, true)
	if err != nil {
		return nil, err
	}
	if len(req.IVCounterNonce) != aead.NonceSize() {
		return nil, kmipserver.Errorf(kmip.ResultReasonInvalidField, "the nonce is %d bytes", len(req.IVCounterNonce))
	}
	k.encrypts++
	sealed := aead.Seal(nil, req.IVCounterNonce, req.Data, nil)
	cut := len(sealed) - aead.Overhead()
	return &payloads.EncryptResponsePayload{
		UniqueIdentifier:           req.UniqueIdentifier,
		Data:                       sealed[:cut],
		AuthenticatedEncryptionTag: sealed[cut:],
	}, nil
}

func (k *fakeKMS) decrypt(
	_ context.Context, req *payloads.DecryptRequestPayload,
) (*payloads.DecryptResponsePayload, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := gcmParams(req.CryptographicParameters); err != nil {
		return nil, err
	}
	if k.denyAll {
		return nil, kmipserver.Errorf(kmip.ResultReasonPermissionDenied, "not permitted")
	}
	aead, err := k.gcm(req.UniqueIdentifier, false)
	if err != nil {
		return nil, err
	}
	sealed := append(slices.Clone(req.Data), req.AuthenticatedEncryptionTag...)
	plain, err := aead.Open(nil, req.IVCounterNonce, sealed, nil)
	if err != nil {
		return nil, kmipserver.Errorf(kmip.ResultReasonCryptographicFailure, "the data does not authenticate")
	}
	return &payloads.DecryptResponsePayload{UniqueIdentifier: req.UniqueIdentifier, Data: plain}, nil
}

// pki is a CA that issues the server's and the clients' certificates.
type pki struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

var serial int64

func newPKI(t *testing.T) *pki {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial++
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &pki{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue returns a certificate and its key in PEM, for the server at
// 127.0.0.1 or for a client named cn.
func (p *pki) issue(t *testing.T, cn string, server bool) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial++
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if server {
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tpl.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.cert, key.Public(), p.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// writeCredentials writes a client certificate of p for cn, and ca's
// certificate, into dir as the mounted Secret holds them.
func writeCredentials(t *testing.T, dir string, p, ca *pki, cn string) {
	t.Helper()
	certPEM, keyPEM := p.issue(t, cn, false)
	for name, b := range map[string][]byte{"tls.crt": certPEM, "tls.key": keyPEM, "ca.crt": ca.pem} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// startServer serves kms over TLS with a certificate of p, requiring client
// certificates of p, and offering curves (Go's defaults when nil).
func startServer(t *testing.T, p *pki, kms *fakeKMS, curves []tls.CurveID) string {
	t.Helper()
	return startServerOn(t, "127.0.0.1:0", p, kms, curves)
}

// startServerOn is startServer listening on addr.
func startServerOn(t *testing.T, addr string, p *pki, kms *fakeKMS, curves []tls.CurveID) string {
	t.Helper()
	certPEM, keyPEM := p.issue(t, "kmip", true)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(p.cert)
	ln, err := tls.Listen("tcp", addr, &tls.Config{
		Certificates:     []tls.Certificate{cert},
		ClientCAs:        pool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		CurvePreferences: curves,
		MinVersion:       tls.VersionTLS12,
		MaxVersion:       kms.maxVersion,
		VerifyConnection: func(cs tls.ConnectionState) error {
			kms.mu.Lock()
			defer kms.mu.Unlock()
			if len(cs.PeerCertificates) > 0 {
				kms.clients = append(kms.clients, cs.PeerCertificates[0].Subject.CommonName)
			}
			kms.groups = append(kms.groups, cs.CurveID)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	exec := kmipserver.NewBatchExecutor()
	exec.Route(kmip.OperationLocate, kmipserver.HandleFunc(kms.locate))
	exec.Route(kmip.OperationGetAttributes, kmipserver.HandleFunc(kms.getAttributes))
	exec.Route(kmip.OperationEncrypt, kmipserver.HandleFunc(kms.encrypt))
	exec.Route(kmip.OperationDecrypt, kmipserver.HandleFunc(kms.decrypt))
	srv := kmipserver.NewServer(ln, exec)
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	return ln.Addr().String()
}

// rig is a server with one active key under keyName, and a store connected
// to it with valid credentials.
type rig struct {
	kms    *fakeKMS
	pki    *pki
	dir    string
	store  *Store
	events []string
}

func newRig(t *testing.T, exchange KeyExchange, curves []tls.CurveID) *rig {
	t.Helper()
	r := &rig{kms: newKMS(), pki: newPKI(t), dir: t.TempDir()}
	r.kms.add("k1", keyName, kmip.StateActive, time.Now().Add(-time.Hour))
	addr := startServer(t, r.pki, r.kms, curves)
	writeCredentials(t, r.dir, r.pki, r.pki, "plugin-1")
	r.store = r.connect(t, addr, exchange)
	return r
}

func (r *rig) connect(t *testing.T, addr string, exchange KeyExchange) *Store {
	t.Helper()
	s, err := New(Config{
		Endpoint: addr, KeyName: keyName, Credentials: r.dir, KeyExchange: exchange,
		Event: func(reason, message string) { r.events = append(r.events, reason+": "+message) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func wantCode(t *testing.T, what string, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("%s: %v, want %s", what, err, code)
	}
}

// U-209.
func TestKMIPWrapsOnTheServer(t *testing.T) {
	r := newRig(t, PostQuantumPreferred, nil)
	ctx := context.Background()
	key, wrapped, err := r.store.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	if len(key) != 64 {
		t.Fatalf("the volume key is %d bytes, want 64", len(key))
	}
	if wrapped.KeyStore != Name || wrapped.KeyID != "k1" {
		t.Fatalf("wrapped names %s/%s, want %s/k1", wrapped.KeyStore, wrapped.KeyID, Name)
	}
	if bytes.Contains(wrapped.Wrapped, key) {
		t.Fatal("the wrapped key carries the key in plain form")
	}
	if r.kms.encrypts != 1 {
		t.Fatalf("the server encrypted %d times, want 1", r.kms.encrypts)
	}
	got, err := r.store.Key(ctx, "pvc-a", wrapped)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("Key opens to another key (%v)", err)
	}
}

// U-210.
func TestKMIPRefusesAKeyWrappedForAnotherVolume(t *testing.T) {
	r := newRig(t, PostQuantumPreferred, nil)
	ctx := context.Background()
	_, wrapped, err := r.store.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.store.Key(ctx, "pvc-b", wrapped)
	wantCode(t, "Key for another volume", err, codes.FailedPrecondition)
}

// U-211.
func TestKMIPRotatesToTheLatestActivatedKey(t *testing.T) {
	r := newRig(t, PostQuantumPreferred, nil)
	ctx := context.Background()
	key, old, err := r.store.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.kms.add("k2", keyName, kmip.StateActive, now)
	// Neither another Name nor an inactive key is the newest, however late.
	r.kms.add("k3", "another", kmip.StateActive, now.Add(time.Hour))
	r.kms.add("k4", keyName, kmip.StateDeactivated, now.Add(time.Hour))

	if _, w, err := r.store.NewKey(ctx, "pvc-b"); err != nil || w.KeyID != "k2" {
		t.Fatalf("NewKey wrapped under %s (%v), want k2", w.KeyID, err)
	}
	if w, err := r.store.Wrap(ctx, "pvc-a", key); err != nil || w.KeyID != "k2" {
		t.Fatalf("Wrap wrapped under %s (%v), want k2", w.KeyID, err)
	}
	moved, changed, err := r.store.Rewrap(ctx, "pvc-a", old)
	if err != nil || !changed || moved.KeyID != "k2" {
		t.Fatalf("Rewrap = %s, %v, %v, want k2, true", moved.KeyID, changed, err)
	}
	if got, err := r.store.Key(ctx, "pvc-a", moved); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("the rewrapped key opens to another key (%v)", err)
	}
	if same, changed, err := r.store.Rewrap(ctx, "pvc-a", moved); err != nil || changed || same.KeyID != "k2" {
		t.Fatalf("Rewrap of a current key = %s, %v, %v, want k2, false", same.KeyID, changed, err)
	}
}

// U-212.
func TestKMIPFailsWithoutKeyOrServer(t *testing.T) {
	r := newRig(t, PostQuantumPreferred, nil)
	ctx := context.Background()
	_, wrapped, err := r.store.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	r.kms.setState(kmip.StateDeactivated)
	_, _, err = r.store.NewKey(ctx, "pvc-b")
	wantCode(t, "NewKey without an active key", err, codes.FailedPrecondition)
	if !strings.Contains(err.Error(), keyName) {
		t.Fatalf("the error %q does not name %s", err, keyName)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := ln.Addr().String()
	_ = ln.Close()
	s := r.connect(t, gone, PostQuantumPreferred)
	_, _, err = s.NewKey(ctx, "pvc-a")
	wantCode(t, "NewKey without a server", err, codes.Unavailable)
	_, err = s.Key(ctx, "pvc-a", wrapped)
	wantCode(t, "Key without a server", err, codes.Unavailable)
	_, err = s.Holds(ctx, wrapped)
	wantCode(t, "Holds without a server", err, codes.Unavailable)
}

// U-213.
func TestKMIPHoldsUntilTheKeyIsDestroyed(t *testing.T) {
	r := newRig(t, PostQuantumPreferred, nil)
	ctx := context.Background()
	_, wrapped, err := r.store.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		state kmip.State
		want  bool
	}{
		{kmip.StateActive, true},
		{kmip.StateDeactivated, true},
		{kmip.StateCompromised, true},
		{kmip.StateDestroyed, false},
		{kmip.StateDestroyedCompromised, false},
	} {
		r.kms.setState(tc.state)
		if got, err := r.store.Holds(ctx, wrapped); err != nil || got != tc.want {
			t.Errorf("Holds of a %v key = %v, %v, want %v", tc.state, got, err, tc.want)
		}
	}
	_, err = r.store.Key(ctx, "pvc-a", wrapped)
	wantCode(t, "Key under a destroyed key", err, codes.FailedPrecondition)

	// A server answers ItemNotFound also for a key the client may not see,
	// so a missing key keeps its wrap.
	missing := wrapped
	missing.KeyID = "k-gone"
	if got, err := r.store.Holds(ctx, missing); err != nil || !got {
		t.Errorf("Holds of a missing key = %v, %v, want true", got, err)
	}
	other := wrapped
	other.KeyStore = controlplanestorage.SecretKeyStoreName
	if got, err := r.store.Holds(ctx, other); err != nil || !got {
		t.Errorf("Holds of another store's wrap = %v, %v, want true", got, err)
	}
}

// U-214.
func TestKMIPAuthenticatesWithTheMountedCredentials(t *testing.T) {
	r := newRig(t, PostQuantumPreferred, nil)
	ctx := context.Background()
	if _, _, err := r.store.NewKey(ctx, "pvc-a"); err != nil {
		t.Fatalf("NewKey with valid credentials: %v", err)
	}
	// The kubelet writes a renewed certificate into the mounted Secret.
	writeCredentials(t, r.dir, r.pki, r.pki, "plugin-2")
	if err := r.store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.store.NewKey(ctx, "pvc-b"); err != nil {
		t.Fatalf("NewKey after the renewal: %v", err)
	}
	if !slices.Equal(r.kms.clients, []string{"plugin-1", "plugin-2"}) {
		t.Fatalf("the server saw the clients %v, want plugin-1 then plugin-2", r.kms.clients)
	}

	// A certificate of another CA is refused by the server.
	writeCredentials(t, r.dir, newPKI(t), r.pki, "stranger")
	_ = r.store.Close()
	_, _, err := r.store.NewKey(ctx, "pvc-c")
	wantCode(t, "NewKey with a foreign certificate", err, codes.Unavailable)
}

// U-215.
func TestKMIPNegotiatesAPostQuantumKeyExchange(t *testing.T) {
	for _, exchange := range []KeyExchange{PostQuantumPreferred, PostQuantumRequired} {
		t.Run(string(exchange), func(t *testing.T) {
			r := newRig(t, exchange, nil)
			if _, _, err := r.store.NewKey(context.Background(), "pvc-a"); err != nil {
				t.Fatalf("NewKey: %v", err)
			}
			if !slices.Equal(r.kms.groups, []tls.CurveID{tls.X25519MLKEM768}) {
				t.Fatalf("negotiated %v, want X25519MLKEM768", r.kms.groups)
			}
			if len(r.events) != 0 {
				t.Fatalf("emitted %v", r.events)
			}
		})
	}
}

// U-216.
func TestKMIPClassicalKeyExchange(t *testing.T) {
	classical := []tls.CurveID{tls.X25519}
	ctx := context.Background()

	r := newRig(t, PostQuantumPreferred, classical)
	for _, v := range []string{"pvc-a", "pvc-b"} {
		if _, _, err := r.store.NewKey(ctx, v); err != nil {
			t.Fatalf("NewKey %s over a classical key exchange: %v", v, err)
		}
		_ = r.store.Close()
	}
	if len(r.events) != 1 || !strings.HasPrefix(r.events[0], classicalReason+": ") {
		t.Fatalf("events %v, want one %s", r.events, classicalReason)
	}

	r = newRig(t, PostQuantumRequired, classical)
	_, _, err := r.store.NewKey(ctx, "pvc-a")
	wantCode(t, "NewKey requiring a post-quantum key exchange", err, codes.Unavailable)
	if !strings.Contains(err.Error(), "X25519MLKEM768") {
		t.Fatalf("the error %q does not name X25519MLKEM768", err)
	}
}

// U-220: a server that refuses a key outside the Active state with another
// reason, as PyKMIP does, fails Key with FailedPrecondition once the key is
// destroyed or deactivated, so the caller falls back to a previous wrap or
// the recovery copy. A refusal of an active key stays Unavailable.
func TestKMIPRefusalOfAnInactiveKeyFallsBack(t *testing.T) {
	r := newRig(t, PostQuantumPreferred, nil)
	r.kms.denyInactive = true
	ctx := context.Background()
	_, wrapped, err := r.store.NewKey(ctx, "pvc-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []kmip.State{kmip.StateDestroyed, kmip.StateDeactivated} {
		r.kms.setState(state)
		_, err = r.store.Key(ctx, "pvc-a", wrapped)
		wantCode(t, fmt.Sprintf("Key under a key in state %v", state), err, codes.FailedPrecondition)
	}

	r.kms.setState(kmip.StateActive)
	r.kms.denyAll = true
	_, err = r.store.Key(ctx, "pvc-a", wrapped)
	wantCode(t, "Key under an active key the server refuses", err, codes.Unavailable)
}

// U-221: the endpoint is a host name or an address with a port from 1 to
// 65535, an IPv6 address in brackets, and the store reaches a server at one.
func TestKMIPEndpointIsHostAndPort(t *testing.T) {
	dir := t.TempDir()
	for endpoint, valid := range map[string]bool{
		"kmip.example.com:5696":   true,
		"192.0.2.10:65535":        true,
		"[2001:db8::1]:1":         true,
		"kmip.example.com":        false,
		"kmip.example.com:0":      false,
		"kmip.example.com:65536":  false,
		"kmip.example.com:port":   false,
		"2001:db8::1:5696":        false,
		":5696":                   false,
		"kmip.example.com:05696":  false,
		"[fe80::1%eth0]:5696":     false,
		"kmip_x:5696":             false,
		"[kmip.example.com]:5696": false,
	} {
		_, err := New(Config{Endpoint: endpoint, KeyName: keyName, Credentials: dir})
		if valid != (err == nil) {
			t.Errorf("New with endpoint %q: %v, want valid %v", endpoint, err, valid)
		}
	}

	r := &rig{kms: newKMS(), pki: newPKI(t), dir: t.TempDir()}
	r.kms.add("k1", keyName, kmip.StateActive, time.Now())
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	_ = probe.Close()
	addr := startServerOn(t, "[::1]:0", r.pki, r.kms, nil)
	writeCredentials(t, r.dir, r.pki, r.pki, "plugin-1")
	if _, _, err := r.connect(t, addr, PostQuantumPreferred).NewKey(context.Background(), "pvc-a"); err != nil {
		t.Fatalf("NewKey against %s: %v", addr, err)
	}
}

// U-222: a server that reports no activation date, as PyKMIP does, numbers
// its keys 1, 2, and so on, and the newest key is the larger number: key 10
// follows key 9.
func TestKMIPNewestKeyWithoutActivationDates(t *testing.T) {
	r := newRig(t, PostQuantumPreferred, nil)
	r.kms.mu.Lock()
	delete(r.kms.keys, "k1")
	r.kms.mu.Unlock()
	r.kms.add("9", keyName, kmip.StateActive, time.Time{})
	r.kms.add("10", keyName, kmip.StateActive, time.Time{})
	if _, w, err := r.store.NewKey(context.Background(), "pvc-a"); err != nil || w.KeyID != "10" {
		t.Fatalf("NewKey wrapped under %q (%v), want 10", w.KeyID, err)
	}
}

// U-223: a TLS 1.2 server is named as such in the classical key exchange
// event, because a TLS 1.2 client checks the connection before the server's
// key exchange and sees no group, as against PyKMIP's TLS1.2 suite.
func TestKMIPClassicalKeyExchangeOverTLS12(t *testing.T) {
	r := &rig{kms: newKMS(), pki: newPKI(t), dir: t.TempDir()}
	r.kms.maxVersion = tls.VersionTLS12
	r.kms.add("k1", keyName, kmip.StateActive, time.Now().Add(-time.Hour))
	addr := startServer(t, r.pki, r.kms, nil)
	writeCredentials(t, r.dir, r.pki, r.pki, "plugin-1")
	r.store = r.connect(t, addr, PostQuantumPreferred)
	if _, _, err := r.store.NewKey(context.Background(), "pvc-a"); err != nil {
		t.Fatalf("NewKey over TLS 1.2: %v", err)
	}
	if len(r.events) != 1 || !strings.Contains(r.events[0], "TLS 1.2") || strings.Contains(r.events[0], "CurveID(0)") {
		t.Fatalf("events %v, want one naming TLS 1.2 and no CurveID(0)", r.events)
	}
}
