package raft

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hashicorp/raft"
)

// tlsStreamLayer carries Raft over mutual TLS. Both ends present their node
// certificate and require the other's to be trusted: pinned in cluster
// state, or held in the local trust store (see trustStore). Certificates are
// self-signed and not issued for hostnames, so trust is by exact DER, never
// by chain or name.
type tlsStreamLayer struct {
	net.Listener
	advertise net.Addr
	client    *tls.Config
	revoked   func(der []byte) bool
}

func newTLSStreamLayer(bindAddr string, advertise net.Addr, cert tls.Certificate, trusted, revoked func(der []byte) bool) (*tlsStreamLayer, error) {
	verify := func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errors.New("raft peer presented no certificate")
		}
		if revoked(rawCerts[0]) {
			return errors.New("raft peer certificate belongs to a removed node")
		}
		if !trusted(rawCerts[0]) {
			return errors.New("raft peer certificate is not pinned in this cluster")
		}
		return nil
	}
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return nil, err
	}
	server := &tls.Config{
		Certificates:          []tls.Certificate{cert},
		ClientAuth:            tls.RequireAnyClientCert,
		VerifyPeerCertificate: verify,
		MinVersion:            tls.VersionTLS13,
	}
	client := &tls.Config{
		Certificates:          []tls.Certificate{cert},
		InsecureSkipVerify:    true, // verified by exact pin in VerifyPeerCertificate
		VerifyPeerCertificate: verify,
		MinVersion:            tls.VersionTLS13,
	}
	return &tlsStreamLayer{Listener: tls.NewListener(ln, server), advertise: advertise, client: client, revoked: revoked}, nil
}

// Addr is the address peers dial, which raft also records in its
// configuration.
func (s *tlsStreamLayer) Addr() net.Addr { return s.advertise }

// Dial connects to a peer and completes the handshake, so an untrusted peer
// fails here rather than on raft's first read.
func (s *tlsStreamLayer) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout}
	conn, err := tls.DialWithDialer(dialer, "tcp", string(address), s.client)
	if err != nil {
		return nil, fmt.Errorf("raft tls dial %s: %w", address, err)
	}
	return &revocableConn{Conn: conn, revoked: s.revoked}, nil
}

func (s *tlsStreamLayer) Accept() (net.Conn, error) {
	conn, err := s.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("raft: accepted connection is not TLS")
	}
	return &revocableConn{Conn: tlsConn, revoked: s.revoked}, nil
}

// revocableConn closes a connection once its peer is removed from the
// cluster: certificates are otherwise checked only during the handshake, and
// Raft keeps connections open.
type revocableConn struct {
	*tls.Conn
	revoked func(der []byte) bool
}

func (c *revocableConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b) // completes the handshake on first use
	if certs := c.ConnectionState().PeerCertificates; len(certs) > 0 && c.revoked(certs[0].Raw) {
		_ = c.Close()
		return 0, errors.New("raft peer was removed from the cluster")
	}
	return n, err
}

// trustStore is <raft-data-dir>/trusted-peers.json: the node certificates
// this node accepts on the Raft transport in addition to those pinned in its
// current cluster state. It holds the leader a joining node authenticated
// over gRPC (before any log has replicated), and every member cert this node
// has seen in cluster state — a restarted follower has only its snapshot
// until it reconnects, and must still accept a leader that joined after it.
// Entries are dropped only when their node is removed from the cluster.
type trustStore struct {
	path  string
	mu    sync.RWMutex
	certs map[string]bool // DER as string
}

func openTrustStore(dir string) (*trustStore, error) {
	ts := &trustStore{path: filepath.Join(dir, "trusted-peers.json"), certs: make(map[string]bool)}
	data, err := os.ReadFile(ts.path)
	if errors.Is(err, os.ErrNotExist) {
		return ts, nil
	}
	if err != nil {
		return nil, err
	}
	var ders [][]byte
	if err := json.Unmarshal(data, &ders); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ts.path, err)
	}
	for _, der := range ders {
		ts.certs[string(der)] = true
	}
	return ts, nil
}

func (ts *trustStore) contains(der []byte) bool {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.certs[string(der)]
}

// add records certificates, persisting only when something is new.
func (ts *trustStore) add(ders ...[]byte) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	changed := false
	for _, der := range ders {
		if len(der) > 0 && !ts.certs[string(der)] {
			ts.certs[string(der)] = true
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return ts.save()
}

// remove forgets the certificates drop accepts.
func (ts *trustStore) remove(drop func(der []byte) bool) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	changed := false
	for der := range ts.certs {
		if drop([]byte(der)) {
			delete(ts.certs, der)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return ts.save()
}

// save writes the store. The caller holds the lock.
func (ts *trustStore) save() error {
	all := make([][]byte, 0, len(ts.certs))
	for der := range ts.certs {
		all = append(all, []byte(der))
	}
	data, err := json.Marshal(all)
	if err != nil {
		return err
	}
	tmp := ts.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ts.path)
}
