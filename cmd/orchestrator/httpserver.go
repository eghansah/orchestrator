package main

import (
	"net/http"
	"strings"
	"time"
)

const (
	// Without these a client that sends headers slowly, or idles, holds a
	// connection for ever.
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute

	maxAuthBody = 64 << 10 // unauthenticated: a username, password or code
	maxAPIBody  = 10 << 20 // compose files, certificates, import bundles
)

// newHTTPServer sets no whole-request or write timeout, which would cut off
// long uploads, downloads and upgraded connections through the ingress.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout}
}

// newWebServer also bounds request bodies and the time taken to send one.
func newWebServer(addr string, h http.Handler) *http.Server {
	srv := newHTTPServer(addr, limitBodies(h))
	srv.ReadTimeout = time.Minute
	return srv
}

func limitBodies(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(maxAPIBody)
		// Contains, not HasPrefix: the console may be served under --web-prefix.
		if strings.Contains(r.URL.Path, "/api/auth/") {
			limit = maxAuthBody
		}
		if r.ContentLength > limit {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		h.ServeHTTP(w, r)
	})
}
