// Package acmecert obtains certificates from an ACME server (Let's Encrypt)
// using the HTTP-01 challenge. It only talks ACME; publishing the challenge so
// that ingressd can answer it is the caller's job, through Presenter.
package acmecert

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/eghansah/orchestrator/internal/domaincert"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	// ProductionDirectory and StagingDirectory are Let's Encrypt's ACME endpoints.
	ProductionDirectory = "https://acme-v02.api.letsencrypt.org/directory"
	StagingDirectory    = "https://acme-staging-v02.api.letsencrypt.org/directory"

	// ChallengePath is where the CA fetches the key authorization.
	ChallengePath = "/.well-known/acme-challenge/"

	maxBackoff = 6 * time.Hour
	minBackoff = 5 * time.Minute
)

var (
	tokenRE   = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}$`)
	keyAuthRE = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}\.[A-Za-z0-9_-]{16,256}$`)
)

// ValidToken reports whether a challenge token and its key authorization are
// plain base64url text. They are written into the HAProxy configuration, so
// anything else is refused rather than escaped.
func ValidToken(token, keyAuth string) bool {
	return tokenRE.MatchString(token) && keyAuthRE.MatchString(keyAuth) && strings.HasPrefix(keyAuth, token+".")
}

// ValidateName accepts only names HTTP-01 can prove: a plain DNS name, not a
// wildcard (those need DNS-01) and not an IP address.
func ValidateName(name string) error {
	switch {
	case name == "" || strings.ContainsAny(name, "*_ /:"):
		return fmt.Errorf("%q cannot get an ACME certificate: only plain host names are supported (no wildcards)", name)
	case !strings.Contains(name, "."):
		return fmt.Errorf("%q cannot get an ACME certificate: it is not a public DNS name", name)
	case net.ParseIP(name) != nil:
		return fmt.Errorf("%q cannot get an ACME certificate: IP addresses are not supported", name)
	}
	return nil
}

// Presenter publishes an HTTP-01 challenge. Present returns once the challenge
// can be fetched from every ingress, or when ctx ends.
type Presenter interface {
	Present(ctx context.Context, token, keyAuth string) error
}

// Options configures Issue.
type Options struct {
	// HTTPClient talks to the ACME server; nil uses a client with a timeout.
	HTTPClient *http.Client
	// SaveAccountKey stores a newly generated account key before it is used, so
	// a crash cannot leave an account whose key was lost. Required when the
	// domain has no account key yet.
	SaveAccountKey func(keyPEM string) error
}

// Result is a validated certificate for the domain.
type Result struct {
	AccountKey string // PEM; the key that was used, new or existing
	Chain      string // PEM leaf followed by intermediates
	Key        string // PEM PKCS#8 private key of the leaf
	CSR        string // PEM
}

// ValidateDirectory accepts only https directory URLs.
func ValidateDirectory(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme != "https" {
		return fmt.Errorf("ACME directory must be an https URL")
	}
	return nil
}

// Issue runs one order for domain.Name. It never changes the domain; the
// caller stores the Result only on success.
func Issue(ctx context.Context, domain types.Domain, presenter Presenter, opts Options) (Result, error) {
	var res Result
	dir := domain.ACMEDirectory
	if dir == "" {
		dir = ProductionDirectory
	}
	if err := ValidateDirectory(dir); err != nil {
		return res, err
	}
	if domain.ACMEEmail == "" {
		return res, errors.New("ACME account email is required")
	}

	acctKey, acctPEM, err := loadOrCreateAccountKey(domain.ACMEAccountKey, opts.SaveAccountKey)
	if err != nil {
		return res, err
	}
	res.AccountKey = acctPEM

	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	client := &acme.Client{Key: acctKey, DirectoryURL: dir, HTTPClient: hc, UserAgent: "orchestrator-acme"}

	// Registering again with the same key returns the existing account and
	// leaves the client holding its key ID.
	_, err = client.Register(ctx, &acme.Account{Contact: []string{"mailto:" + domain.ACMEEmail}}, acme.AcceptTOS)
	if err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return res, fmt.Errorf("ACME account: %w", err)
	}

	order, err := client.AuthorizeOrder(ctx, acme.DomainIDs(domain.Name))
	if err != nil {
		return res, fmt.Errorf("ACME order: %w", err)
	}
	for _, authzURL := range order.AuthzURLs {
		if err := satisfy(ctx, client, presenter, authzURL); err != nil {
			return res, err
		}
	}
	if order, err = client.WaitOrder(ctx, order.URI); err != nil {
		return res, fmt.Errorf("ACME order not ready: %w", err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return res, fmt.Errorf("generate domain key: %w", err)
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: domain.Name}, DNSNames: []string{domain.Name},
	}, key)
	if err != nil {
		return res, fmt.Errorf("generate domain CSR: %w", err)
	}
	der, _, err := client.CreateCertFromOrder(ctx, order, csrDER, true)
	if err != nil {
		return res, fmt.Errorf("ACME finalize: %w", err)
	}
	var chain strings.Builder
	for _, c := range der {
		chain.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c}))
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return res, fmt.Errorf("encode domain key: %w", err)
	}
	res.Chain = chain.String()
	res.Key = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	res.CSR = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}))
	if err := domaincert.ValidateIssued(domain.Name, res.Chain, res.Key); err != nil {
		return res, fmt.Errorf("ACME certificate: %w", err)
	}
	return res, nil
}

func satisfy(ctx context.Context, client *acme.Client, presenter Presenter, authzURL string) error {
	authz, err := client.GetAuthorization(ctx, authzURL)
	if err != nil {
		return fmt.Errorf("ACME authorization: %w", err)
	}
	if authz.Status == acme.StatusValid {
		return nil
	}
	var chal *acme.Challenge
	for _, c := range authz.Challenges {
		if c.Type == "http-01" {
			chal = c
			break
		}
	}
	if chal == nil {
		return fmt.Errorf("ACME server offers no http-01 challenge for %s", authz.Identifier.Value)
	}
	keyAuth, err := client.HTTP01ChallengeResponse(chal.Token)
	if err != nil {
		return fmt.Errorf("ACME challenge response: %w", err)
	}
	if !ValidToken(chal.Token, keyAuth) {
		return errors.New("ACME server sent a malformed challenge token")
	}
	if err := presenter.Present(ctx, chal.Token, keyAuth); err != nil {
		return fmt.Errorf("publish ACME challenge: %w", err)
	}
	if _, err := client.Accept(ctx, chal); err != nil {
		return fmt.Errorf("ACME accept challenge: %w", err)
	}
	if _, err := client.WaitAuthorization(ctx, authz.URI); err != nil {
		return fmt.Errorf("ACME validation of %s failed (is port 80 reachable and the name pointing here?): %w", authz.Identifier.Value, err)
	}
	return nil
}

func loadOrCreateAccountKey(existing string, save func(string) error) (crypto.Signer, string, error) {
	if existing != "" {
		block, _ := pem.Decode([]byte(existing))
		if block == nil {
			return nil, "", errors.New("stored ACME account key is not valid PEM")
		}
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, "", fmt.Errorf("stored ACME account key: %w", err)
		}
		return key, existing, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("generate ACME account key: %w", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, "", err
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
	if save == nil {
		return nil, "", errors.New("no place to store a new ACME account key")
	}
	if err := save(keyPEM); err != nil {
		return nil, "", fmt.Errorf("store ACME account key: %w", err)
	}
	return key, keyPEM, nil
}

// Backoff is how long to wait after the given number of consecutive failures:
// 5 minutes, doubling up to 6 hours. It keeps a misconfigured domain well under
// Let's Encrypt's failed-validation limit.
func Backoff(failures uint32) time.Duration {
	if failures == 0 {
		return 0
	}
	d := minBackoff
	for i := uint32(1); i < failures && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}
