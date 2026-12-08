package baoclient

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSignCSRUsesPKIRole(t *testing.T) {
	c := New("https://bao.example.com", "test-token", "secret", "", false)
	c.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/pki/sign/ingress" || req.Header.Get("X-Vault-Token") != "test-token" {
			t.Fatalf("unexpected PKI request: %s %s", req.Method, req.URL)
		}
		body, _ := io.ReadAll(req.Body)
		for _, value := range []string{"csr", "common_name", "app.example.com", "24h0m0s"} {
			if !strings.Contains(string(body), value) {
				t.Fatalf("missing %q in request: %s", value, body)
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":{"certificate":"leaf","ca_chain":["intermediate","root"],"serial_number":"01"}}`)), Header: make(http.Header)}, nil
	})
	signed, err := c.SignCSR(context.Background(), "pki", "ingress", "csr", "app.example.com", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if signed.Certificate != "leaf" || len(signed.CAChain) != 2 || signed.SerialNumber != "01" {
		t.Fatalf("unexpected signing response: %+v", signed)
	}
	if _, err := c.SignCSR(context.Background(), "../pki", "ingress", "csr", "app.example.com", time.Hour); err == nil {
		t.Fatal("unsafe PKI mount accepted")
	}
}
