package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/eghansah/orchestrator/internal/apitoken"
)

func printJSON(v any) {
	out, err := json.Marshal(v)
	if err != nil {
		die("encode output: %v", err)
	}
	fmt.Println(string(out))
}

func stdinIsTerminal() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

// webExplicit is true when --web was given on the command line.
var webExplicit bool

type loginOpts struct {
	context       string
	user          string
	web           string
	role          string
	name          string
	mfaCode       string
	expiresDays   int
	use           bool
	keepOld       bool
	passwordStdin bool
	insecureHTTP  bool
}

// defaultWebFor chooses the web console URL for a server when none was given:
// the explicit --web, the local console for a local node, otherwise https on
// the console's default port.
func defaultWebFor(server, webBase string) string {
	if webExplicit || isLocalAddress(server) {
		return webBase
	}
	host, _, err := net.SplitHostPort(server)
	if err != nil {
		return webBase
	}
	return "https://" + net.JoinHostPort(host, "7948")
}

// webSecurityError refuses to send a password over plain http to another machine.
func webSecurityError(web string, insecureHTTP bool) error {
	if strings.HasPrefix(web, "https://") || isLoopbackURL(web) || insecureHTTP {
		return nil
	}
	return fmt.Errorf("refusing to send a password to %s over plain http; serve the web console over HTTPS (--web-tls) and use an https:// address, or pass --insecure-http if you accept that the password can be read on the network", web)
}

func defaultContextName(server string) string {
	host, _, err := net.SplitHostPort(server)
	if err != nil {
		host = server
	}
	name := strings.ToLower(host)
	if validContextName(name) != nil {
		return "default"
	}
	return name
}

// credentialLogin signs in with a username and password, asks the cluster for
// a named API token and saves it for a context. Neither the password nor the
// short-lived web session is kept.
func credentialLogin(server, webBase string, o loginOpts) {
	web := o.web
	if web == "" {
		web = defaultWebFor(server, webBase)
	}
	if err := webSecurityError(web, o.insecureHTTP); err != nil {
		fail(exitRejected, "%v", err)
	}
	name := o.context
	if name == "" {
		name = defaultContextName(server)
	}
	if err := validContextName(name); err != nil {
		fail(exitUsage, "%v", err)
	}

	reader := bufio.NewReader(os.Stdin)
	user := o.user
	if user == "" {
		user = promptLine(reader, "Username: ")
	}
	var password string
	if o.passwordStdin {
		line, _ := reader.ReadString('\n')
		password = strings.TrimRight(line, "\r\n")
	} else {
		password = promptSecret("Password: ")
	}
	if user == "" || password == "" {
		fail(exitUsage, "a username and password are required")
	}

	session := signIn(web, user, password, o.mfaCode, reader)

	tokName := o.name
	if tokName == "" {
		host, _ := os.Hostname()
		tokName = "ctl on " + host
	}
	raw, _, err := webDo(http.MethodPost, web, "/api/tokens", session, "application/json",
		mustJSON(map[string]any{"name": tokName, "role": o.role, "expires_days": o.expiresDays}))
	if err != nil {
		_, _, _ = webDo(http.MethodPost, web, "/api/auth/logout", session, "", nil)
		fail(exitRejected, "create token: %v", err)
	}
	var made struct {
		ID        string `json:"id"`
		Role      string `json:"role"`
		ExpiresAt int64  `json:"expires_at"`
		Token     string `json:"token"`
	}
	if err := json.Unmarshal(raw, &made); err != nil || made.Token == "" {
		fail(exitError, "the server's answer had no token")
	}
	_, _, _ = webDo(http.MethodPost, web, "/api/auth/logout", session, "", nil) // the session is no longer needed

	cfg := mustLoadConfig()
	if cfg.Contexts == nil {
		cfg.Contexts = map[string]ctlContext{}
	}
	oldToken := ""
	if old, ok := cfg.Contexts[name]; ok && old.TokenFile != "" {
		oldToken, _ = readTokenFile(old.TokenFile)
	}
	path, err := writeTokenFile(name, made.Token)
	if err != nil {
		// Without a saved copy the token is useless; do not leave it around.
		_, _, _ = webDo(http.MethodPost, web, "/api/tokens/"+made.ID+"/revoke", made.Token, "", nil)
		die("save token: %v", err)
	}
	cfg.Contexts[name] = ctlContext{Server: server, Web: web, TokenFile: path}
	if o.use || cfg.Current == "" {
		cfg.Current = name
	}
	if err := saveCtlConfig(cfg); err != nil {
		die("save: %v", err)
	}

	// A new login replaces the old token for this context, unless told not to.
	if oldToken != "" && !o.keepOld && oldToken != made.Token {
		if id, ok := apitoken.ID(oldToken); ok {
			if _, code, err := webDo(http.MethodPost, web, "/api/tokens/"+id+"/revoke", made.Token, "", nil); err != nil && code != http.StatusNotFound && !jsonOutput {
				fmt.Fprintf(os.Stderr, "note: could not revoke the previous token %s: %v\n", id, err)
			}
		}
	}

	if jsonOutput {
		printJSON(map[string]any{"context": name, "server": server, "web": web, "user": user,
			"token_id": made.ID, "role": made.Role, "expires_at": made.ExpiresAt, "current": cfg.Current == name})
		return
	}
	fmt.Printf("Signed in to %s as %s. Token %s saved for context %q", server, user, made.ID, name)
	if made.ExpiresAt != 0 {
		fmt.Printf(" (expires %s)", time.Unix(made.ExpiresAt, 0).Format("2006-01-02"))
	}
	fmt.Println(".")
	if cfg.Current != name {
		fmt.Printf("Use it with --context %s, or make it the default with: ctl context use %s\n", name, name)
	}
	fmt.Printf("Revoke it any time with: ctl --context %s logout   (or ctl token revoke %s)\n", name, made.ID)
}

// signIn performs the password step and, when the account has MFA, the code
// step, and returns a short-lived web session token.
func signIn(web, user, password, mfaCode string, in *bufio.Reader) string {
	raw, _, err := webDo(http.MethodPost, web, "/api/auth/login", "", "application/json",
		mustJSON(map[string]string{"username": user, "password": password}))
	if err != nil {
		fail(exitAuth, "sign in: %v", err)
	}
	var step struct {
		Token        string `json:"token"`
		Status       string `json:"status"`
		PendingToken string `json:"pending_token"`
	}
	_ = json.Unmarshal(raw, &step)
	switch {
	case step.Token != "":
		return step.Token
	case step.Status == "mfa_setup":
		fail(exitRejected, "this account has not set up two-factor authentication yet; sign in to the web console once to enrol, then try again")
	case step.Status == "mfa_required" && step.PendingToken != "":
		code := mfaCode
		if code == "" {
			code = promptLine(in, "MFA code: ")
		}
		raw, _, err := webDo(http.MethodPost, web, "/api/auth/mfa", "", "application/json",
			mustJSON(map[string]string{"pending_token": step.PendingToken, "code": strings.TrimSpace(code)}))
		if err != nil {
			fail(exitAuth, "MFA: %v", err)
		}
		var done struct {
			Token string `json:"token"`
		}
		if json.Unmarshal(raw, &done) == nil && done.Token != "" {
			return done.Token
		}
	}
	fail(exitError, "unexpected answer from the web console")
	return ""
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		die("encode request: %v", err)
	}
	return b
}

func promptLine(in *bufio.Reader, label string) string {
	fmt.Fprint(os.Stderr, label)
	line, err := in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		die("read input: %v", err)
	}
	return strings.TrimSpace(line)
}

// promptSecret reads a line without echoing it. Without a terminal it refuses,
// so a password is never read from a pipe unless --password-stdin says so.
func promptSecret(label string) string {
	if !stdinIsTerminal() {
		fail(exitUsage, "no terminal to read the password from; use --password-stdin")
	}
	fmt.Fprint(os.Stderr, label)
	b, err := term.ReadPassword(int(syscall.Stdin))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		die("read password: %v", err)
	}
	return string(b)
}

// logoutCmd revokes the context's token on the cluster and deletes the local
// copy. The context entry stays, so signing in again is one command.
func logoutCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("logout", flag.ExitOnError)
	localOnly := fs.Bool("local-only", false, "delete the local token without revoking it on the cluster")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl [--context NAME] logout [--local-only]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if activeContext == "" {
		fail(exitNotFound, "no context in use; name one with --context")
	}
	if activeContextData.TokenFile == "" {
		fail(exitNotFound, "context %q has no saved token", activeContext)
	}
	token, err := readTokenFile(activeContextData.TokenFile)
	if err != nil {
		fail(exitNotFound, "read token: %v", err)
	}
	revoked := false
	if id, ok := apitoken.ID(token); ok && !*localOnly {
		_, code, err := webDo(http.MethodPost, webBase, "/api/tokens/"+id+"/revoke", token, "", nil)
		switch {
		case err == nil, code == http.StatusNotFound, code == http.StatusUnauthorized:
			revoked = true // revoked now, or already gone or no longer valid
		default:
			fail(exitRetryable, "could not revoke the token (%v); nothing was deleted. Fix the connection and retry, or use --local-only to forget it here (it stays valid on the cluster)", err)
		}
	}
	if err := os.Remove(activeContextData.TokenFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		die("delete token file: %v", err)
	}
	cfg := mustLoadConfig()
	c := cfg.Contexts[activeContext]
	c.TokenFile = ""
	cfg.Contexts[activeContext] = c
	if err := saveCtlConfig(cfg); err != nil {
		die("save: %v", err)
	}
	if jsonOutput {
		printJSON(map[string]any{"context": activeContext, "revoked": revoked})
		return
	}
	if revoked {
		fmt.Printf("Signed out of %s; the token was revoked.\n", activeContext)
	} else {
		fmt.Printf("Signed out of %s locally; the token was NOT revoked on the cluster.\n", activeContext)
	}
}
