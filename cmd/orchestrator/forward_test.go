package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestForwardRequestCannotChangeHost(t *testing.T) {
	ctx := context.Background()
	for _, path := range []string{"", "@evil.invalid/x", "http://evil.invalid/x", "evil.invalid", ":80/x"} {
		if req, err := forwardRequest(ctx, "GET", 40000, path); err == nil {
			t.Errorf("path %q accepted, host %q", path, req.URL.Host)
		}
	}
	for _, path := range []string{"/", "/a/b?x=1&y=%20", "//evil.invalid/x", "/@evil.invalid"} {
		req, err := forwardRequest(ctx, "GET", 40000, path)
		if err != nil {
			t.Errorf("path %q refused: %v", path, err)
			continue
		}
		if req.URL.Host != "127.0.0.1:40000" || req.URL.RequestURI() != path {
			t.Errorf("path %q became host %q uri %q", path, req.URL.Host, req.URL.RequestURI())
		}
	}
}

func TestForwardablePort(t *testing.T) {
	wls := map[string]types.Workload{
		"here":  {NodeID: "n1", PortAllocations: []types.PortAllocation{{AllocatedPort: 40000}}},
		"there": {NodeID: "n2", PortAllocations: []types.PortAllocation{{AllocatedPort: 40001}}},
	}
	for port, want := range map[uint32]bool{40000: true, 40001: false, 7948: false, 0: false} {
		if got := forwardablePort(wls, "n1", port); got != want {
			t.Errorf("forwardablePort(%d) = %v, want %v", port, got, want)
		}
	}
}

func TestForwardClientDoesNotFollowRedirects(t *testing.T) {
	srv := httptest.NewServer(http.RedirectHandler("http://evil.invalid/", http.StatusFound))
	defer srv.Close()
	res, err := forwardClient.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want the redirect itself", res.StatusCode)
	}
}

func TestWebServerLimitsBodies(t *testing.T) {
	read := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 32<<10)
		for {
			if _, err := r.Body.Read(buf); err != nil {
				if err.Error() == "http: request body too large" {
					w.WriteHeader(http.StatusRequestEntityTooLarge)
				}
				return
			}
		}
	})
	srv := newWebServer("", read)
	if srv.ReadHeaderTimeout == 0 || srv.IdleTimeout == 0 || srv.ReadTimeout == 0 {
		t.Fatal("web server is missing a timeout")
	}
	for _, c := range []struct {
		path    string
		size    int
		chunked bool
		want    int
	}{
		{"/api/auth/login", 100, false, 200},
		{"/api/auth/login", maxAuthBody + 1, false, 413},
		{"/console/api/auth/mfa", maxAuthBody + 1, true, 413},
		{"/api/import", maxAuthBody + 1, false, 200},
		{"/api/import", maxAPIBody + 1, true, 413},
	} {
		req := httptest.NewRequest("POST", c.path, strings.NewReader(strings.Repeat("a", c.size)))
		if c.chunked {
			req.ContentLength = -1
		}
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("%s with %d bytes = %d, want %d", c.path, c.size, w.Code, c.want)
		}
	}
}
