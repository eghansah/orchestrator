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
}

func newTLSStreamLayer(bindAddr string, advertise net.Addr, cert tls.Certificate, trusted func(der []byte) bool) (*tlsStreamLayer, error) {
	verify := func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errors.New("raft peer presented no certificate")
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
	return &tlsStreamLayer{Listener: tls.NewListener(ln, server), advertise: advertise, client: client}, nil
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
	return conn, nil
}

// trustStore is <raft-data-dir>/trusted-peers.json: the node certificates
// this node accepts on the Raft transport in addition to those pinned in its
// current cluster state. It holds the leader a joining node authenticated
// over gRPC (before any log has replicated), and every member cert this node
// has seen in cluster state — a restarted follower has only its snapshot
// until it reconnects, and must still accept a leader that joined after it.
// Entries are only added; no flow removes a node certificate today.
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
