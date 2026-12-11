package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fake is a minimal OpenBao. override replaces the reply for one path.
type fake struct {
	keys     []string
	override map[string]int // path -> status
	revoked  bool
	seen     []string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	f.seen = append(f.seen, path)
	if code, ok := f.override[path]; ok {
		w.Header().Set("Location", "https://elsewhere.invalid/")
		w.WriteHeader(code)
		return
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case path == "sys/wrapping/unwrap":
		reply(map[string]any{"data": map[string]string{"secret_id": "sid"}})
	case path == "auth/approle-workloads/login":
		reply(map[string]any{"auth": map[string]string{"client_token": "tok"}})
	case path == "auth/token/revoke-self":
		f.revoked = true
		w.WriteHeader(http.StatusNoContent)
	case path == "secret/metadata/orchestrator-workloads/shop.api/":
		reply(map[string]any{"data": map[string]any{"keys": f.keys}})
	case strings.HasPrefix(path, "secret/data/orchestrator-workloads/shop.api/"):
		reply(map[string]any{"data": map[string]any{"data": map[string]string{"value": "v-" + filepath.Base(path)}}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func setup(t *testing.T, f *fake) config {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	c := config{
		addr: srv.URL, caFile: filepath.Join(dir, "ca.pem"),
		authMount: "approle-workloads", kvMount: "secret", service: "shop.api",
		credsDir: filepath.Join(dir, "creds"), outDir: filepath.Join(dir, "out"),
		uid: os.Getuid(), gid: os.Getgid(),
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	must(t, os.WriteFile(c.caFile, ca, 0o400))
	must(t, os.Mkdir(c.credsDir, 0o700))
	must(t, os.Mkdir(c.outDir, 0o700))
	must(t, os.WriteFile(filepath.Join(c.credsDir, roleIDFile), []byte("rid\n"), 0o400))
	must(t, os.WriteFile(filepath.Join(c.credsDir, wrapTokenFile), []byte("wrap\n"), 0o400))
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	if len(entries) != 0 {
		t.Fatalf("%s not empty: %v", dir, entries)
	}
}

func TestRunWritesSecrets(t *testing.T) {
	f := &fake{keys: []string{"DB_PASS", "api.key"}}
	c := setup(t, f)
	n, err := run(context.Background(), c)
	must(t, err)
	if n != 2 || !f.revoked {
		t.Fatalf("n=%d revoked=%v", n, f.revoked)
	}
	for _, name := range f.keys {
		path := filepath.Join(c.outDir, name)
		got, err := os.ReadFile(path)
		must(t, err)
		info, err := os.Stat(path)
		must(t, err)
		if string(got) != "v-"+name || info.Mode().Perm() != 0o400 {
			t.Fatalf("%s: %q mode %v", name, got, info.Mode().Perm())
		}
	}
	assertEmpty(t, c.credsDir)
}

func TestRunFailsClosed(t *testing.T) {
	data := "secret/data/orchestrator-workloads/shop.api/"
	cases := map[string]*fake{
		"path traversal":   {keys: []string{"ok", "../x"}},
		"dot dot":          {keys: []string{".."}},
		"sub folder":       {keys: []string{"nested/"}},
		"one read denied":  {keys: []string{"a", "b"}, override: map[string]int{data + "b": 403}},
		"revoke fails":     {keys: []string{"a"}, override: map[string]int{"auth/token/revoke-self": 500}},
		"sealed":           {keys: []string{"a"}, override: map[string]int{"sys/wrapping/unwrap": 503}},
		"redirect refused": {keys: []string{"a"}, override: map[string]int{"sys/wrapping/unwrap": 307}},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			c := setup(t, f)
			if _, err := run(context.Background(), c); err == nil {
				t.Fatal("expected an error")
			}
			assertEmpty(t, c.outDir)
			assertEmpty(t, c.credsDir)
			loggedIn := f.override["sys/wrapping/unwrap"] == 0
			if loggedIn && f.override["auth/token/revoke-self"] == 0 && !f.revoked {
				t.Fatal("token not revoked")
			}
		})
	}
}

// otherCA returns a valid CA certificate unrelated to the test server's.
func otherCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestRunRequiredSecrets(t *testing.T) {
	list := "secret/metadata/orchestrator-workloads/shop.api/"
	empty := map[string]int{list: http.StatusNotFound}
	for name, tc := range map[string]struct {
		f       *fake
		require string
		want    int
		wantErr string
	}{
		"all present, extra written": {f: &fake{keys: []string{"A", "B", "C"}}, require: "A,B", want: 3},
		"some missing":               {f: &fake{keys: []string{"A"}}, require: "A,B,C", wantErr: "shop.api: B, C"},
		"required but none stored":   {f: &fake{override: empty}, require: "A", wantErr: "shop.api: A"},
		"nothing declared or stored": {f: &fake{override: empty}},
		"list denied":                {f: &fake{override: map[string]int{list: http.StatusForbidden}}, wantErr: "list secrets"},
	} {
		t.Run(name, func(t *testing.T) {
			c := setup(t, tc.f)
			c.require = tc.require
			n, err := run(context.Background(), c)
			if tc.wantErr == "" {
				must(t, err)
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err=%v, want %q", err, tc.wantErr)
				}
				assertEmpty(t, c.outDir)
			}
			if n != tc.want || !tc.f.revoked {
				t.Fatalf("n=%d revoked=%v", n, tc.f.revoked)
			}
		})
	}
}

func TestRunRejectsUntrustedServer(t *testing.T) {
	f := &fake{keys: []string{"a"}}
	c := setup(t, f)
	must(t, os.Remove(c.caFile))
	must(t, os.WriteFile(c.caFile, otherCA(t), 0o400))
	_, err := run(context.Background(), c)
	if err == nil || !strings.Contains(err.Error(), "certificate") || len(f.seen) != 0 {
		t.Fatalf("err=%v requests=%v", err, f.seen)
	}
}

func TestRetriesWhileSealed(t *testing.T) {
	calls := 0
	f := &fake{keys: []string{"a"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := setup(t, f)
	c.addr = srv.URL // same httptest certificate as the pinned CA
	c.retryFor = 5 * time.Second
	if _, err := run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	good := config{addr: "https://bao:8200", caFile: "ca", authMount: "a", kvMount: "secret", service: "shop.api"}
	must(t, good.validate())
	for name, mutate := range map[string]func(*config){
		"plain http":    func(c *config) { c.addr = "http://bao:8200" },
		"no ca":         func(c *config) { c.caFile = "" },
		"uppercase":     func(c *config) { c.service = "Billing" },
		"slash":         func(c *config) { c.service = "a/b" },
		"two dots":      func(c *config) { c.service = "a.b.c" },
		"trailing dash": func(c *config) { c.service = "a-" },
		"bad mount":     func(c *config) { c.kvMount = "../sys" },
		"no uid":        func(c *config) { c.uid = -1 },
		"bad require":   func(c *config) { c.require = "A,../x" },
	} {
		c := good
		mutate(&c)
		if c.validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestWriteSecretWithoutOwnerIsReadableByAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "K")
	must(t, writeSecret(path, "v", -1, -1))
	info, err := os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("mode = %v", info.Mode())
	}
}
