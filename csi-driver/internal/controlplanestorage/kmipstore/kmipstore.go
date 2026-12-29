// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package kmipstore is the KMIP key store of the control-plane storage driver
// (design-controlplane-storage.md §5.9.6): the key-encryption key stays on a
// KMIP server, which wraps and unwraps every volume key itself. It is a
// package of its own so the KMIP client is linked only where the store runs.

package kmipstore

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ovh/kmip-go"
	"github.com/ovh/kmip-go/kmipclient"
	"github.com/ovh/kmip-go/payloads"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/simplyblock/csi-driver/internal/controlplanestorage"
)

const (
	// Name is the value of --key-store that selects this store, and the store
	// a volume's metadata names.
	Name = "KMIP"
	// classicalReason is the reason of the event on the node's Node object
	// when the server chose a classical key exchange.
	classicalReason = "ControlPlaneKMSKeyExchangeClassical"

	// volumeKeyBytes is the length of a volume key, the LUKS2 passphrase.
	volumeKeyBytes = 64
	// nonceBytes and tagBytes are AES-GCM's nonce and tag lengths.
	nonceBytes = 12
	tagBytes   = 16
	// wrapVersion is the first byte of every wrapped key this store writes.
	wrapVersion = 1
	// dialTimeout bounds a connection attempt when the caller sets no
	// deadline.
	dialTimeout = 30 * time.Second
)

// KeyExchange is whether the TLS connection to the server may use a classical
// key exchange.
type KeyExchange string

const (
	// PostQuantumPreferred offers X25519MLKEM768 first and accepts a
	// classical group, with a warning event.
	PostQuantumPreferred KeyExchange = "PostQuantumPreferred"
	// PostQuantumRequired offers X25519MLKEM768 alone over TLS 1.3.
	PostQuantumRequired KeyExchange = "PostQuantumRequired"
)

// Config configures the store.
type Config struct {
	// Endpoint is the server, host:port.
	Endpoint string
	// KeyName is the KMIP Name of the key-encryption key.
	KeyName string
	// Credentials is the directory holding tls.crt, tls.key, and optionally
	// ca.crt.
	Credentials string
	// KeyExchange is PostQuantumPreferred when empty.
	KeyExchange KeyExchange
	// Event emits an event on the node's Node object, and may be nil.
	Event func(reason, message string)
}

// Store wraps volume keys on a KMIP server.
type Store struct {
	cfg Config

	mu     sync.Mutex
	client *kmipclient.Client
	// warned is set once the classical key exchange event was emitted.
	warned atomic.Bool
}

var _ controlplanestorage.KeyStore = (*Store)(nil)

// New returns a store that connects to the server on first use, so the
// plugin starts while the server is unreachable.
func New(cfg Config) (*Store, error) {
	switch {
	case cfg.Endpoint == "":
		return nil, errors.New("the KMIP key store needs an endpoint")
	case cfg.KeyName == "":
		return nil, errors.New("the KMIP key store needs a key name")
	case cfg.Credentials == "":
		return nil, errors.New("the KMIP key store needs a credentials directory")
	}
	if err := checkEndpoint(cfg.Endpoint); err != nil {
		return nil, err
	}
	switch cfg.KeyExchange {
	case "":
		cfg.KeyExchange = PostQuantumPreferred
	case PostQuantumPreferred, PostQuantumRequired:
	default:
		return nil, fmt.Errorf("the key exchange %q is neither %s nor %s",
			cfg.KeyExchange, PostQuantumPreferred, PostQuantumRequired)
	}
	return &Store{cfg: cfg}, nil
}

// endpointPattern is the pattern of the ControlPlane's kmip.endpoint: a host
// name or an address with a port from 1 to 65535, an IPv6 address in
// brackets. The plugin checks the flag against it, so a value set by hand
// is held to what the API admits.
var endpointPattern = regexp.MustCompile(`^([a-zA-Z0-9.-]+|\[[0-9a-fA-F:.]+\]):` +
	`([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$`)

func checkEndpoint(endpoint string) error {
	if !endpointPattern.MatchString(endpoint) {
		return fmt.Errorf("the KMIP endpoint %q is not host:port, with an IPv6 address in brackets "+
			"and a port from 1 to 65535", endpoint)
	}
	return nil
}

// Name returns the store's name.
func (*Store) Name() string { return Name }

// NewKey draws a volume key and wraps it under the newest key.
func (s *Store) NewKey(ctx context.Context, volume string) ([]byte, controlplanestorage.WrappedKey, error) {
	key := make([]byte, volumeKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, controlplanestorage.WrappedKey{}, status.Errorf(codes.Internal, "draw a volume key: %v", err)
	}
	wrapped, err := s.Wrap(ctx, volume, key)
	if err != nil {
		clear(key)
		return nil, controlplanestorage.WrappedKey{}, err
	}
	return key, wrapped, nil
}

// Wrap has the server encrypt a volume key under its newest key.
func (s *Store) Wrap(ctx context.Context, volume string, key []byte) (controlplanestorage.WrappedKey, error) {
	id, err := s.newest(ctx)
	if err != nil {
		return controlplanestorage.WrappedKey{}, err
	}
	return s.encrypt(ctx, id, volume, key)
}

// Rewrap has the server decrypt a volume key and encrypt it again under its
// newest key, because KMIP has no operation that does both.
func (s *Store) Rewrap(
	ctx context.Context, volume string, wrapped controlplanestorage.WrappedKey,
) (controlplanestorage.WrappedKey, bool, error) {
	id, err := s.newest(ctx)
	if err != nil {
		return controlplanestorage.WrappedKey{}, false, err
	}
	if wrapped.KeyStore == Name && wrapped.KeyID == id {
		return wrapped, false, nil
	}
	key, err := s.Key(ctx, volume, wrapped)
	if err != nil {
		return controlplanestorage.WrappedKey{}, false, err
	}
	defer clear(key)
	rewrapped, err := s.encrypt(ctx, id, volume, key)
	return rewrapped, err == nil, err
}

// Key has the server decrypt a volume key, and refuses one wrapped for
// another volume.
func (s *Store) Key(ctx context.Context, volume string, wrapped controlplanestorage.WrappedKey) ([]byte, error) {
	if wrapped.KeyStore != Name {
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %s was wrapped by key store %q, not %s", volume, wrapped.KeyStore, Name)
	}
	nonce, tag, ciphertext, err := parseWrap(wrapped.Wrapped)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "the wrapped key of volume %s: %v", volume, err)
	}
	req := &payloads.DecryptRequestPayload{
		UniqueIdentifier:           wrapped.KeyID,
		CryptographicParameters:    gcmParameters(),
		Data:                       ciphertext,
		IVCounterNonce:             nonce,
		AuthenticatedEncryptionTag: tag,
	}
	resp, reason, err := s.do(ctx, req)
	if err != nil {
		if reason != 0 && status.Code(err) == codes.Unavailable && s.inactive(ctx, wrapped.KeyID) {
			// Servers refuse a key outside the Active state with reasons
			// of their own, PermissionDenied among them.
			return nil, status.Errorf(codes.FailedPrecondition,
				"the key %s of volume %s is no longer active: %v", wrapped.KeyID, volume, err)
		}
		return nil, err
	}
	plain := resp.(*payloads.DecryptResponsePayload).Data
	defer clear(plain)
	name, key, err := splitPlaintext(plain)
	switch {
	case err != nil:
		return nil, status.Errorf(codes.FailedPrecondition, "the wrapped key of volume %s: %v", volume, err)
	case name != volume:
		clear(key)
		return nil, status.Errorf(codes.FailedPrecondition,
			"the wrapped key in the metadata of volume %s belongs to volume %s", volume, name)
	}
	return key, nil
}

// Holds reads the state of the key a volume key is wrapped under. Only a key
// the server reports as destroyed is no longer held. A key the server does
// not find is held, because servers answer ItemNotFound also for a key the
// client may not see, after a certificate changed identity or the endpoint
// moved. A wrap of another store is held, because this one cannot judge it.
func (s *Store) Holds(ctx context.Context, wrapped controlplanestorage.WrappedKey) (bool, error) {
	if wrapped.KeyStore != Name {
		return true, nil
	}
	st, reason, err := s.state(ctx, wrapped.KeyID)
	if reason == kmip.ResultReasonItemNotFound {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return st != kmip.StateDestroyed && st != kmip.StateDestroyedCompromised, nil
}

// inactive reports whether the server says the key is missing or outside
// the Active state. An error reading the state answers false.
func (s *Store) inactive(ctx context.Context, id string) bool {
	st, reason, err := s.state(ctx, id)
	if reason == kmip.ResultReasonItemNotFound {
		return true
	}
	return err == nil && st != kmip.StateActive
}

// state reads a key's State attribute.
func (s *Store) state(ctx context.Context, id string) (kmip.State, kmip.ResultReason, error) {
	resp, reason, err := s.do(ctx, &payloads.GetAttributesRequestPayload{
		UniqueIdentifier: id,
		AttributeName:    []kmip.AttributeName{kmip.AttributeNameState},
	})
	if err != nil {
		return 0, reason, err
	}
	for _, a := range resp.(*payloads.GetAttributesResponsePayload).Attribute {
		if st, ok := a.AttributeValue.(kmip.State); ok {
			return st, 0, nil
		}
	}
	return 0, 0, status.Errorf(codes.Unavailable, "the KMIP server %s returned no state for key %s",
		s.cfg.Endpoint, id)
}

// Close drops the connection, and the next call connects again.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil
	}
	err := s.client.Close()
	s.client = nil
	return err
}

// newest locates the active symmetric keys under the configured Name and
// returns the one activated last, the later identifier (laterID) breaking a
// tie. A server that reports no activation date leaves only the identifier.
func (s *Store) newest(ctx context.Context) (string, error) {
	resp, _, err := s.do(ctx, &payloads.LocateRequestPayload{Attribute: []kmip.Attribute{
		{AttributeName: kmip.AttributeNameObjectType, AttributeValue: kmip.ObjectTypeSymmetricKey},
		{AttributeName: kmip.AttributeNameName, AttributeValue: kmip.Name{
			NameValue: s.cfg.KeyName, NameType: kmip.NameTypeUninterpretedTextString,
		}},
		{AttributeName: kmip.AttributeNameState, AttributeValue: kmip.StateActive},
	}})
	if err != nil {
		return "", err
	}
	ids := resp.(*payloads.LocateResponsePayload).UniqueIdentifier
	switch len(ids) {
	case 0:
		return "", status.Errorf(codes.FailedPrecondition,
			"the KMIP server %s holds no active symmetric key named %s", s.cfg.Endpoint, s.cfg.KeyName)
	case 1:
		return ids[0], nil
	}
	best, bestAt := "", time.Time{}
	for _, id := range ids {
		at, err := s.activated(ctx, id)
		if err != nil {
			return "", err
		}
		if best == "" || at.After(bestAt) || (at.Equal(bestAt) && laterID(id, best)) {
			best, bestAt = id, at
		}
	}
	return best, nil
}

// laterID orders unique identifiers for the tie-break: the longer is later,
// then the lexically larger. Servers that count their objects, as PyKMIP
// does, then order 10 after 9. Identifiers of one length, such as UUIDs,
// keep their lexical order, which says nothing about their age but makes
// every node choose the same key.
func laterID(a, b string) bool {
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return a > b
}

func (s *Store) activated(ctx context.Context, id string) (time.Time, error) {
	resp, _, err := s.do(ctx, &payloads.GetAttributesRequestPayload{
		UniqueIdentifier: id,
		AttributeName:    []kmip.AttributeName{kmip.AttributeNameActivationDate},
	})
	if err != nil {
		return time.Time{}, err
	}
	for _, a := range resp.(*payloads.GetAttributesResponsePayload).Attribute {
		if at, ok := a.AttributeValue.(time.Time); ok {
			return at, nil
		}
	}
	// A key without an activation date sorts before every dated one.
	return time.Time{}, nil
}

// encrypt has the server seal the volume's name and key under the key id,
// with a nonce the plugin draws.
func (s *Store) encrypt(ctx context.Context, id, volume string, key []byte) (controlplanestorage.WrappedKey, error) {
	nonce := make([]byte, nonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return controlplanestorage.WrappedKey{}, status.Errorf(codes.Internal, "draw a nonce: %v", err)
	}
	plain := joinPlaintext(volume, key)
	defer clear(plain)
	resp, _, err := s.do(ctx, &payloads.EncryptRequestPayload{
		UniqueIdentifier:        id,
		CryptographicParameters: gcmParameters(),
		Data:                    plain,
		IVCounterNonce:          nonce,
	})
	if err != nil {
		return controlplanestorage.WrappedKey{}, err
	}
	enc := resp.(*payloads.EncryptResponsePayload)
	if len(enc.IVCounterNonce) > 0 {
		nonce = enc.IVCounterNonce
	}
	wrapped, err := joinWrap(nonce, enc.AuthenticatedEncryptionTag, enc.Data)
	if err != nil {
		return controlplanestorage.WrappedKey{}, status.Errorf(codes.Unavailable,
			"the KMIP server %s returned an unusable encryption: %v", s.cfg.Endpoint, err)
	}
	return controlplanestorage.WrappedKey{KeyStore: Name, KeyID: id, Wrapped: wrapped}, nil
}

func gcmParameters() *kmip.CryptographicParameters {
	return &kmip.CryptographicParameters{
		CryptographicAlgorithm: kmip.CryptographicAlgorithmAES,
		BlockCipherMode:        kmip.BlockCipherModeGCM,
		TagLength:              tagBytes,
	}
}

// do sends one operation and returns its payload. A failure the server
// reports about the key or the data is FailedPrecondition, and every other
// failure, a connection that cannot be made included, is Unavailable. The
// reason is the server's, zero when the operation never reached it.
func (s *Store) do(ctx context.Context, req kmip.OperationPayload) (kmip.OperationPayload, kmip.ResultReason, error) {
	op := strings.TrimSuffix(strings.TrimPrefix(fmt.Sprintf("%T", req), "*payloads."), "RequestPayload")
	client, err := s.conn(ctx)
	if err != nil {
		msg := fmt.Sprintf("connect to the KMIP server %s: %v", s.cfg.Endpoint, err)
		if s.cfg.KeyExchange == PostQuantumRequired {
			// A server without the group aborts the handshake before the
			// client sees which group it would have chosen.
			msg += ", and only the key exchange X25519MLKEM768 is offered, because it is required"
		}
		return nil, 0, status.Error(codes.Unavailable, msg)
	}
	res, err := client.Batch(ctx, req)
	if err != nil {
		s.drop(client)
		return nil, 0, status.Errorf(codes.Unavailable, "KMIP %v on %s: %v", op, s.cfg.Endpoint, err)
	}
	if len(res) != 1 {
		return nil, 0, status.Errorf(codes.Unavailable, "KMIP %v on %s returned %d results", op, s.cfg.Endpoint, len(res))
	}
	item := res[0]
	if err := item.Err(); err != nil {
		code := codes.Unavailable
		switch item.ResultReason {
		case kmip.ResultReasonItemNotFound, kmip.ResultReasonKeyValueNotPresent,
			kmip.ResultReasonCryptographicFailure, kmip.ResultReasonIllegalOperation:
			code = codes.FailedPrecondition
		}
		return nil, item.ResultReason, status.Errorf(code, "KMIP %v on %s: %v", op, s.cfg.Endpoint, err)
	}
	if item.ResponsePayload == nil || item.ResponsePayload.Operation() != req.Operation() {
		return nil, 0, status.Errorf(codes.Unavailable, "KMIP %v on %s returned no %v payload", op, s.cfg.Endpoint, op)
	}
	return item.ResponsePayload, 0, nil
}

// conn returns the connection, making it when there is none.
func (s *Store) conn(ctx context.Context) (*kmipclient.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		return s.client, nil
	}
	cfg, err := s.tlsConfig()
	if err != nil {
		return nil, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dialTimeout)
		defer cancel()
	}
	client, err := kmipclient.DialContext(ctx, s.cfg.Endpoint, kmipclient.WithTlsConfig(cfg))
	if err != nil {
		return nil, err
	}
	s.client = client
	return client, nil
}

// drop closes a connection that failed, unless another call replaced it.
func (s *Store) drop(client *kmipclient.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == client {
		_ = client.Close()
		s.client = nil
	}
}

// tlsConfig reads the CA once per connection and the client certificate on
// every handshake, so a certificate the kubelet renews in the mounted Secret
// is used without a restart.
func (s *Store) tlsConfig() (*tls.Config, error) {
	dir := s.cfg.Credentials
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
			if err != nil {
				return nil, fmt.Errorf("read the KMIP client certificate: %w", err)
			}
			return &cert, nil
		},
		VerifyConnection: s.verifyKeyExchange,
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	switch {
	case err == nil:
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("%s holds no PEM certificate", filepath.Join(dir, "ca.crt"))
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if s.cfg.KeyExchange == PostQuantumRequired {
		cfg.MinVersion = tls.VersionTLS13
		cfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	}
	return cfg, nil
}

// verifyKeyExchange refuses a classical key exchange when a post-quantum one
// is required, and reports the first one otherwise. Over TLS 1.2 the client
// checks the connection before the server's key exchange, so no group is
// known yet, and the exchange is named by the version instead: TLS 1.2 has
// no post-quantum key exchange.
func (s *Store) verifyKeyExchange(cs tls.ConnectionState) error {
	if cs.CurveID == tls.X25519MLKEM768 {
		return nil
	}
	exchange := fmt.Sprint(cs.CurveID)
	if cs.Version < tls.VersionTLS13 {
		exchange = "of " + tls.VersionName(cs.Version)
	}
	if s.cfg.KeyExchange == PostQuantumRequired {
		return fmt.Errorf("the KMIP server chose the key exchange %s, and X25519MLKEM768 is required", exchange)
	}
	if s.cfg.Event != nil && s.warned.CompareAndSwap(false, true) {
		s.cfg.Event(classicalReason, fmt.Sprintf(
			"The KMIP server %s chose the classical key exchange %s, so a recording of the connection, "+
				"which carries volume keys, is readable once that exchange is broken. "+
				"Offer X25519MLKEM768 on the server, or set keyExchange to PostQuantumRequired to refuse it",
			s.cfg.Endpoint, exchange))
	}
	return nil
}

// joinPlaintext is the volume's name, prefixed with its length as two
// bytes, followed by the volume key.
func joinPlaintext(volume string, key []byte) []byte {
	b := make([]byte, 0, 2+len(volume)+len(key))
	b = binary.BigEndian.AppendUint16(b, uint16(len(volume)))
	b = append(b, volume...)
	return append(b, key...)
}

func splitPlaintext(b []byte) (string, []byte, error) {
	if len(b) < 2 {
		return "", nil, errors.New("the plaintext is truncated")
	}
	n := int(binary.BigEndian.Uint16(b))
	if len(b) != 2+n+volumeKeyBytes {
		return "", nil, fmt.Errorf("the plaintext is %d bytes, not a name of %d and a %d-byte key", len(b), n, volumeKeyBytes)
	}
	return string(b[2 : 2+n]), append([]byte(nil), b[2+n:]...), nil
}

// joinWrap is a version byte, the nonce and the tag each prefixed by its
// length in one byte, then the ciphertext. A server that returns the tag
// inside the ciphertext leaves the tag empty.
func joinWrap(nonce, tag, ciphertext []byte) ([]byte, error) {
	if len(nonce) == 0 || len(nonce) > 255 || len(tag) > 255 || len(ciphertext) == 0 {
		return nil, fmt.Errorf("a nonce of %d bytes, a tag of %d, and a ciphertext of %d",
			len(nonce), len(tag), len(ciphertext))
	}
	b := make([]byte, 0, 3+len(nonce)+len(tag)+len(ciphertext))
	b = append(b, wrapVersion, byte(len(nonce)))
	b = append(b, nonce...)
	b = append(b, byte(len(tag)))
	b = append(b, tag...)
	return append(b, ciphertext...), nil
}

func parseWrap(b []byte) (nonce, tag, ciphertext []byte, err error) {
	if len(b) < 3 || b[0] != wrapVersion {
		return nil, nil, nil, errors.New("it is not a wrap of this store's version")
	}
	n := int(b[1])
	if n == 0 {
		return nil, nil, nil, errors.New("it has no nonce")
	}
	if len(b) < 3+n {
		return nil, nil, nil, errors.New("it is truncated")
	}
	nonce, rest := b[2:2+n], b[2+n:]
	t := int(rest[0])
	if len(rest) < 1+t+1 {
		return nil, nil, nil, errors.New("it is truncated")
	}
	return nonce, rest[1 : 1+t], rest[1+t:], nil
}
