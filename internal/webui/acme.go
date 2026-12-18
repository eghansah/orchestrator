package webui

import (
	"encoding/json"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/acmecert"
	"github.com/eghansah/orchestrator/pkg/types"
)

// acmeRequest configures Let's Encrypt (or another ACME CA) for a domain.
type acmeRequest struct {
	Enabled   bool   `json:"enabled"`
	Email     string `json:"email"`
	Staging   bool   `json:"staging"`
	Directory string `json:"directory"`
	AcceptTOS bool   `json:"accept_tos"`
}

// directory resolves the ACME directory URL the request selects.
func (r acmeRequest) directory() string {
	switch {
	case r.Directory != "":
		return r.Directory
	case r.Staging:
		return acmecert.StagingDirectory
	}
	return acmecert.ProductionDirectory
}

// applyACMEConfig turns d into an ACME-managed domain that is issued on the
// leader's next pass. The current certificate stays in place until then.
func applyACMEConfig(d *types.Domain, req acmeRequest) error {
	if err := acmecert.ValidateName(d.Name); err != nil {
		return err
	}
	addr, err := mail.ParseAddress(req.Email)
	if err != nil || addr.Address != strings.TrimSpace(req.Email) {
		return &requestError{"a valid account email is required"}
	}
	if !req.AcceptTOS {
		return &requestError{"accept the CA's terms of service (accept_tos) to request certificates"}
	}
	dir := req.directory()
	if err := acmecert.ValidateDirectory(dir); err != nil {
		return &requestError{err.Error()}
	}
	if d.ACMEEmail != req.Email || d.ACMEDirectory != dir {
		d.ACMEAccountKey = "" // a different CA or contact needs its own account
	}
	d.CertificateSource = "acme"
	d.ACMEEmail, d.ACMEDirectory = req.Email, dir
	d.PKIMount, d.PKIRole, d.CertTTLSeconds = "", "", 0
	d.ACMEToken, d.ACMEKeyAuth, d.ACMELastError = "", "", ""
	d.ACMEFailures, d.ACMERetryAfter = 0, time.Time{}
	d.ACMEForceRenew = true
	return nil
}

// clearACME returns d to a manually managed domain, keeping its certificate.
func clearACME(d *types.Domain) {
	d.ACMEEmail, d.ACMEDirectory, d.ACMEAccountKey = "", "", ""
	d.ACMEToken, d.ACMEKeyAuth, d.ACMELastError = "", "", ""
	d.ACMELastAttempt, d.ACMERetryAfter = time.Time{}, time.Time{}
	d.ACMEFailures, d.ACMEForceRenew = 0, false
}

type requestError struct{ msg string }

func (e *requestError) Error() string { return e.msg }

// handleSetDomainACME turns ACME management on or off for an existing domain.
// Issuance happens asynchronously on the leader; poll the domain's status.
func (s *Server) handleSetDomainACME(w http.ResponseWriter, r *http.Request) {
	var req acmeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	d, ok := s.peer.State().Domains[r.PathValue("id")]
	if !ok {
		writeError(w, http.StatusNotFound, "domain not found")
		return
	}
	if !req.Enabled {
		if d.CertificateSource == "acme" {
			d.CertificateSource = "manual"
			clearACME(&d)
		}
	} else if err := applyACMEConfig(&d, req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.peer.ApplyDomain(d); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainToJSON(d))
}

// requestACMERenewal asks the leader to issue a new certificate on its next pass.
func (s *Server) requestACMERenewal(w http.ResponseWriter, d types.Domain) {
	d.ACMEForceRenew, d.ACMEFailures, d.ACMERetryAfter, d.ACMELastError = true, 0, time.Time{}, ""
	if err := s.peer.ApplyDomain(d); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainToJSON(d))
}

// acmeStatusJSON is what an operator needs to see why a certificate is not
// issued yet. It carries no key material.
type acmeStatusJSON struct {
	Email       string `json:"email"`
	Directory   string `json:"directory"`
	Pending     bool   `json:"pending"`
	Failures    uint32 `json:"failures,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	LastAttempt int64  `json:"last_attempt,omitempty"`
	RetryAfter  int64  `json:"retry_after,omitempty"`
}

func acmeStatus(d types.Domain) *acmeStatusJSON {
	if d.CertificateSource != "acme" {
		return nil
	}
	st := &acmeStatusJSON{
		Email: d.ACMEEmail, Directory: d.ACMEDirectory, Failures: d.ACMEFailures, LastError: d.ACMELastError,
		Pending: d.ACMEForceRenew || d.TLSCert == "",
	}
	if !d.ACMELastAttempt.IsZero() {
		st.LastAttempt = d.ACMELastAttempt.Unix()
	}
	if d.ACMERetryAfter.After(time.Now()) {
		st.RetryAfter = d.ACMERetryAfter.Unix()
	}
	return st
}
