package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
)

// A context names one cluster: where to reach it and which token file to use.
// Contexts live in ctl.json next to the certificate pins. The token itself is
// never stored there; TokenFile points at a 0600 file under tokens/.
type ctlContext struct {
	Server    string `json:"server"`
	Web       string `json:"web,omitempty"`
	TokenFile string `json:"token_file,omitempty"`
}

var contextNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func validContextName(name string) error {
	if !contextNameRE.MatchString(name) {
		return fmt.Errorf("context name %q: use lowercase letters, digits, '.', '_' and '-' (at most 63 characters)", name)
	}
	return nil
}

// The context in effect for this run, if any.
var (
	activeContext     string     // name; "" when none
	activeContextData ctlContext // its settings
)

func tokensDir() (string, error) {
	cfgPath, err := ctlConfigPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(cfgPath), "tokens"), nil
}

// writeTokenFile stores a token for a context, readable by the owner only.
func writeTokenFile(name, token string) (string, error) {
	dir, err := tokensDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}

func readTokenFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// selectContext picks the context from --context, ORCHESTRATOR_CONTEXT or the
// saved current one. It returns "" when there is none.
func selectContext(flagName string, cfg ctlConfig) string {
	switch {
	case flagName != "":
		return flagName
	case os.Getenv("ORCHESTRATOR_CONTEXT") != "":
		return os.Getenv("ORCHESTRATOR_CONTEXT")
	}
	return cfg.Current
}

type pickedContext struct {
	name string
	data ctlContext
}

// pickContext decides which saved context, if any, this run uses. A context
// named explicitly that does not exist is an error; a stale current context is
// ignored so it cannot block every command. A context is not used when --server
// names a different cluster than the context's: its token belongs to its own
// cluster and must never be sent elsewhere.
func pickContext(cfg ctlConfig, flagName, server string, serverGiven bool) (pickedContext, error) {
	name := selectContext(flagName, cfg)
	if name == "" {
		return pickedContext{}, nil
	}
	c, ok := cfg.Contexts[name]
	switch {
	case !ok && (flagName != "" || os.Getenv("ORCHESTRATOR_CONTEXT") != ""):
		return pickedContext{}, fmt.Errorf("context %q is not defined (see: ctl context list)", name)
	case !ok:
		return pickedContext{}, nil
	case serverGiven && server != c.Server:
		return pickedContext{}, nil
	}
	return pickedContext{name: name, data: c}, nil
}

// mutating lists the commands that change a cluster. They name the context on
// stderr, so a command aimed at the wrong cluster is visible before it matters.
var mutating = map[string]bool{
	"run": true, "stack": true, "rm": true, "drain": true, "deploy": true, "rollback": true,
	"app": true, "secret": true, "config": true, "cron": true, "service": true,
	"ingress": true, "domain": true, "import": true, "deleted": true, "token": true, "bao": true, "mesh": true,
}

func contextCmd(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl context <list|current|use|add|rm> [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		contextListCmd()
	case "current":
		contextCurrentCmd()
	case "use":
		contextUseCmd(rest)
	case "add":
		contextAddCmd(rest)
	case "rm":
		contextRmCmd(rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl context: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func mustLoadConfig() ctlConfig {
	cfg, err := loadCtlConfig()
	if err != nil {
		die("%v", err)
	}
	return cfg
}

func contextListCmd() {
	cfg := mustLoadConfig()
	names := make([]string, 0, len(cfg.Contexts))
	for n := range cfg.Contexts {
		names = append(names, n)
	}
	sort.Strings(names)
	if jsonOutput {
		type row struct {
			Name    string `json:"name"`
			Server  string `json:"server"`
			Web     string `json:"web,omitempty"`
			Current bool   `json:"current"`
		}
		rows := []row{}
		for _, n := range names {
			c := cfg.Contexts[n]
			rows = append(rows, row{n, c.Server, c.Web, n == cfg.Current})
		}
		printJSON(rows)
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "\tNAME\tSERVER\tWEB")
	for _, n := range names {
		c := cfg.Contexts[n]
		mark := ""
		if n == cfg.Current {
			mark = "*"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", mark, n, c.Server, c.Web)
	}
	_ = tw.Flush()
}

func contextCurrentCmd() {
	cfg := mustLoadConfig()
	name := selectContext("", cfg)
	if name == "" {
		fail(exitNotFound, "no current context; run ctl login --context NAME, or ctl context use NAME")
	}
	c, ok := cfg.Contexts[name]
	if !ok {
		fail(exitNotFound, "context %q is not defined", name)
	}
	if jsonOutput {
		printJSON(map[string]string{"name": name, "server": c.Server, "web": c.Web})
		return
	}
	fmt.Println(name)
}

// contextUseCmd changes which cluster later commands go to. It needs a
// terminal: a script or an agent should name the context on each command with
// --context, so that nothing can redirect other commands behind their back.
func contextUseCmd(args []string) {
	fs := flag.NewFlagSet("context use", flag.ExitOnError)
	force := fs.Bool("force", false, "allow it without a terminal")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "Usage: ctl context use NAME [--force]") }
	name, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	if !*force && !stdinIsTerminal() {
		fail(exitRejected, "ctl context use changes the cluster every later command goes to, so it needs a terminal; pass --context %s on each command instead (or --force)", name)
	}
	cfg := mustLoadConfig()
	if _, ok := cfg.Contexts[name]; !ok {
		fail(exitNotFound, "context %q is not defined", name)
	}
	cfg.Current = name
	if err := saveCtlConfig(cfg); err != nil {
		die("save: %v", err)
	}
	report(nil, "now using context %s\n", name)
}

func contextAddCmd(args []string) {
	fs := flag.NewFlagSet("context add", flag.ExitOnError)
	server := fs.String("server", "", "gRPC address HOST:PORT")
	web := fs.String("web", "", "web console URL")
	tokenFile := fs.String("token-file", "", "file holding the token (copied to the ctl tokens folder)")
	use := fs.Bool("use", false, "make it the current context")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl context add NAME --server HOST:PORT [--web URL] [--token-file FILE] [--use]\nTo get a token by signing in, use ctl login --context NAME instead.")
		fs.PrintDefaults()
	}
	name, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if name == "" || *server == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	if err := validContextName(name); err != nil {
		fail(exitUsage, "%v", err)
	}
	c := ctlContext{Server: *server, Web: *web}
	if *tokenFile != "" {
		tok, err := readTokenFile(*tokenFile)
		if err != nil || tok == "" {
			fail(exitUsage, "read token file: %v", errors.Join(err))
		}
		path, err := writeTokenFile(name, tok)
		if err != nil {
			die("save token: %v", err)
		}
		c.TokenFile = path
	}
	cfg := mustLoadConfig()
	if cfg.Contexts == nil {
		cfg.Contexts = map[string]ctlContext{}
	}
	if old, ok := cfg.Contexts[name]; ok && c.TokenFile == "" {
		c.TokenFile = old.TokenFile
	}
	cfg.Contexts[name] = c
	if *use || cfg.Current == "" {
		cfg.Current = name
	}
	if err := saveCtlConfig(cfg); err != nil {
		die("save: %v", err)
	}
	report(nil, "context %s saved\n", name)
}

func contextRmCmd(args []string) {
	name, _ := splitName(args)
	if name == "" {
		fmt.Fprintln(os.Stderr, "Usage: ctl context rm NAME   (run ctl logout first to revoke its token)")
		os.Exit(exitUsage)
	}
	cfg := mustLoadConfig()
	c, ok := cfg.Contexts[name]
	if !ok {
		fail(exitNotFound, "context %q is not defined", name)
	}
	delete(cfg.Contexts, name)
	if cfg.Current == name {
		cfg.Current = ""
	}
	if err := saveCtlConfig(cfg); err != nil {
		die("save: %v", err)
	}
	if c.TokenFile != "" {
		_ = os.Remove(c.TokenFile)
	}
	if c.TokenFile != "" && !jsonOutput {
		fmt.Fprintf(os.Stderr, "removed %s and its token file; the token itself is still valid on the cluster until revoked (ctl token revoke)\n", name)
		return
	}
	report(nil, "removed %s\n", name)
}
