package main

import (
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/eghansah/orchestrator/internal/tlsutil"
)

// Server verification. Node certificates are self-signed and not issued for
// hostnames, so ctl verifies a server by its certificate pin (see
// tlsutil.CertPin), never by chain or name. Pin sources, in order:
//
//  1. --server-pin sha256:...
//  2. a pin saved for this server by `ctl login --pin`
//  3. for an address of this machine (localhost or a local interface), the
//     local node's own certificate in its data directory
//
// A server matching none of them is refused during the TLS handshake, before
// any RPC — and so before the admin token — is sent.
var (
	serverPin          string // --server-pin
	insecureSkipVerify bool   // --insecure-skip-verify
	dataDir            string // --data-dir; locates the local node's certificate
)

// ctlConfig is ~/.config/orchestrator/ctl.json.
type ctlConfig struct {
	Pins     map[string]string     `json:"pins"` // server HOST:PORT → pin
	Current  string                `json:"current,omitempty"`
	Contexts map[string]ctlContext `json:"contexts,omitempty"`
}

func ctlConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "orchestrator", "ctl.json"), nil
}

func loadCtlConfig() (ctlConfig, error) {
	cfg := ctlConfig{Pins: map[string]string{}}
	path, err := ctlConfigPath()
	if err != nil {
		return cfg, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Pins == nil {
		cfg.Pins = map[string]string{}
	}
	return cfg, nil
}

func saveCtlConfig(cfg ctlConfig) error {
	path, err := ctlConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

// resolveServerPin returns the pin to verify server against, or "" when no
// source has one.
func resolveServerPin(server string) (string, error) {
	if serverPin != "" {
		if !tlsutil.ValidPin(serverPin) {
			return "", fmt.Errorf("--server-pin %q: expected sha256:<64 hex digits>", serverPin)
		}
		return serverPin, nil
	}
	cfg, err := loadCtlConfig()
	if err != nil {
		return "", err
	}
	if pin, ok := cfg.Pins[server]; ok {
		return pin, nil
	}
	if isLocalAddress(server) {
		return localNodePin()
	}
	return "", nil
}

// isLocalAddress reports whether server names this machine: localhost, a
// loopback IP, or an IP assigned to one of its interfaces.
func isLocalAddress(server string) bool {
	host, _, err := net.SplitHostPort(server)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// localNodePin reads the pin of the node certificate in dataDir, or returns
// "" when there is none (ctl on a machine that is not a node).
func localNodePin() (string, error) {
	dir := dataDir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil
		}
		dir = filepath.Join(home, ".local", "share", "orchestrator")
	}
	data, err := os.ReadFile(filepath.Join(dir, "node.crt"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return "", fmt.Errorf("%s: no PEM certificate", filepath.Join(dir, "node.crt"))
	}
	return tlsutil.CertPin(block.Bytes), nil
}

// serverTLSConfig returns the TLS config for talking to server.
func serverTLSConfig(server string) (*tls.Config, error) {
	if insecureSkipVerify {
		fmt.Fprintf(os.Stderr, "WARNING: --insecure-skip-verify: not verifying %s; the admin token is sent to whoever answers\n", server)
		return &tls.Config{InsecureSkipVerify: true}, nil //nolint:gosec // explicit, warned opt-out
	}
	pin, err := resolveServerPin(server)
	if err != nil {
		return nil, err
	}
	if pin == "" {
		return nil, fmt.Errorf("no certificate pin for %s; run `ctl --server %s login` to see its pin and save it, or put --server-pin or --insecure-skip-verify before the command", server, server)
	}
	return tlsutil.ClientTLSConfigPin(nil, pin), nil
}

// loginCmd saves a server's pin. Without --pin it fetches and shows the
// server's current pin for the operator to check out of band; it saves
// nothing then, since a pin learned over the same connection proves nothing.
func loginCmd(server, webBase string, args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	pin := fs.String("pin", "", "the server's certificate pin `sha256:...` (as printed in its log at startup)")
	var o loginOpts
	fs.StringVar(&o.context, "context", "", "sign in and save a context with this name")
	fs.StringVar(&o.user, "user", "", "sign in as this user (asks for the password); implies a context")
	fs.StringVar(&o.web, "web", "", "web console URL (default: derived from --server)")
	fs.StringVar(&o.role, "role", "admin", "token role: admin or readonly")
	fs.StringVar(&o.name, "token-name", "", "name for the token (default: ctl on <this host>)")
	fs.StringVar(&o.mfaCode, "mfa-code", "", "MFA code (asked for when needed)")
	fs.IntVar(&o.expiresDays, "expires-days", 90, "days until the token expires; 0 = never")
	fs.BoolVar(&o.use, "use", false, "make it the current context")
	fs.BoolVar(&o.keepOld, "keep-old", false, "do not revoke the context's previous token")
	fs.BoolVar(&o.passwordStdin, "password-stdin", false, "read the password from the first line of stdin")
	fs.BoolVar(&o.insecureHTTP, "insecure-http", false, "allow sending the password over plain http to a non-local address")
	_ = fs.Parse(args)
	credentials := o.context != "" || o.user != ""

	if credentials && *pin != "" {
		savePin(server, *pin)
	}
	if credentials {
		if pin, _ := resolveServerPin(server); pin == "" && !isLocalAddress(server) && !insecureSkipVerify {
			fail(exitRejected, "no saved certificate pin for %s; run `ctl --server %s login` to see it, check it against the node's startup log, then add --pin", server, server)
		}
		credentialLogin(server, webBase, o)
		return
	}

	if *pin == "" {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: dialTimeout}, "tcp", server, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // only reads the presented certificate
		if err != nil {
			die("connect to %s: %v", server, err)
		}
		defer conn.Close()
		certs := conn.ConnectionState().PeerCertificates
		if len(certs) == 0 {
			die("%s presented no certificate", server)
		}
		fmt.Printf("%s presents certificate %s\n", server, tlsutil.CertPin(certs[0].Raw))
		fmt.Println("Compare it with the pin in that node's startup log (\"TLS identity ready\"), then run:")
		fmt.Printf("  ctl --server %s login --pin %s\n", server, tlsutil.CertPin(certs[0].Raw))
		return
	}
	savePin(server, *pin)
	fmt.Printf("Saved pin for %s.\n", server)
}

// savePin proves the server holds the pinned certificate, then saves the pin.
func savePin(server, pin string) {
	if !tlsutil.ValidPin(pin) {
		die("--pin %q: expected sha256:<64 hex digits>", pin)
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: dialTimeout}, "tcp", server, tlsutil.ClientTLSConfigPin(nil, pin))
	if err != nil {
		die("verify %s: %v", server, err)
	}
	conn.Close()
	cfg, err := loadCtlConfig()
	if err != nil {
		die("%v", err)
	}
	cfg.Pins[server] = pin
	if err := saveCtlConfig(cfg); err != nil {
		die("save pin: %v", err)
	}
}
