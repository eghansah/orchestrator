// Package acmetest is a small in-process RFC 8555 CA for tests of ACME clients.
package acmetest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// CA is a small RFC 8555 server: enough for the x/crypto/acme client to
// register, order, answer an http-01 challenge and fetch a certificate. It
// checks the key authorization against what the test published.
type CA struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	accounts   map[string]string // account jwk (canonical) → account URL
	thumbs     map[string]string // account URL → jwk thumbprint
	orderOwner map[string]string // order id → account URL
	authzOK    map[string]bool
	authzBad   map[string]bool
	certDER    map[string][]byte
	authzName  map[string]string
	published  func(host, token string) (keyAuth string, ok bool)
	rootKey    *ecdsa.PrivateKey
	root       *x509.Certificate
	rootDER    []byte
	interKey   *ecdsa.PrivateKey
	inter      *x509.Certificate
	interDER   []byte

	NewAccounts    int
	NewOrders      int
	FailChallenges bool // reject every challenge
}

// New starts a CA. published returns the key authorization currently served for
// host/token on port 80, and whether anything is served there at all.
func New(t *testing.T, published func(host, token string) (string, bool)) *CA {
	t.Helper()
	f := &CA{t: t, accounts: map[string]string{}, thumbs: map[string]string{}, orderOwner: map[string]string{},
		authzOK: map[string]bool{}, authzBad: map[string]bool{}, certDER: map[string][]byte{}, authzName: map[string]string{}, published: published}
	f.rootKey, f.root, f.rootDER = newRoot(t, "Fake Root", nil, nil)
	f.interKey, f.inter, f.interDER = newRoot(t, "Fake Intermediate", f.root, f.rootKey)
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func newRoot(t *testing.T, cn string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*ecdsa.PrivateKey, *x509.Certificate, []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	signer, signKey := tmpl, key
	if parent != nil {
		signer, signKey = parent, parentKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return key, cert, der
}

// URL returns an absolute URL on the CA; URL("/directory") is the ACME directory.
func (f *CA) URL(path string) string { return f.srv.URL + path }

// Client trusts the CA's test certificate.
func (f *CA) Client() *http.Client { return f.srv.Client() }

func (f *CA) reply(w http.ResponseWriter, status int, loc string, body any) {
	w.Header().Set("Replay-Nonce", fmt.Sprintf("n%d", time.Now().UnixNano()))
	if loc != "" {
		w.Header().Set("Location", loc)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

// jws returns the decoded protected header and payload of a flattened JWS.
func (f *CA) jws(r *http.Request) (header map[string]json.RawMessage, payload []byte) {
	var env struct{ Protected, Payload string }
	if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
		f.t.Errorf("fake CA: bad JWS: %v", err)
		return nil, nil
	}
	prot, _ := base64.RawURLEncoding.DecodeString(env.Protected)
	payload, _ = base64.RawURLEncoding.DecodeString(env.Payload)
	_ = json.Unmarshal(prot, &header)
	return header, payload
}

func thumbprint(jwk map[string]string) string {
	canon := fmt.Sprintf(`{"crv":%q,"kty":%q,"x":%q,"y":%q}`, jwk["crv"], jwk["kty"], jwk["x"], jwk["y"])
	sum := sha256.Sum256([]byte(canon))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (f *CA) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	switch {
	case p == "/directory":
		f.reply(w, 200, "", map[string]string{"newNonce": f.URL("/nonce"), "newAccount": f.URL("/acct"), "newOrder": f.URL("/order")})
	case p == "/nonce":
		f.reply(w, 200, "", nil)
	case p == "/acct":
		hdr, _ := f.jws(r)
		var jwk map[string]string
		_ = json.Unmarshal(hdr["jwk"], &jwk)
		key := thumbprint(jwk)
		if u, ok := f.accounts[key]; ok {
			f.reply(w, 200, u, map[string]string{"status": "valid"})
			return
		}
		f.NewAccounts++
		u := f.URL(fmt.Sprintf("/acct/%d", f.NewAccounts))
		f.accounts[key], f.thumbs[u] = u, key
		f.reply(w, 201, u, map[string]string{"status": "valid"})
	case p == "/order":
		hdr, payload := f.jws(r)
		var kid string
		_ = json.Unmarshal(hdr["kid"], &kid)
		var req struct {
			Identifiers []struct{ Type, Value string }
		}
		_ = json.Unmarshal(payload, &req)
		f.NewOrders++
		id := fmt.Sprintf("%d", f.NewOrders)
		f.orderOwner[id] = kid
		f.authzName[id] = req.Identifiers[0].Value
		f.reply(w, 201, f.URL("/o/"+id), map[string]any{
			"status": "pending", "identifiers": req.Identifiers,
			"authorizations": []string{f.URL("/authz/" + id)}, "finalize": f.URL("/fin/" + id),
		})
	case strings.HasPrefix(p, "/authz/"):
		id := strings.TrimPrefix(p, "/authz/")
		f.jws(r)
		status := "pending"
		if f.authzOK[id] {
			status = "valid"
		} else if f.authzBad[id] {
			status = "invalid"
		}
		f.reply(w, 200, "", map[string]any{
			"status": status, "identifier": map[string]string{"type": "dns", "value": f.authzName[id]},
			"challenges": []map[string]string{
				{"type": "dns-01", "url": f.URL("/chal/x" + id), "token": "dnsdnsdnsdnsdnsdnsdnsdnsdnsdns", "status": "pending"},
				{"type": "http-01", "url": f.URL("/chal/" + id), "token": "tok" + strings.Repeat("A", 20) + id, "status": "pending"},
			},
		})
	case strings.HasPrefix(p, "/chal/"):
		id := strings.TrimPrefix(p, "/chal/")
		hdr, _ := f.jws(r)
		var kid string
		_ = json.Unmarshal(hdr["kid"], &kid)
		token := "tok" + strings.Repeat("A", 20) + id
		want := token + "." + f.thumbs[kid]
		got, ok := f.published(f.authzName[id], token)
		f.authzOK[id] = ok && got == want && !f.FailChallenges
		f.authzBad[id] = !f.authzOK[id]
		f.reply(w, 200, "", map[string]string{"type": "http-01", "url": f.URL(p), "token": token, "status": "processing"})
	case strings.HasPrefix(p, "/o/"):
		id := strings.TrimPrefix(p, "/o/")
		f.jws(r)
		status := "pending"
		if f.authzOK[id] {
			status = "ready"
		}
		f.reply(w, 200, f.URL(p), map[string]any{
			"status": status, "authorizations": []string{f.URL("/authz/" + id)}, "finalize": f.URL("/fin/" + id),
		})
	case strings.HasPrefix(p, "/fin/"):
		id := strings.TrimPrefix(p, "/fin/")
		_, payload := f.jws(r)
		var req struct{ CSR string }
		_ = json.Unmarshal(payload, &req)
		csrDER, _ := base64.RawURLEncoding.DecodeString(req.CSR)
		csr, err := x509.ParseCertificateRequest(csrDER)
		if err != nil || !f.authzOK[id] {
			f.reply(w, 403, "", map[string]string{"type": "urn:ietf:params:acme:error:orders", "detail": "not ready"})
			return
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: csr.Subject.CommonName},
			DNSNames: csr.DNSNames, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().AddDate(0, 0, 90),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, f.inter, csr.PublicKey, f.interKey)
		if err != nil {
			f.t.Errorf("fake CA sign: %v", err)
		}
		f.certDER[id] = der
		f.reply(w, 200, f.URL("/o/"+id), map[string]any{"status": "valid", "finalize": f.URL(p), "certificate": f.URL("/cert/" + id)})
	case strings.HasPrefix(p, "/cert/"):
		id := strings.TrimPrefix(p, "/cert/")
		f.jws(r)
		w.Header().Set("Replay-Nonce", "n")
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		for _, der := range [][]byte{f.certDER[id], f.interDER, f.rootDER} {
			_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: der})
		}
	default:
		_, _ = io.Copy(io.Discard, r.Body)
		http.NotFound(w, r)
	}
}
