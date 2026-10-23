package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// fakeRootlessKit serves the port API on <dir>/containerd-rootless/api.sock.
func fakeRootlessKit(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rlk") // short path: unix socket names are length-limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.MkdirAll(filepath.Join(dir, "containerd-rootless"), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "containerd-rootless", "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return dir
}

func TestRlkDeletePortTreatsUnknownIDAsGone(t *testing.T) {
	for _, tc := range []struct {
		code    int
		body    string
		wantErr bool
	}{
		{http.StatusOK, "", false},
		{http.StatusNotFound, "", false},
		{http.StatusBadRequest, `{"message":"unknown id: 7390"}`, false},
		{http.StatusBadRequest, `{"message":"malformed request"}`, true},
		{http.StatusInternalServerError, `{"message":"boom"}`, true},
	} {
		dir := fakeRootlessKit(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete || r.URL.Path != "/v1/ports/7390" {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(tc.code)
			_, _ = w.Write([]byte(tc.body))
		})
		if err := rlkDeletePort(dir, 7390); (err != nil) != tc.wantErr {
			t.Errorf("status %d %s: err = %v, wantErr %v", tc.code, tc.body, err, tc.wantErr)
		}
	}
}

func TestRlkHasUDPPort(t *testing.T) {
	dir := fakeRootlessKit(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":3,"spec":{"proto":"tcp","parentPort":51820}},{"id":4,"spec":{"proto":"udp","parentPort":51820}}]`))
	})
	for id, want := range map[int]bool{4: true, 3: false, 7390: false} {
		if got, err := rlkHasUDPPort(dir, id, 51820); err != nil || got != want {
			t.Errorf("id %d: got %v err %v, want %v", id, got, err, want)
		}
	}
}
