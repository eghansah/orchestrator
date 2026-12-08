package logforward

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// fakeLogs replays its lines newer than since, then follows until cancelled.
type fakeLogs struct {
	lines   []time.Time
	written chan struct{}
}

func (f *fakeLogs) FollowLogs(ctx context.Context, _ string, since time.Time, w io.Writer) error {
	for _, t := range f.lines {
		if !t.Before(since.Add(-time.Nanosecond)) { // inclusive, like nerdctl
			fmt.Fprintf(w, "%s line\n", t.Format(time.RFC3339Nano))
		}
	}
	f.written <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

type recordSink struct{ got []Entry }

func (s *recordSink) Send(_ context.Context, b []Entry) error {
	s.got = append(s.got, b...)
	return nil
}

func TestManagerFlushesAndResumes(t *testing.T) {
	dir := t.TempDir()
	src := &fakeLogs{written: make(chan struct{}, 1)}
	run := func() []Entry {
		sink := &recordSink{}
		m, err := NewManager(sink, src, "n1", dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(src.lines) == 0 {
			src.lines = []time.Time{m.pos.Since.Add(-time.Hour), m.pos.Since.Add(time.Millisecond)}
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); m.Run(ctx) }()
		m.Sync([]types.ActualContainer{{ContainerID: "c1", Name: "web"}})
		<-src.written
		cancel() // before the first periodic flush
		<-done
		return sink.got
	}

	if got := run(); len(got) != 1 || got[0].Labels["container"] != "web" {
		t.Fatalf("first run delivered %+v, want only the line after enabling", got)
	}
	src.lines = append(src.lines, src.lines[1].Add(time.Millisecond))
	if got := run(); len(got) != 1 || !got[0].Time.Equal(src.lines[2]) {
		t.Fatalf("after restart delivered %+v, want only the new line", got)
	}
}

func TestLokiAuth(t *testing.T) {
	var user, pass, tenant string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ = r.BasicAuth()
		tenant = r.Header.Get("X-Scope-OrgID")
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(file, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := NewLoki(srv.URL, Auth{Username: "u", PasswordFile: file, TenantID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Send(context.Background(), []Entry{{Line: "x"}}); err != nil {
		t.Fatal(err)
	}
	if user != "u" || pass != "s3cret" || tenant != "t1" {
		t.Errorf("got %q %q %q", user, pass, tenant)
	}
	if _, err := NewLoki(srv.URL, Auth{Username: "u"}); err == nil {
		t.Error("username without password file accepted")
	}
}
