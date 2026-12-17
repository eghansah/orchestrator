package webui

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	loginWindow       = 5 * time.Minute
	maxFailuresByUser = 10 // per source address and username
	maxFailuresByAddr = 50 // per source address, across usernames
)

// attemptLimiter counts failed sign-ins in fixed windows. An attempt is counted
// before it is checked, so that parallel requests cannot all slip under the
// limit, and handed back if it succeeds.
type attemptLimiter struct {
	mu      sync.Mutex
	entries map[string]*attempts
}

type attempts struct {
	count int
	reset time.Time
}

// take counts one attempt against key and reports whether it is within max.
func (l *attemptLimiter) take(key string, max int, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = map[string]*attempts{}
	}
	e, ok := l.entries[key]
	if !ok || now.After(e.reset) {
		if len(l.entries) >= 4096 {
			for k, old := range l.entries {
				if now.After(old.reset) {
					delete(l.entries, k)
				}
			}
		}
		e = &attempts{reset: now.Add(loginWindow)}
		l.entries[key] = e
	}
	if e.count >= max {
		return false
	}
	e.count++
	return true
}

func (l *attemptLimiter) giveBack(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.entries[key]; ok && e.count > 0 {
		e.count--
	}
}

// loginKeys identifies an attempt by the connecting address. Forwarding headers
// are ignored: the client chooses them.
func loginKeys(r *http.Request, username string) (addr, user string) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return host, host + "\x00" + strings.ToLower(username)
}

// allowAttempt counts a sign-in attempt. When it returns false it has already
// written the response; otherwise call succeeded if the credential was right.
func (s *Server) allowAttempt(w http.ResponseWriter, r *http.Request, username string) (succeeded func(), ok bool) {
	addr, user := loginKeys(r, username)
	now := time.Now()
	allowed := s.logins.take(addr, maxFailuresByAddr, now)
	if allowed && !s.logins.take(user, maxFailuresByUser, now) {
		s.logins.giveBack(addr)
		allowed = false
	}
	if !allowed {
		w.Header().Set("Retry-After", "300")
		writeError(w, http.StatusTooManyRequests, "too many failed attempts; try again in a few minutes")
		return nil, false
	}
	return func() {
		s.logins.giveBack(addr)
		s.logins.giveBack(user)
	}, true
}

// securityHeaders stops the console being framed or its responses cached and
// type-sniffed.
func securityHeaders(prefix string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		head := w.Header()
		head.Set("X-Content-Type-Options", "nosniff")
		head.Set("X-Frame-Options", "DENY")
		head.Set("Content-Security-Policy", "frame-ancestors 'none'")
		head.Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, prefix+"/api/") {
			head.Set("Cache-Control", "no-store")
		}
		h.ServeHTTP(w, r)
	})
}
