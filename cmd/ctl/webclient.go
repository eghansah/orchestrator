package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/tlsutil"
)

// currentServer is the gRPC address in use. The web console serves the node's
// certificate unless an operator configured another one, so the pin saved for
// the gRPC address also verifies it.
var currentServer string

// webHTTPClient returns the client for a web console URL. https is accepted
// when the certificate matches the saved pin for the server, or verifies
// normally (a certificate from a public or installed CA). With
// --insecure-skip-verify nothing is checked, as for gRPC.
func webHTTPClient(base string) *http.Client {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" {
		return &http.Client{Timeout: 30 * time.Second}
	}
	pin, _ := resolveServerPin(currentServer)
	host := u.Hostname()
	cfg := &tls.Config{
		InsecureSkipVerify: true, // verified below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if insecureSkipVerify {
				return nil
			}
			if len(raw) == 0 {
				return errors.New("the web console presented no certificate")
			}
			if pin != "" && strings.EqualFold(tlsutil.CertPin(raw[0]), pin) {
				return nil
			}
			leaf, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			inter := x509.NewCertPool()
			for _, der := range raw[1:] {
				if c, err := x509.ParseCertificate(der); err == nil {
					inter.AddCert(c)
				}
			}
			if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Intermediates: inter}); err != nil {
				return fmt.Errorf("web console certificate is not trusted (no saved pin matches and it does not verify: %v); run ctl login --server %s --pin ... first", err, currentServer)
			}
			return nil
		},
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
}

// webDo calls the web console. token may be empty. A non-200 answer is an
// error carrying the server's message; the status code is returned either way.
func webDo(method, base, path, token, contentType string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequest(method, strings.TrimRight(base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := webHTTPClient(base).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode != http.StatusOK {
		return raw, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, apiErrorMessage(raw))
	}
	return raw, resp.StatusCode, nil
}

// apiErrorMessage unwraps {"error": "..."} and otherwise returns the text.
func apiErrorMessage(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(raw))
}

// isLoopbackURL reports whether a web URL points at this machine.
func isLoopbackURL(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
