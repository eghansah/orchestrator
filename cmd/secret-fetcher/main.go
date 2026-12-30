// Command secret-fetcher runs once before a service starts. It logs in to
// OpenBao with that service's one-time credential, writes each of the
// service's secrets to its own file, revokes its token and exits.
//
// It uses only the standard library and is meant to be reviewable in one
// sitting. It must never print a secret value, token or credential.
// See docs/workload-secrets-design.md.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Credential files read from -creds and deleted immediately afterwards.
const (
	roleIDFile    = "role_id"
	wrapTokenFile = "wrap_token" // response-wrapped secret_id
)

const kvPrefix = "orchestrator-workloads"

var (
	// Service identities: "name" or "stack.service", lowercase because
	// AppRole role names are case-insensitive.
	identityRe = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?(\.[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?)?$`)
	// Secret names become file names. A leading dot is refused, which rules
	// out "." and ".." and keeps clear of our temporary files.
	secretNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	mountRe      = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

type config struct {
	addr, caFile, authMount, kvMount string
	service, credsDir, outDir        string
	require                          string // comma-separated secret names
	uid, gid                         int
	retryFor                         time.Duration
}

func main() {
	if filepath.Base(os.Args[0]) == helperName {
		runHelper()
	}
	var c config
	flag.StringVar(&c.addr, "addr", "", "OpenBao https:// address")
	flag.StringVar(&c.caFile, "ca", "", "PEM file holding the only CA to trust")
	flag.StringVar(&c.authMount, "auth-mount", "approle-workloads", "AppRole auth mount")
	flag.StringVar(&c.kvMount, "kv-mount", "secret", "KV v2 mount")
	flag.StringVar(&c.service, "service", "", "service identity")
	flag.StringVar(&c.require, "require", "", "comma-separated secret names that must exist")
	flag.StringVar(&c.credsDir, "creds", "/run/fetcher", "directory holding the credential files")
	flag.StringVar(&c.outDir, "out", "/run/secrets", "directory to write secrets to")
	flag.IntVar(&c.uid, "uid", -1, "owner of the secret files, which then get mode 0400; omit for mode 0444")
	flag.IntVar(&c.gid, "gid", -1, "group of the secret files; required with -uid")
	flag.DurationVar(&c.retryFor, "retry-for", 30*time.Second, "how long to wait for OpenBao to be reachable and unsealed")
	helperDir := flag.String("install-helper", "", "also copy the env helper into this directory")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), c.retryFor+time.Minute)
	defer cancel()
	n, err := run(ctx, c)
	if err == nil && *helperDir != "" {
		err = installHelper(*helperDir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "secret-fetcher:", err)
		os.Exit(1)
	}
	fmt.Printf("secret-fetcher: wrote %d secrets for %s\n", n, c.service)
}

// run fetches everything before writing anything, and removes what it wrote if
// a later step fails.
func run(ctx context.Context, c config) (count int, err error) {
	// Credentials first, so they are deleted even if the arguments are bad.
	roleID, wrapToken, err := consumeCredentials(c.credsDir)
	if err != nil {
		return 0, err
	}
	if err := c.validate(); err != nil {
		return 0, err
	}
	cl, err := newClient(c)
	if err != nil {
		return 0, err
	}

	var unwrapped struct {
		Data struct {
			SecretID string `json:"secret_id"`
		} `json:"data"`
	}
	if err := cl.call(ctx, http.MethodPost, "sys/wrapping/unwrap", wrapToken, nil, &unwrapped); err != nil {
		return 0, fmt.Errorf("unwrap secret_id: %w", err)
	}
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	creds := map[string]string{"role_id": roleID, "secret_id": unwrapped.Data.SecretID}
	if err := cl.call(ctx, http.MethodPost, "auth/"+c.authMount+"/login", "", creds, &login); err != nil {
		return 0, fmt.Errorf("log in: %w", err)
	}
	token := login.Auth.ClientToken
	if token == "" {
		return 0, errors.New("log in: no token returned")
	}

	var written []string
	defer func() {
		if revokeErr := cl.call(ctx, http.MethodPost, "auth/token/revoke-self", token, nil, nil); revokeErr != nil {
			err = errors.Join(err, fmt.Errorf("revoke token: %w", revokeErr))
		}
		if err != nil {
			for _, p := range written {
				os.Remove(p)
			}
			count = 0
		}
	}()

	secrets, err := cl.readAll(ctx, c, token)
	if err != nil {
		return 0, err
	}
	// 0755 so a non-root app can reach its files. The directory is not
	// chowned: the host user must stay able to clean it up.
	if err := os.Chmod(c.outDir, 0o755); err != nil {
		return 0, err
	}
	for name, value := range secrets {
		path := filepath.Join(c.outDir, name)
		if err := writeSecret(path, value, c.uid, c.gid); err != nil {
			return 0, fmt.Errorf("write %s: %w", name, err)
		}
		written = append(written, path)
	}
	return len(written), nil
}

func (c config) validate() error {
	u, err := url.Parse(c.addr)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("-addr must be an https:// URL")
	}
	switch {
	case c.caFile == "":
		return errors.New("-ca is required")
	case !identityRe.MatchString(c.service):
		return fmt.Errorf("invalid service identity %q", c.service)
	case !mountRe.MatchString(c.authMount) || !mountRe.MatchString(c.kvMount):
		return errors.New("invalid mount name")
	case (c.uid < 0) != (c.gid < 0):
		return errors.New("-uid and -gid go together")
	}
	for _, name := range c.required() {
		if !secretNameRe.MatchString(name) {
			return fmt.Errorf("unsafe secret name %q in -require", name)
		}
	}
	return nil
}

func (c config) required() []string {
	if c.require == "" {
		return nil
	}
	return strings.Split(c.require, ",")
}

// consumeCredentials reads both credential files and deletes them.
func consumeCredentials(dir string) (roleID, wrapToken string, err error) {
	values := make([]string, 2)
	for i, name := range []string{roleIDFile, wrapTokenFile} {
		path := filepath.Join(dir, name)
		raw, readErr := os.ReadFile(path)
		removeErr := os.Remove(path)
		if readErr != nil {
			err = errors.Join(err, readErr)
			continue
		}
		if removeErr != nil {
			err = errors.Join(err, removeErr)
		}
		values[i] = strings.TrimSpace(string(raw))
		if values[i] == "" {
			err = errors.Join(err, fmt.Errorf("%s is empty", path))
		}
	}
	return values[0], values[1], err
}

// writeSecret creates path atomically. With an owner only that user can read
// it (0400); without one (uid -1) any user in the container can (0444).
func writeSecret(path, value string, uid, gid int) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	if _, err = f.WriteString(value); err != nil {
		return err
	}
	// Mode first: changing it after giving the file away would need FOWNER.
	mode := os.FileMode(0o444)
	if uid >= 0 {
		mode = 0o400
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if uid >= 0 {
		if err = f.Chown(uid, gid); err != nil {
			return err
		}
	}
	if err = f.Sync(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// statusError is an unsuccessful reply from OpenBao.
type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return fmt.Sprintf("HTTP %d %.200s", e.code, e.msg) }

type client struct {
	base     string
	http     *http.Client
	deadline time.Time // no retries after this
}

// newClient trusts only the pinned CA, ignores proxy variables and follows no
// redirects, so a token cannot be sent anywhere but the configured address.
func newClient(c config) (*client, error) {
	pem, err := os.ReadFile(c.caFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificate in %s", c.caFile)
	}
	return &client{
		base: strings.TrimRight(c.addr, "/") + "/v1/",
		http: &http.Client{
			Timeout:       10 * time.Second,
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		deadline: time.Now().Add(c.retryFor),
	}, nil
}

// call performs one API request. It retries only when the server did not act
// on the request (connection refused, sealed, standby, rate limited), because
// the wrap token and secret_id work once.
func (cl *client) call(ctx context.Context, method, path, token string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	for {
		retry, err := cl.once(ctx, method, path, token, body, out)
		if err == nil || !retry || time.Now().After(cl.deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (cl *client) once(ctx context.Context, method, path, token string, body []byte, out any) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, method, cl.base+path, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := cl.http.Do(req)
	if err != nil {
		var op *net.OpError
		return errors.As(err, &op) && op.Op == "dial", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		var e struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(data, &e)
		retry = resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests
		return retry, &statusError{resp.StatusCode, strings.Join(e.Errors, "; ")}
	}
	if out == nil {
		return false, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		// The decoder's message can quote the body, which may hold a secret.
		return false, errors.New("invalid response from OpenBao")
	}
	return false, nil
}

// readAll lists the service's path and reads every secret under it. It fails
// before reading anything if a required name is not stored.
func (cl *client) readAll(ctx context.Context, c config, token string) (map[string]string, error) {
	dir := kvPrefix + "/" + c.service + "/"
	var list struct {
		Data struct {
			Keys []string `json:"keys"`
		} `json:"data"`
	}
	err := cl.call(ctx, http.MethodGet, c.kvMount+"/metadata/"+dir+"?list=true", token, nil, &list)
	// OpenBao answers 404 when nothing is stored under the path.
	var status *statusError
	if err != nil && !(errors.As(err, &status) && status.code == http.StatusNotFound) {
		return nil, fmt.Errorf("list secrets: %w", err)
	}
	var missing []string
	for _, name := range c.required() {
		if !slices.Contains(list.Data.Keys, name) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("required secrets not stored for %s: %s", c.service, strings.Join(missing, ", "))
	}
	secrets := make(map[string]string, len(list.Data.Keys))
	for _, name := range list.Data.Keys {
		if !secretNameRe.MatchString(name) {
			return nil, fmt.Errorf("unsafe secret name %q", name)
		}
		var kv struct {
			Data struct {
				Data struct {
					Value *string `json:"value"`
				} `json:"data"`
			} `json:"data"`
		}
		if err := cl.call(ctx, http.MethodGet, c.kvMount+"/data/"+dir+name, token, nil, &kv); err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if kv.Data.Data.Value == nil {
			return nil, fmt.Errorf("read %s: no \"value\" field", name)
		}
		secrets[name] = *kv.Data.Data.Value
	}
	return secrets, nil
}
