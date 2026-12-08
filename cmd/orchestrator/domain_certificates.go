package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/eghansah/orchestrator/internal/control"
	"github.com/eghansah/orchestrator/internal/domaincert"
	internraft "github.com/eghansah/orchestrator/internal/raft"
)

// managedCertificateLoop runs only on the current leader. A failed renewal
// leaves the last certificate untouched and is retried on the next pass.
func managedCertificateLoop(ctx context.Context, peer *internraft.Peer, ctrl *control.Server) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		if peer.IsLeader() {
			for _, domain := range peer.State().Domains {
				if domain.CertificateSource != "openbao" || !domaincert.RenewalDue(domain.TLSCert, time.Now()) {
					continue
				}
				issueCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				applied := false
				bao, err := ctrl.BaoClient(issueCtx)
				if err == nil {
					updated, issueErr := domaincert.Issue(issueCtx, bao, domain)
					err = issueErr
					if err == nil && peer.IsLeader() {
						current, exists := peer.State().Domains[domain.ID]
						if exists && current.CertificateSource == "openbao" && current.Name == domain.Name &&
							current.PKIMount == domain.PKIMount && current.PKIRole == domain.PKIRole &&
							current.TLSCert == domain.TLSCert && current.CertTTLSeconds == domain.CertTTLSeconds {
							err = peer.ApplyDomain(updated)
							applied = err == nil
						}
					}
				}
				cancel()
				if err != nil {
					slog.Warn("managed domain certificate renewal failed", "domain", domain.Name, "err", err)
				} else if applied {
					slog.Info("managed domain certificate renewed", "domain", domain.Name)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
