package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/eghansah/orchestrator/internal/acmecert"
	"github.com/eghansah/orchestrator/internal/domaincert"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	acmeTick        = 15 * time.Second
	acmeAttemptTime = 4 * time.Minute
	// acmeMinSpacing keeps one process from retrying a domain faster than this
	// even when recording the outcome in Raft failed.
	acmeMinSpacing = time.Minute
)

// acmeChallengePropagation is how long a published challenge is given to reach
// every ingressd: the orchestrator rewrites ingress/config.json within 2 seconds
// of a state change and ingressd polls it every 2 seconds.
var acmeChallengePropagation = 10 * time.Second

// acmeHTTPClient talks to the ACME server; nil uses the default. Tests point it
// at a CA with a test certificate.
var acmeHTTPClient *http.Client

// acmeCertificateLoop issues and renews certificates for domains whose
// CertificateSource is "acme". It acts only on the leader. A failed attempt
// keeps the current certificate and is retried with backoff.
func acmeCertificateLoop(ctx context.Context, peer *internraft.Peer) {
	ticker := time.NewTicker(acmeTick)
	defer ticker.Stop()
	spacing := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !peer.IsLeader() {
			continue
		}
		for _, d := range peer.State().Domains {
			if ctx.Err() != nil || !peer.IsLeader() {
				break
			}
			if d.CertificateSource != "acme" {
				continue
			}
			now := time.Now()
			if !acmeDue(d, now) {
				if d.ACMEToken != "" { // left behind by an earlier leader
					_ = updateACMEDomain(peer, d.ID, func(cur *types.Domain) { cur.ACMEToken, cur.ACMEKeyAuth = "", "" })
				}
				continue
			}
			if next, ok := spacing[d.ID]; ok && now.Before(next) {
				continue
			}
			if err := peer.RequireProtocol(internraft.ACMEProtocol); err != nil {
				slog.Warn("ACME certificate waits for every node to be upgraded", "domain", d.Name, "err", err)
				spacing[d.ID] = now.Add(5 * time.Minute)
				continue
			}
			spacing[d.ID] = now.Add(acmeMinSpacing)
			issueACMEDomain(ctx, peer, d)
		}
	}
}

// acmeDue reports whether a domain should get a new certificate now.
func acmeDue(d types.Domain, now time.Time) bool {
	if d.CertificateSource != "acme" || !d.Enabled || now.Before(d.ACMERetryAfter) {
		return false
	}
	return d.ACMEForceRenew || domaincert.RenewalDueFor("acme", d.TLSCert, now)
}

var errACMEChanged = errors.New("domain is no longer managed by ACME")

// updateACMEDomain applies fn to the domain as it is now, so changes made by
// someone else while an order was running are not overwritten.
func updateACMEDomain(peer *internraft.Peer, id string, fn func(*types.Domain)) error {
	cur, ok := peer.State().Domains[id]
	if !ok || cur.CertificateSource != "acme" {
		return errACMEChanged
	}
	fn(&cur)
	return peer.ApplyDomain(cur)
}

func issueACMEDomain(ctx context.Context, peer *internraft.Peer, d types.Domain) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, acmeAttemptTime)
	defer cancel()

	res, err := acmecert.Issue(ctx, d, &raftPresenter{peer: peer, id: d.ID}, acmecert.Options{
		HTTPClient: acmeHTTPClient,
		SaveAccountKey: func(key string) error {
			return updateACMEDomain(peer, d.ID, func(cur *types.Domain) { cur.ACMEAccountKey = key })
		},
	})

	recordErr := updateACMEDomain(peer, d.ID, func(cur *types.Domain) {
		cur.ACMEToken, cur.ACMEKeyAuth = "", ""
		cur.ACMELastAttempt = started
		if cur.Name != d.Name || cur.ACMEDirectory != d.ACMEDirectory || cur.ACMEEmail != d.ACMEEmail {
			return // reconfigured meanwhile; the next pass starts over
		}
		if err != nil {
			cur.ACMELastError = err.Error()
			cur.ACMEFailures++
			cur.ACMERetryAfter = time.Now().Add(acmecert.Backoff(cur.ACMEFailures))
			return
		}
		cur.TLSCert, cur.TLSKey, cur.CSR = res.Chain, res.Key, res.CSR
		cur.ACMEAccountKey = res.AccountKey
		cur.ACMELastError, cur.ACMEFailures = "", 0
		cur.ACMERetryAfter, cur.ACMEForceRenew = time.Time{}, false
	})
	switch {
	case recordErr != nil:
		slog.Warn("ACME result could not be recorded", "domain", d.Name, "err", recordErr, "issue_err", err)
	case err != nil:
		slog.Warn("ACME certificate attempt failed; keeping the current certificate", "domain", d.Name, "err", err)
	default:
		slog.Info("ACME certificate issued", "domain", d.Name)
	}
}

// raftPresenter publishes a challenge in Raft, from where every node's
// ingressd config picks it up, then waits for it to propagate.
type raftPresenter struct {
	peer *internraft.Peer
	id   string
}

func (p *raftPresenter) Present(ctx context.Context, token, keyAuth string) error {
	if err := updateACMEDomain(p.peer, p.id, func(cur *types.Domain) {
		cur.ACMEToken, cur.ACMEKeyAuth = token, keyAuth
	}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return fmt.Errorf("waiting for the challenge to reach ingressd: %w", ctx.Err())
	case <-time.After(acmeChallengePropagation):
		return nil
	}
}
