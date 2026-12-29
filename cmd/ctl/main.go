package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

const defaultServer = "localhost:7946"
const defaultWebBase = "http://localhost:7948"

// version is stamped at build time via -ldflags "-X main.version=...".
var version = "dev"

var (
	dialTimeout = 10 * time.Second
	adminToken  string // set in main() from --token flag / env / file
)

// tokenCreds attaches the admin token to every gRPC call as a Bearer header.
type tokenCreds struct{ token string }

func (t tokenCreds) GetRequestMetadata(_ context.Context, _ ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + t.token}, nil
}
func (t tokenCreds) RequireTransportSecurity() bool { return true }

func main() {
	server := defaultServer
	webBase := defaultWebBase
	var serverGiven bool
	var contextFlag string
	args := os.Args[1:]

	// Consume --server, --web, --token, and --version before the subcommand.
	for len(args) >= 1 {
		switch {
		case args[0] == "--version" || args[0] == "-version":
			fmt.Println(version)
			os.Exit(0)
		case (args[0] == "--server" || args[0] == "-server") && len(args) >= 2:
			server = args[1]
			serverGiven = true
			args = args[2:]
		case (args[0] == "--web" || args[0] == "-web") && len(args) >= 2:
			webBase = args[1]
			webExplicit = true
			args = args[2:]
		case (args[0] == "--context" || args[0] == "-context") && len(args) >= 2:
			contextFlag = args[1]
			args = args[2:]
		case (args[0] == "--token" || args[0] == "-token") && len(args) >= 2:
			adminToken = args[1]
			args = args[2:]
		case (args[0] == "--server-pin" || args[0] == "-server-pin") && len(args) >= 2:
			serverPin = args[1]
			args = args[2:]
		case (args[0] == "--data-dir" || args[0] == "-data-dir") && len(args) >= 2:
			dataDir = args[1]
			args = args[2:]
		case args[0] == "--json":
			jsonOutput = true
			args = args[1:]
		case args[0] == "--insecure-skip-verify" || args[0] == "-insecure-skip-verify":
			insecureSkipVerify = true
			args = args[1:]
		default:
			goto doneFlags
		}
	}
doneFlags:
	if len(args) == 0 {
		printUsage()
		os.Exit(0)
	}

	cmd, rest := args[0], args[1:]
	rest = stripJSONFlag(cmd, rest)

	// Answered before a context or token is read, so help works without either.
	if usage, ok := groupUsage[cmd]; ok && len(rest) > 0 && isHelp(rest[0]) {
		fmt.Println(usage)
		return
	}

	// Which cluster: --server and --web win, then the context (--context,
	// ORCHESTRATOR_CONTEXT, or the saved current one), then the defaults. These
	// commands manage contexts themselves or talk to no cluster.
	switch cmd {
	case "login", "context", "version", "help", "--help", "-h":
	default:
		if cfg, err := loadCtlConfig(); err == nil {
			ctx, err := pickContext(cfg, contextFlag, server, serverGiven)
			if err != nil {
				fail(exitNotFound, "%v", err)
			}
			if ctx.name != "" {
				activeContext, activeContextData = ctx.name, ctx.data
				if !serverGiven {
					server = ctx.data.Server
				}
				if !webExplicit && ctx.data.Web != "" {
					webBase = ctx.data.Web
				}
			}
		}
	}
	currentServer = server
	if adminToken == "" {
		adminToken = resolveToken()
	}
	if activeContext != "" && !jsonOutput && mutating[cmd] {
		fmt.Fprintf(os.Stderr, "context: %s (%s)\n", activeContext, server)
	}
	switch cmd {
	case "run":
		runContainerCmd(server, rest)
	case "stack":
		runStackCmd(server, rest)
	case "ps":
		psCmd(server, rest)
	case "nodes":
		nodesCmd(server, rest)
	case "rm":
		rmCmd(server, rest)
	case "doctor":
		doctorCmd(server, rest)
	case "inspect":
		inspectCmd(server, rest)
	case "logs":
		logsCmd(server, rest)
	case "exec":
		execCmd(server, rest)
	case "wait":
		waitCmd(server, rest)
	case "mcp":
		mcpCmd(server, rest)
	case "drain":
		drainCmd(server, rest)
	case "undrain":
		undrainCmd(server, rest)
	case "status":
		statusCmd(server, rest)
	case "ingress":
		ingressCmd(server, rest)
	case "deploy":
		deployCmd(server, rest)
	case "rollback":
		rollbackCmd(server, rest)
	case "app":
		appCmd(server, rest)
	case "service":
		serviceCmd(server, rest)
	case "secret":
		secretCmd(server, rest)
	case "deleted":
		deletedCmd(server, rest)
	case "config":
		configCmd(server, rest)
	case "cron":
		cronCmd(server, rest)
	case "bao":
		baoCmd(server, rest)
	case "network":
		networkCmd(server, rest)
	case "domain":
		domainCmd(webBase, rest)
	case "export":
		exportCmd(webBase, rest)
	case "import":
		importCmd(webBase, rest)
	case "login":
		loginCmd(server, webBase, rest)
	case "logout":
		logoutCmd(webBase, rest)
	case "context":
		contextCmd(rest)
	case "token":
		tokenCmd(webBase, rest)
	case "registry":
		registryCmd(webBase, rest)
	case "mtls":
		mtlsCmd(server, rest)
	case "mesh":
		meshCmd(webBase, rest)
	case "version":
		fmt.Println(version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "ctl: unknown command %q\n\n", cmd)
		printUsage()
		os.Exit(exitUsage)
	}
}

// groupUsage answers --help for commands that have no flag set of their own to
// do it: those taking a subcommand, and status.
var groupUsage = map[string]string{
	"app":      "Usage: ctl app <list|releases NAME|export NAME|cancel NAME|detach NAME|rm NAME [--yes]>",
	"deleted":  "Usage: ctl deleted list\n       ctl deleted restore NAME\n       ctl deleted delete NAME   (purged after 30 days)",
	"status":   "Usage: ctl status",
	"bao":      "Usage: ctl bao <status|unseal> [flags]",
	"config":   "Usage: ctl config <list|create|update|delete|get> [flags]",
	"context":  "Usage: ctl context <list|current|use|add|rm> [flags]",
	"cron":     "Usage: ctl cron <create|list|delete|pause|resume|run-now|status> [flags]",
	"domain":   "Usage: ctl domain <list|status|create|cert|renew|csr|import-cert> [flags]",
	"ingress":  "Usage: ctl ingress <list|create|delete> [flags]",
	"mesh":     "Usage: ctl mesh <cidr|set-cidr RANGE|status> [flags]",
	"mtls":     "Usage: ctl mtls <status|set|policy SERVICE|ca add|ca activate ID|ca retire ID> [flags]",
	"network":  "Usage: ctl network troubleshoot [flags]",
	"registry": "Usage: ctl registry <list|add|update|rm> [flags]",
	"secret":   "Usage: ctl secret <list|create|delete|set|unset> [flags]",
	"service":  "Usage: ctl service <list|create|delete> [flags]",
	"token":    "Usage: ctl token <list|create|revoke> [flags]",
}

func isHelp(arg string) bool {
	return arg == "help" || arg == "-h" || arg == "-help" || arg == "--help"
}

func printUsage() {
	fmt.Print(`ctl — orchestrator CLI

Usage:
  ctl [--server HOST:PORT] [--web URL] COMMAND [flags]

Commands:
  run     Submit a container workload
  stack   Submit a compose stack workload
  ps      List workloads
  nodes   List cluster nodes
  rm      Remove workloads by ID
  drain   Move workloads off a node and place nothing new on it
  undrain Let a drained node take workloads again
  status  Show full cluster state
  wait    Wait for a workload to be running
  doctor  Check that a deployment's prerequisites are in place (registry, OpenBao, DNS, ingress, TLS)
  inspect Explain why a workload is not running (placement error, service exits, health)
  logs    Read a workload's container output from the node that runs it
  exec    Run a one-off command inside a running workload
  mcp     Serve the cluster to an AI agent over MCP (stdio)
  ingress Manage ingress routing rules
  login   Sign in to a cluster (saves a revocable token), or save a server's pin
  logout  Revoke this context's token and delete the local copy
  context  List, switch, add or remove saved clusters
  token   List, create or revoke API tokens
  registry  List, add, update or remove the registry logins every node pulls with
  mtls    Workload mTLS: enforcement status, cluster settings, per-service policy
  mesh    Show or change the cluster's mesh range, and a node's mesh status
  domain  Manage domains and their TLS certificates (including Let's Encrypt)
  deploy  Deploy an app from a Compose file and follow it
  rollback Restore an earlier release of an app
  app     List apps and releases, or cancel a deploy
  service Manage named service endpoints (DNS + TCP proxy)
  secret  Manage cluster secrets
  config  Manage plaintext configuration values
  deleted List, restore or delete items in Deleted items
  cron    Manage scheduled cron jobs
  bao     Check OpenBao seal status and submit unseal key shares
  network Analyze this node's container networking and test connectivity
  export  Download a portable YAML cluster configuration bundle
  import  Apply a YAML cluster configuration bundle
  version Print the ctl version

Flags:
  --server HOST:PORT   orchestrator gRPC address (default: localhost:7946)
  --web URL            web console base URL for domain/export/import (default: http://localhost:7948)
  --context NAME       use a saved cluster (or ORCHESTRATOR_CONTEXT); see: ctl context list
  --token TOKEN        admin token (default: ORCHESTRATOR_TOKEN env or ~/.config/orchestrator/token)
  --server-pin PIN     expected server certificate pin (sha256:...); see 'ctl login'
  --data-dir DIR       local node data dir, for verifying localhost (default: ~/.local/share/orchestrator)
  --insecure-skip-verify  do not verify the server (the admin token goes to whoever answers)
  --version            print the ctl version and exit
  --json               print results and errors as JSON

Exit codes: 1 error, 2 usage, 3 auth, 4 not found, 5 rejected,
6 retry later, 7 workload failed, 8 still not running at --timeout.

Run 'ctl COMMAND --help' for per-command flags.
`)
}

// dial returns a gRPC connection and a ready ControlServiceClient. The
// server is verified by its certificate pin (see serverTLSConfig) before
// the admin token is sent. The caller is responsible for closing the
// connection.
func dial(server string) (*grpc.ClientConn, gen.ControlServiceClient) {
	tlsCfg, err := serverTLSConfig(server)
	if err != nil {
		die("%v", err)
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg))}
	if adminToken != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(tokenCreds{adminToken}))
	}
	conn, err := grpc.NewClient(server, opts...)
	if err != nil {
		die("connect to %s: %v", server, err)
	}
	return conn, gen.NewControlServiceClient(conn)
}

// resolveToken returns the admin token from environment or config file.
// Precedence: ORCHESTRATOR_TOKEN env → the context's token file (when a context
// is in use) → ~/.config/orchestrator/token.
func resolveToken() string {
	if t := os.Getenv("ORCHESTRATOR_TOKEN"); t != "" {
		return t
	}
	if activeContext != "" {
		// Never fall back to the default token file: it may belong to another cluster.
		tok, err := readTokenFile(activeContextData.TokenFile)
		if activeContextData.TokenFile == "" || err != nil || tok == "" {
			fmt.Fprintf(os.Stderr, "context %q has no token; sign in with: ctl --server %s login --context %s\n", activeContext, activeContextData.Server, activeContext)
			return ""
		}
		return tok
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(home, ".config", "orchestrator", "token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// reqCtx returns a context with a 10-second deadline, suitable for a single RPC.
func reqCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), dialTimeout)
}

// ── Shared formatters ─────────────────────────────────────────────────────────

func fmtPhase(p gen.WorkloadPhase) string {
	switch p {
	case gen.WorkloadPhase_PENDING:
		return "pending"
	case gen.WorkloadPhase_SCHEDULED:
		return "scheduled"
	case gen.WorkloadPhase_RUNNING:
		return "running"
	case gen.WorkloadPhase_STOPPED:
		return "stopped"
	case gen.WorkloadPhase_FAILED:
		return "failed"
	case gen.WorkloadPhase_REMOVING:
		return "removing"
	default:
		return "unknown"
	}
}

func fmtNodeStatus(s gen.NodeStatus) string {
	switch s {
	case gen.NodeStatus_HEALTHY:
		return "healthy"
	case gen.NodeStatus_DRAINING:
		return "draining"
	case gen.NodeStatus_UNREACHABLE:
		return "unreachable"
	default:
		return "unknown"
	}
}

func fmtAge(unixSec int64) string {
	if unixSec == 0 {
		return "—"
	}
	d := time.Since(time.Unix(unixSec, 0))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours()/24), int(d.Hours())%24)
	}
}

func fmtOrDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// workloadLabel extracts (kind, name) from a proto Workload for display.
func workloadLabel(wl *gen.Workload) (kind, name string) {
	switch s := wl.Spec.(type) {
	case *gen.Workload_Container:
		return "container", s.Container.Name
	case *gen.Workload_Stack:
		return "stack", s.Stack.Name
	}
	return "unknown", "—"
}
