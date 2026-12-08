// Package logforward ships container log lines to a central destination,
// best-effort: it never applies backpressure to the workload being tailed.
// See docs/log-forwarding-design.md.
package logforward

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Entry is one log line.
type Entry struct {
	Labels map[string]string
	Time   time.Time
	Line   string
	// Source and Time identify the delivery position within a container's
	// log; Source is empty for lines with no timestamp of their own.
	Source string
}

// Sink delivers a batch of entries to a destination.
type Sink interface {
	Send(ctx context.Context, batch []Entry) error
}

// Loki pushes to Loki's JSON push API.
type Loki struct {
	auth   Auth
	url    string
	client *http.Client
}

// Auth holds optional credentials for a Loki behind authentication.
type Auth struct {
	Username     string // HTTP basic auth, with the password in PasswordFile
	PasswordFile string // re-read on every push, so it can be rotated in place
	TenantID     string // sent as X-Scope-OrgID
}

// NewLoki returns a sink for the Loki server at base, e.g. "http://loki:3100".
func NewLoki(base string, auth Auth) (*Loki, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("loki url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("loki url %q: want http(s)://host[:port]", base)
	}
	if (auth.Username == "") != (auth.PasswordFile == "") {
		return nil, fmt.Errorf("loki auth needs both a username and a password file")
	}
	if auth.PasswordFile != "" {
		if _, err := os.ReadFile(auth.PasswordFile); err != nil {
			return nil, fmt.Errorf("loki password file: %w", err)
		}
	}
	return &Loki{
		auth: auth,
		url:  strings.TrimRight(base, "/") + "/loki/api/v1/push",
		client: &http.Client{
			Timeout: 10 * time.Second,
			// A followed redirect would turn the push into a GET that "succeeds".
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

type lokiStream struct {
	Stream map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

// StatusError is a non-2xx response from the destination.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("loki push: HTTP %d: %s", e.Code, e.Body)
}

// Permanent reports whether resending the same batch cannot succeed.
func (e *StatusError) Permanent() bool {
	return e.Code >= 400 && e.Code < 500 && e.Code != http.StatusTooManyRequests
}

// Send groups the batch into one stream per label set and pushes it.
func (l *Loki) Send(ctx context.Context, batch []Entry) error {
	var streams []*lokiStream
	byLabels := make(map[string]*lokiStream)
	for _, e := range batch {
		key, err := json.Marshal(e.Labels) // map keys are marshalled sorted
		if err != nil {
			return err
		}
		s := byLabels[string(key)]
		if s == nil {
			s = &lokiStream{Stream: e.Labels}
			byLabels[string(key)] = s
			streams = append(streams, s)
		}
		s.Values = append(s.Values, [2]string{strconv.FormatInt(e.Time.UnixNano(), 10), e.Line})
	}
	body, err := json.Marshal(map[string]any{"streams": streams})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if l.auth.TenantID != "" {
		req.Header.Set("X-Scope-OrgID", l.auth.TenantID)
	}
	if l.auth.Username != "" {
		password, err := os.ReadFile(l.auth.PasswordFile)
		if err != nil {
			return fmt.Errorf("loki password file: %w", err)
		}
		req.SetBasicAuth(l.auth.Username, strings.TrimRight(string(password), "\r\n"))
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return fmt.Errorf("loki push: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return &StatusError{Code: resp.StatusCode, Body: strings.TrimSpace(string(msg))}
	}
	return nil
}
