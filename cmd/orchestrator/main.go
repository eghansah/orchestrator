package main

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/agent"
	"github.com/eghansah/orchestrator/internal/apitoken"
	"github.com/eghansah/orchestrator/internal/control"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/ingress"
	"github.com/eghansah/orchestrator/internal/ingresscfg"
	"github.com/eghansah/orchestrator/internal/localregistry"
	"github.com/eghansah/orchestrator/internal/logforward"
	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/internal/meshd"
	"github.com/eghansah/orchestrator/internal/meshidx"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/internal/observed"
	"github.com/eghansah/orchestrator/internal/proxycfg"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/systemservices"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/internal/webui"
	"github.com/eghansah/orchestrator/internal/wlmtls"
	"github.com/eghansah/orchestrator/pkg/types"
)

// version is stamped at build time via -ldflags "-X main.version=...".
// It is used as the ingressd image tag so each release is human-identifiable.
var version = "dev"

// meshNetworkName is the per-node nerdctl network managed containers attach to
// for a mesh IP. See docs/mesh-network.md.
const meshNetworkName = "mesh0"

// ── Config ────────────────────────────────────────────────────────────────────

type config struct {
	nodeID         string
	grpcAddr       string
	raftAddr       string
	webAddr        string
	webPrefix      string // URL prefix for the web console, e.g. "/console" (empty = root)
	ingressAddr    string // HTTP ingress proxy listen address; empty = disabled
	ingressTLSAddr string // HTTPS ingress proxy listen address; empty = disabled
	dnsAddr        string // DNS listen address; empty = disabled
	dataAddr       string // routable IP for container traffic; auto-detected if empty
	dataDir        string
	bootstrap      bool
	joinAddr       string // gRPC address of an existing node to join through
	joinToken      string // shared secret required to join the cluster
	joinPin        string // sha256 pin of the seed's certificate, from a TOKEN@sha256:PIN join string
	adminToken     string // bearer token required for all ControlService RPCs
	webPassword    string // password for the web console login form
	webDisableMFA  bool   // skip TOTP MFA for all logins when true
	webTLS         bool   // serve the web console over HTTPS
	webTLSCert     string // path to a PEM cert (chain) for the web console; empty = use the node's self-signed cert
	webTLSKey      string // path to the PEM private key matching webTLSCert
	// LDAP/AD auth
	ldapAddr           string
	ldapTLS            bool
	ldapInsecure       bool
	ldapBindDNTemplate string
	ldapBaseDN         string
	ldapUserFilter     string
	ldapGroupDN        string

	nerdctlBin     string
	namespace      string
	containerdAddr string // containerd socket path; auto-detected from XDG_RUNTIME_DIR if empty

	registryAddr  string // local container registry listen address; empty = disabled
	ingressdHTTP  string // host:port binding for ingressd HTTP  (e.g. 127.0.0.1:8080)
	ingressdHTTPS string // host:port binding for ingressd HTTPS (e.g. 127.0.0.1:8443)
	// ingressdProxyProtocol makes ingressd require a PROXY protocol header, as
	// sent by a host HAProxy server line with send-proxy.
	ingressdProxyProtocol bool

	mesh           bool   // enable the WireGuard mesh overlay
	meshListenPort int    // local UDP port for WireGuard (>= 1024)
	meshEndpoint   string // externally reachable WireGuard endpoint (host:port); default dataAddr:meshListenPort
	meshRoaming    bool   // take peers' addresses from their packets instead of keeping the configured ones
	meshBackend    string // "container" (default) or "netstack"
	meshCIDR       string // mesh address range for a new cluster; "" = meshcidr.Default
	checkMeshCIDR  string // --check-mesh-cidr: report overlaps with this host and exit
	nodeDeadAfter  time.Duration

	lokiURL  string // empty disables log forwarding
	lokiAuth logforward.Auth

	// Derived at runtime from embedded images, not from flags.
	ingressdImageTag       string // repo:tag the local registry serves, e.g. "ingressd:v1.4.0"
	ingressdImageDigest    string // manifest digest of the embedded image, e.g. "sha256:…"
	meshrouterdImageTag    string // repo:tag for the meshrouterd image
	meshrouterdImageDigest string // manifest digest of the embedded meshrouterd image
	nettestImageTag        string // repo:tag for the nettest connectivity-probe image
	nettestImageDigest     string // manifest digest of the embedded nettest image
	fetcherImageTag        string // repo:tag for the secret-fetcher image
	fetcherImageDigest     string // manifest digest of the embedded secret-fetcher image
	mtlsImageTag           string // repo:tag for the workload proxy image
	mtlsImageDigest        string // manifest digest of the embedded proxy image
	mtlsCIDR               string // private replica subnets are carved from this
}

func parseFlags() config {
	var cfg config
	var showVersion bool
	flag.BoolVar(&showVersion, "version", false, "print the version and exit")
	flag.StringVar(&cfg.lokiURL, "loki-url", "", "forward this node's container logs to Loki, e.g. http://loki:3100 (empty to disable)")
	flag.StringVar(&cfg.lokiAuth.Username, "loki-username", "", "basic auth username for Loki")
	flag.StringVar(&cfg.lokiAuth.PasswordFile, "loki-password-file", "", "file holding the basic auth password for Loki")
	flag.StringVar(&cfg.lokiAuth.TenantID, "loki-tenant", "", "Loki tenant ID (X-Scope-OrgID)")
	flag.StringVar(&cfg.nodeID, "node-id", "", "unique node identifier (default: hostname)")
	flag.StringVar(&cfg.grpcAddr, "grpc-addr", "127.0.0.1:7946", "gRPC listen address (host:port)")
	flag.StringVar(&cfg.raftAddr, "raft-addr", "127.0.0.1:7947", "Raft TCP listen address (host:port)")
	flag.StringVar(&cfg.dataDir, "data-dir", "", "persistent data directory (default: ~/.local/share/orchestrator)")
	flag.BoolVar(&cfg.bootstrap, "bootstrap", false, "bootstrap a new single-node cluster")
	flag.StringVar(&cfg.joinAddr, "join", "", "gRPC address of an existing cluster node to join")
	flag.StringVar(&cfg.joinToken, "join-token", "", "shared secret required to join the cluster")
	flag.StringVar(&cfg.adminToken, "admin-token", "", "bearer token for ControlService RPCs (auto-generated if bootstrapping)")
	flag.StringVar(&cfg.webPassword, "web-password", "", "password for web console login (auto-generated if bootstrapping)")
	flag.BoolVar(&cfg.webDisableMFA, "web-disable-mfa", false, "disable TOTP MFA for web console logins")
	flag.StringVar(&cfg.webAddr, "web-addr", "127.0.0.1:7948", "web console listen addresses, comma-separated; use 0.0.0.0:7948 with --web-tls to allow remote access (empty to disable)")
	flag.StringVar(&cfg.webPrefix, "web-prefix", "", "URL prefix for the web console, e.g. /console (empty = serve at root)")
	flag.BoolVar(&cfg.webTLS, "web-tls", false, "serve the web console over HTTPS (uses the node's self-signed cert unless --web-tls-cert/--web-tls-key are set)")
	flag.StringVar(&cfg.webTLSCert, "web-tls-cert", "", "path to a PEM certificate (chain) for the web console; requires --web-tls-key")
	flag.StringVar(&cfg.webTLSKey, "web-tls-key", "", "path to the PEM private key matching --web-tls-cert")
	flag.StringVar(&cfg.ingressAddr, "ingress-addr", ":8080", "HTTP ingress proxy listen address (empty to disable)")
	flag.StringVar(&cfg.ingressTLSAddr, "ingress-tls-addr", "", "HTTPS ingress proxy listen address, e.g. :8443 (empty to disable; uses domain TLS certs)")
	flag.StringVar(&cfg.dnsAddr, "dns-addr", "", "DNS listen address for svc.local zone, e.g. :5353 (empty to disable; any port ≥1024 works without root)")
	flag.StringVar(&cfg.dataAddr, "data-addr", "", "routable IP for container traffic (auto-detected if empty)")
	flag.StringVar(&cfg.nerdctlBin, "nerdctl", "nerdctl", "path to nerdctl binary")
	flag.StringVar(&cfg.namespace, "namespace", "orchestrator", "nerdctl namespace for managed containers")
	flag.StringVar(&cfg.containerdAddr, "containerd-addr", "", "containerd socket path (auto-detected from XDG_RUNTIME_DIR if empty)")
	flag.StringVar(&cfg.registryAddr, "registry-addr", "127.0.0.1:5000", "built-in local container registry listen address (empty to disable)")
	flag.StringVar(&cfg.ingressdHTTP, "ingressd-http", "127.0.0.1:8080", "host:port for ingressd HTTP bind, comma-separated for several (empty to disable ingressd auto-deploy)")
	flag.StringVar(&cfg.ingressdHTTPS, "ingressd-https", "127.0.0.1:8443", "host:port for ingressd HTTPS bind, comma-separated for several")
	flag.BoolVar(&cfg.ingressdProxyProtocol, "ingressd-proxy-protocol", true, "require the PROXY protocol on ingressd, as sent by a host HAProxy with send-proxy; set =false if clients or a proxy without it connect to ingressd directly")
	flag.BoolVar(&cfg.mesh, "mesh", false, "enable the userland WireGuard mesh overlay (see docs/mesh-network.md)")
	flag.IntVar(&cfg.meshListenPort, "mesh-listen-port", 51820, "local UDP port for the mesh WireGuard device (must be ≥1024)")
	flag.StringVar(&cfg.meshEndpoint, "mesh-endpoint", "", "externally reachable WireGuard endpoint host:port (default: data-addr:mesh-listen-port)")
	flag.BoolVar(&cfg.meshRoaming, "mesh-roaming", false, "let this node take a mesh peer's address from the packets it sends; only for peers whose --mesh-endpoint cannot be reached, such as behind NAT")
	flag.DurationVar(&cfg.nodeDeadAfter, "node-dead-after", 0, "let workloads move off a node that has sent no state report for this long, e.g. 10m (0 = never; drain or remove the node instead)")
	flag.StringVar(&cfg.mtlsCIDR, "mtls-cidr", "10.231.0.0/16", "range for the per-replica private networks of workload mTLS; node-local, never routed between nodes. It must not overlap any network this node's containers reach")
	flag.StringVar(&cfg.meshCIDR, "mesh-cidr", "", "mesh address range for a NEW cluster (default "+meshcidr.Default+"); ignored once any node has a mesh subnet. It must not overlap any network this node's containers reach")
	flag.StringVar(&cfg.checkMeshCIDR, "check-mesh-cidr", "", "check a mesh range against this host's networks, print any overlap, and exit (used by install.sh)")
	flag.StringVar(&cfg.meshBackend, "mesh-backend", "container", `WireGuard device backend: "container" (meshrouterd, default) or "netstack" (in-process userland)`)
	flag.StringVar(&cfg.ldapAddr, "ldap-addr", "", "LDAP/AD server address host:port (empty = use local password auth)")
	flag.BoolVar(&cfg.ldapTLS, "ldap-tls", false, "use implicit TLS when connecting to LDAP (LDAPS, typically port 636)")
	flag.BoolVar(&cfg.ldapInsecure, "ldap-insecure", false, "skip TLS certificate verification for LDAP (for self-signed certs)")
	flag.StringVar(&cfg.ldapBindDNTemplate, "ldap-bind-dn-template", "", "how to form the bind DN; %%s is replaced with the username (e.g. %%s@corp.com or uid=%%s,ou=users,dc=corp,dc=com)")
	flag.StringVar(&cfg.ldapBaseDN, "ldap-base-dn", "", "LDAP search base DN for group membership check, e.g. DC=corp,DC=com")
	flag.StringVar(&cfg.ldapUserFilter, "ldap-user-filter", "", "LDAP search filter with %%s for username; required when --ldap-group-dn is set (e.g. (sAMAccountName=%%s))")
	flag.StringVar(&cfg.ldapGroupDN, "ldap-group-dn", "", "optional: restrict login to members of this group DN")
	flag.Parse()

	if showVersion {
		fmt.Println(version)
		os.Exit(0)
	}
	if flag.NArg() > 0 {
		dieOnErr(fmt.Errorf("unexpected argument %q: orchestrator takes no positional arguments (did you mean -%s?)", flag.Arg(0), flag.Arg(0)), "parse flags")
	}

	if (cfg.webTLSCert == "") != (cfg.webTLSKey == "") {
		dieOnErr(fmt.Errorf("--web-tls-cert and --web-tls-key must be set together"), "parse flags")
	}

	if cfg.nodeID == "" {
		hostname, err := os.Hostname()
		dieOnErr(err, "get hostname")
		cfg.nodeID = hostname
	}
	if cfg.dataDir == "" {
		home, err := os.UserHomeDir()
		dieOnErr(err, "get home dir")
		cfg.dataDir = filepath.Join(home, ".local", "share", "orchestrator")
	}
	return cfg
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	cfg := parseFlags()
	if cfg.checkMeshCIDR != "" {
		os.Exit(checkMeshCIDRCommand(cfg.checkMeshCIDR, os.Stdout, os.Stderr))
	}
	// Auto-bootstrap when the data directory is fresh (no raft.db) and this
	// node is not joining an existing cluster. This lets a first-time deployment
	// work without any flags beyond what the user actually cares about.
	if !cfg.bootstrap && cfg.joinAddr == "" {
		raftDB := filepath.Join(cfg.dataDir, "raft", "raft.db")
		if _, err := os.Stat(raftDB); os.IsNotExist(err) {
			cfg.bootstrap = true
		}
	}
	if token, pin, ok := strings.Cut(cfg.joinToken, "@"); ok {
		if !tlsutil.ValidPin(pin) {
			dieOnErr(fmt.Errorf("--join-token %q: expected TOKEN or TOKEN@sha256:<64 hex digits>", "…@"+pin), "parse join string")
		}
		cfg.joinToken, cfg.joinPin = token, pin
	}
	cfg.joinToken = resolveJoinToken(cfg.dataDir, cfg.joinToken, cfg.bootstrap)
	cfg.adminToken = resolveAdminToken(cfg.dataDir, cfg.adminToken, cfg.bootstrap)
	cfg.webPassword = resolveWebPassword(cfg.dataDir, cfg.webPassword, cfg.bootstrap)
	if cfg.joinAddr != "" && cfg.adminToken == "" {
		dieOnErr(fmt.Errorf("joining a cluster requires --admin-token matching the existing cluster; refusing to start with an empty ControlService credential"), "validate join credentials")
	}
	if cfg.dataAddr == "" {
		cfg.dataAddr = detectDataIP()
	}

	// What other nodes are told, when we listen on every interface.
	grpcAdvertise := advertiseAddr(cfg.grpcAddr, cfg.dataAddr)
	raftAdvertise := advertiseAddr(cfg.raftAddr, cfg.dataAddr)

	logConfig(cfg)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// 1. TLS identity ---------------------------------------------------------
	tlsCert, err := tlsutil.LoadOrCreate(cfg.dataDir, cfg.nodeID)
	dieOnErr(err, "load/create TLS cert")
	ownCertDER := tlsutil.CertDER(tlsCert)
	slog.Info("TLS identity ready", "node-id", cfg.nodeID, "pin", tlsutil.CertPin(ownCertDER))
	if cfg.joinToken != "" {
		// TOKEN@PIN for operators adding nodes through this one; as secret as
		// the join-token file beside it.
		joinString := cfg.joinToken + "@" + tlsutil.CertPin(ownCertDER)
		if err := os.WriteFile(filepath.Join(cfg.dataDir, "join-string"), []byte(joinString+"\n"), 0o600); err != nil {
			slog.Warn("could not save join string", "err", err)
		}
	}
	if cfg.bootstrap && cfg.joinToken != "" {
		fmt.Printf("  Joining nodes require: --join-token %s@%s\n", cfg.joinToken, tlsutil.CertPin(ownCertDER))
		fmt.Printf("  (the @sha256 part lets them verify this node before sending the token)\n\n")
	}

	// 2. nerdctl client -------------------------------------------------------
	// Inject DNS IP + port only when DNS server is enabled so containers resolve svc.local.
	var nerdctlDNSIP string
	var nerdctlDNSPort uint32
	if cfg.dnsAddr != "" {
		nerdctlDNSIP = cfg.dataAddr
		nerdctlDNSPort = parseDNSPort(cfg.dnsAddr)
	}
	nc, err := nerdctl.NewClient(cfg.nerdctlBin, cfg.namespace, cfg.containerdAddr, cfg.dataDir, nerdctlDNSIP, nerdctlDNSPort)
	dieOnErr(err, "create nerdctl client")
	if cfg.mesh {
		nc.RequireMeshNetwork()
	}
	// Resolve cfg.containerdAddr to the address nc actually settled on (nc.NewClient
	// auto-detects when the flag is empty). reconcileIngressd/reconcileMeshRouter run
	// their own raw nerdctl invocations via cfg.containerdAddr rather than through nc,
	// so without this they'd leave it empty and let nerdctl fall back to its own
	// internal default detection — a separate code path from nc's, which can resolve
	// to a different address string. nerdctl hashes the address string to pick its
	// on-disk state directory, so containers created under one resolution and later
	// operated on under the other end up with split, inconsistent bookkeeping (e.g.
	// `nerdctl logs` failing with a missing log-config.json even though the container
	// is running and `nerdctl restart`/`inspect` work fine).
	cfg.containerdAddr = nc.Address()
	slog.Info("containerd socket", "address", cfg.containerdAddr)
	if stranded, err := nc.StrandedVolumes(); err != nil {
		slog.Warn("cannot check the nerdctl data roots", "err", err)
	} else {
		for _, v := range stranded {
			if v.Missing {
				slog.Error("volume data is outside the data root in use; workloads mounting it will not be started",
					"volume", v.Name, "data", v.Others, "expected", v.Current)
			}
		}
	}
	if err := nc.Probe(ctx); err != nil {
		slog.Error("nerdctl probe failed — is nerdctl installed in rootless mode?", "err", err)
		os.Exit(1)
	}
	slog.Info("nerdctl ready", "namespace", cfg.namespace)

	services, err := systemservices.New(cfg.dataDir)
	dieOnErr(err, "load system service preferences")

	// 2b. Built-in local registry (optional) ----------------------------------
	if cfg.registryAddr != "" {
		imageTag := "ingressd:" + sanitizeImageTag(version)
		reg, err := localregistry.New(localregistry.IngressdTar, imageTag)
		if err != nil {
			slog.Warn("local registry: failed to load ingressd image", "err", err)
			reg, _ = localregistry.New(nil, imageTag) // start empty
		}
		// Record what the registry actually serves so reconcileIngressd can pull
		// it by its readable tag and detect content changes by digest.
		cfg.ingressdImageTag = reg.ImageTag()
		cfg.ingressdImageDigest = reg.Digest()

		// Load the meshrouterd image into the same registry if it was embedded.
		meshTag := "meshrouterd:" + sanitizeImageTag(version)
		if dig, err := reg.Load(localregistry.MeshrouterdTar, meshTag); err != nil {
			slog.Warn("local registry: failed to load meshrouterd image", "err", err)
		} else if dig != "" {
			cfg.meshrouterdImageTag = meshTag
			cfg.meshrouterdImageDigest = dig
		}

		// Load the nettest image (network troubleshooter's connectivity probe)
		// into the same registry if it was embedded.
		nettestTag := "nettest:" + sanitizeImageTag(version)
		if dig, err := reg.Load(localregistry.NettestTar, nettestTag); err != nil {
			slog.Warn("local registry: failed to load nettest image", "err", err)
		} else if dig != "" {
			cfg.nettestImageTag = nettestTag
			cfg.nettestImageDigest = dig
		}
		// The secret-fetcher image delivers per-service workload secrets.
		fetcherTag := "secret-fetcher:" + sanitizeImageTag(version)
		if dig, err := reg.Load(localregistry.SecretFetcherTar, fetcherTag); err != nil {
			slog.Warn("local registry: failed to load secret-fetcher image", "err", err)
		} else if dig != "" {
			cfg.fetcherImageTag = fetcherTag
			cfg.fetcherImageDigest = dig
		}
		// The workload proxy image (HAProxy plus mtlsproxy).
		proxyTag := "mtlsproxy:" + sanitizeImageTag(version)
		if dig, err := reg.Load(localregistry.MtlsProxyTar, proxyTag); err != nil {
			slog.Warn("local registry: failed to load the workload proxy image", "err", err)
		} else if dig != "" {
			cfg.mtlsImageTag = proxyTag
			cfg.mtlsImageDigest = dig
		}
		regSrv := newHTTPServer(cfg.registryAddr, reg.Handler())
		go func() {
			slog.Info("local registry listening", "addr", cfg.registryAddr, "images", reg.ImageCount())
			if err := regSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("local registry error", "err", err)
			}
		}()
		defer regSrv.Shutdown(context.Background()) //nolint:errcheck

		// UI actions and recovery share persistent desired state and a lock.
		if cfg.ingressdHTTP != "" {
			registerIngressService(services, nc, cfg)
			go services.Run(ctx, "ingressd", 3*time.Second, systemServicePoll)
		}
	}

	// 3. Raft peer ------------------------------------------------------------
	peer, err := internraft.NewPeer(internraft.Config{
		NodeID:        cfg.nodeID,
		BindAddr:      cfg.raftAddr,
		AdvertiseAddr: raftAdvertise,
		DataDir:       filepath.Join(cfg.dataDir, "raft"),
		Bootstrap:     cfg.bootstrap,
		TLSCert:       &tlsCert,
	})
	dieOnErr(err, "create raft peer")
	slog.Info("raft peer started", "node-id", cfg.nodeID, "raft-addr", cfg.raftAddr)
	if cfg.joinToken == "" {
		slog.Warn("no join token configured; this node will refuse to admit new nodes if it becomes leader")
	}

	// 4. Agent ----------------------------------------------------------------
	stateCh := make(chan types.ActualWorkloadState, 4)
	observations := observed.NewStore()
	ag := agent.New(nc, agent.Config{
		Observe:      observations.Record,
		NodeID:       cfg.nodeID,
		Cluster:      peer,
		StateUpdates: stateCh,
	})
	ag.SetProblems(services.Problems)

	// 5. gRPC server ----------------------------------------------------------
	isPinned := pinnedInState(peer)

	ns := &nodeServer{
		Agent:      ag,
		observed:   observations,
		peer:       peer,
		nodeID:     cfg.nodeID,
		grpcAddr:   grpcAdvertise,
		joinToken:  cfg.joinToken,
		ownCertDER: ownCertDER,
	}
	nettestImage := localregistry.PinnedRef(cfg.registryAddr, cfg.nettestImageTag, cfg.nettestImageDigest)
	if ref := localregistry.PinnedRef(cfg.registryAddr, cfg.fetcherImageTag, cfg.fetcherImageDigest); ref != "" {
		ag.SetFetcherImage(ref)
	}
	ctrl := control.New(peer, cfg.nodeID, grpcAdvertise, tlsCert, ag, cfg.dataDir, nettestImage)
	ctrl.SetActualStates(observations.AllStates)
	if grpcAdvertise != cfg.grpcAddr {
		ctrl.DialSelfAt(loopbackAddr(cfg.grpcAddr))
	}

	// Workload mTLS: one proxy per replica. It does nothing until the cluster
	// sets a mode. See docs/workload-mtls.md.
	mtlsMgr, err := newMTLSManager(cfg, peer, nc, observations, ctrl, tlsCert)
	dieOnErr(err, "set up workload mTLS")
	ag.SetMTLS(mtlsMgr)
	ns.ctrl = ctrl

	// 5b. Web console (optional) ----------------------------------------------
	if cfg.webAddr != "" {
		webSrv := webui.New(peer, ctrl, ag, cfg.adminToken, cfg.webPassword, cfg.webPrefix, version, cfg.webDisableMFA, webui.LDAPConfig{
			Addr:           cfg.ldapAddr,
			UseTLS:         cfg.ldapTLS,
			Insecure:       cfg.ldapInsecure,
			BindDNTemplate: cfg.ldapBindDNTemplate,
			BaseDN:         cfg.ldapBaseDN,
			UserFilter:     cfg.ldapUserFilter,
			GroupDN:        cfg.ldapGroupDN,
		})
		webSrv.SetSystemServices(services)
		httpSrv := newWebServer("", webSrv.Handler())
		serve := httpSrv.Serve
		if cfg.webTLS {
			webCert := tlsCert
			if cfg.webTLSCert != "" {
				webCert, err = tls.LoadX509KeyPair(cfg.webTLSCert, cfg.webTLSKey)
				dieOnErr(err, "load web console TLS cert")
			}
			httpSrv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{webCert}}
			serve = func(l net.Listener) error { return httpSrv.ServeTLS(l, "", "") }
		}
		listenCtx, stopListening := context.WithCancel(context.Background())
		defer stopListening()
		for _, addr := range splitAddrs(cfg.webAddr) {
			go func() {
				err := listenAndServe(listenCtx, addr, serve)
				if err != nil && err != http.ErrServerClosed && listenCtx.Err() == nil {
					slog.Error("web console error", "addr", addr, "err", err)
				}
			}()
		}
		defer httpSrv.Shutdown(context.Background()) //nolint:errcheck
	}

	// 5c. Ingress proxy (optional) --------------------------------------------
	var proxy *ingress.Proxy
	if cfg.ingressAddr != "" || cfg.ingressTLSAddr != "" {
		proxy = ingress.New(peer, cfg.nodeID, tlsCert)
	}
	if cfg.ingressAddr != "" {
		ingressSrv := newHTTPServer(cfg.ingressAddr, proxy)
		go func() {
			slog.Info("ingress proxy listening", "addr", cfg.ingressAddr)
			if err := ingressSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("ingress proxy error", "err", err)
			}
		}()
		defer ingressSrv.Shutdown(context.Background()) //nolint:errcheck
	}
	if cfg.ingressTLSAddr != "" {
		ingressTLSSrv := newHTTPServer(cfg.ingressTLSAddr, proxy)
		ingressTLSSrv.TLSConfig = proxy.TLSConfig()
		go func() {
			slog.Info("ingress TLS proxy listening", "addr", cfg.ingressTLSAddr)
			if err := ingressTLSSrv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				slog.Error("ingress TLS proxy error", "err", err)
			}
		}()
		defer ingressTLSSrv.Shutdown(context.Background()) //nolint:errcheck
	}

	// 5d. Proxy config writer -------------------------------------------------
	// Write the initial config immediately, then re-write whenever Raft state changes.
	// proxyd watches this file and reloads; the orchestrator is not in the data path.
	_ = proxycfg.Write(cfg.dataDir, cfg.nodeID, cfg.dataAddr, cfg.dnsAddr, peer.State())
	go proxycfgWriteLoop(ctx, peer, observations, cfg.dataDir, cfg.nodeID, cfg.dataAddr, cfg.dnsAddr)

	// 5e. Ingress config writer ------------------------------------------------
	// Write <dataDir>/ingress/config.json; ingressd watches this file and drives HAProxy.
	_ = ingresscfg.Write(cfg.dataDir, peer.State(), nil) // no mesh data at cold start — intentional
	go ingresscfgWriteLoop(ctx, peer, observations, cfg.dataDir)

	// 5f. Mesh overlay (optional) ---------------------------------------------
	// The node owns its WireGuard identity and publishes its public key + endpoint
	// into cluster state; the leader assigns it a /24. meshd then keeps the local
	// WireGuard peer set in sync with the cluster. See docs/mesh-network.md.
	var meshMgr *meshd.Manager
	var meshRT *meshRuntime
	var meshPubKey, meshEndpoint string
	if cfg.mesh {
		if cfg.meshListenPort < 1024 {
			dieOnErr(fmt.Errorf("mesh-listen-port %d is below 1024 (rootless cannot bind privileged ports)", cfg.meshListenPort), "mesh config")
		}
		meshEndpoint = cfg.meshEndpoint
		if meshEndpoint == "" {
			meshEndpoint = fmt.Sprintf("%s:%d", cfg.dataAddr, cfg.meshListenPort)
		}
		var deviceFactory meshd.DeviceFactory
		switch cfg.meshBackend {
		case "netstack":
			deviceFactory = func(meshAddr string) (meshd.Device, error) {
				return meshd.NewNetstackDevice(meshAddr, meshd.DefaultMTU, cfg.meshRoaming)
			}
		default: // "container"
			deviceFactory = meshd.NewContainerDeviceFactory(cfg.dataDir)
		}
		mgr, err := meshd.NewManager(cfg.dataDir, meshEndpoint, cfg.meshListenPort, deviceFactory)
		dieOnErr(err, "create mesh manager")
		meshMgr = mgr
		meshPubKey = mgr.PublicKey()
		meshRT = newMeshRuntime(cfg, mgr)
		ag.SetMeshStatus(meshRT.Status)
		defer meshMgr.Close() //nolint:errcheck
		slog.Info("mesh overlay enabled", "endpoint", meshEndpoint, "pubkey", meshPubKey,
			"listen-port", cfg.meshListenPort, "backend", cfg.meshBackend)
	}

	// API tokens live in Raft, so any node can check them. Checked on every call:
	// a revoked token, or one whose owner was disabled, stops working at once.
	apiTokenRole := func(presented string) string {
		st := peer.State()
		if t, ok := apitoken.Verify(st.APITokens, st.Users, presented, time.Now()); ok {
			return t.Role
		}
		return ""
	}
	grpcSrv := newGRPCServerWithTokens(tlsCert, isPinned, cfg.adminToken, apiTokenRole, ns, ctrl, loadReadOnlyToken(cfg.dataDir, cfg.adminToken))

	lis, err := net.Listen("tcp", cfg.grpcAddr)
	dieOnErr(err, "listen "+cfg.grpcAddr)
	slog.Info("gRPC server listening", "addr", cfg.grpcAddr)

	// 6. Goroutines -----------------------------------------------------------

	go func() {
		if err := grpcSrv.Serve(lis); err != nil {
			slog.Error("gRPC serve error", "err", err)
		}
	}()

	logsDone := make(chan struct{})
	if cfg.lokiURL != "" {
		sink, err := logforward.NewLoki(cfg.lokiURL, cfg.lokiAuth)
		dieOnErr(err, "configure log forwarding")
		logs, err := logforward.NewManager(sink, nc, cfg.nodeID, filepath.Join(cfg.dataDir, "logforward"))
		dieOnErr(err, "start log forwarding")
		ag.SetLogSync(logs.Sync)
		go func() {
			defer close(logsDone)
			logs.Run(ctx)
		}()
	} else {
		close(logsDone)
	}

	go func() {
		if err := ag.Run(ctx); err != nil && err != context.Canceled {
			slog.Error("agent run error", "err", err)
		}
	}()

	go control.NewReconciler(ctrl, observations).WithNodeDeadAfter(cfg.nodeDeadAfter).Run(ctx)
	go control.NewDeployer(ctrl, observations).Run(ctx)

	cronSched := control.NewCronScheduler(ctrl)
	ctrl.SetCronScheduler(cronSched)
	go cronSched.Run(ctx)
	go managedCertificateLoop(ctx, peer, ctrl)
	go acmeCertificateLoop(ctx, peer)

	// Once we are leader, register this node in the cluster state.
	go selfRegisterLoop(ctx, peer, cfg.nodeID, grpcAdvertise, cfg.dataAddr, ownCertDER, meshPubKey, meshEndpoint, cfg.meshCIDR, cfg.mtlsImageTag != "")
	go mtlsMgr.Run(ctx)

	// Keep the local WireGuard peer set in sync with cluster state, and ensure the
	// per-node mesh0 nerdctl network exists so managed containers get mesh IPs.
	if meshMgr != nil {
		go meshMgr.Run(ctx, cfg.nodeID, func() map[string]types.Node { return peer.State().Nodes })
		meshDNS := cfg.dnsAddr != "" && cfg.meshBackend == "container" && cfg.meshrouterdImageTag != ""
		go meshNetworkLoop(ctx, peer, nc, services, cfg, meshRT, meshDNS)
		if cfg.meshBackend == "container" && cfg.meshrouterdImageTag != "" {
			registerMeshService(services, peer, nc, cfg)
			go services.Run(ctx, "meshrouterd", 3*time.Second, systemServicePoll)
		}
	}

	// Once we are leader, register the built-in local registry so the web UI
	// and other cluster components can discover it.
	if cfg.registryAddr != "" {
		go registryRegisterLoop(ctx, peer, cfg.nodeID, cfg.registryAddr)
	}

	// Share actual state with every node so each has complete mesh discovery.
	go stateReportLoop(ctx, peer, tlsCert, cfg.nodeID, grpcAdvertise, stateCh)

	// If joining an existing cluster, heartbeat the given node so the leader
	// can add us as a Raft voter and register us in the cluster state.
	if cfg.joinAddr != "" {
		go heartbeatLoop(ctx, peer, cfg.dataDir, tlsCert, ownCertDER, cfg.nodeID, grpcAdvertise, raftAdvertise, cfg.dataAddr, cfg.joinAddr, cfg.joinToken, cfg.joinPin, meshPubKey, meshEndpoint)
	}

	slog.Info("orchestrator running", "node-id", cfg.nodeID)
	<-ctx.Done()
	slog.Info("shutting down")

	// Hard-kill after 15 s so Ctrl+C always works even if a subsystem stalls.
	go func() {
		time.Sleep(15 * time.Second)
		slog.Warn("shutdown timed out; forcing exit")
		os.Exit(1)
	}()

	if err := peer.Shutdown(); err != nil {
		slog.Warn("raft shutdown error", "err", err)
	}
	grpcSrv.GracefulStop()
	<-logsDone // queued log lines are flushed before exit
}

// ── nodeServer ────────────────────────────────────────────────────────────────

// pinnedInState returns a check reporting whether certDER is the pinned
// certificate of a node registered in cluster state.
func pinnedInState(peer *internraft.Peer) func(certDER []byte) bool {
	return func(certDER []byte) bool {
		for _, n := range peer.State().Nodes {
			if bytes.Equal(n.TLSCert, certDER) {
				return true
			}
		}
		return false
	}
}

// newGRPCServer builds the node's gRPC server: TLS that requests (but does not
// verify) client certificates, plus unary and stream interceptors that require
// a pinned certificate for NodeService (except Heartbeat) and the admin bearer
// token for ControlService.
func newGRPCServer(cert tls.Certificate, isPinned func([]byte) bool, adminToken string, node gen.NodeServiceServer, ctrl gen.ControlServiceServer, readOnly ...string) *grpc.Server {
	return newGRPCServerWithTokens(cert, isPinned, adminToken, nil, node, ctrl, readOnly...)
}

// newGRPCServerWithTokens is newGRPCServer that also accepts the cluster's API
// tokens, which lookup resolves.
func newGRPCServerWithTokens(cert tls.Certificate, isPinned func([]byte) bool, adminToken string, lookup tlsutil.TokenLookup, node gen.NodeServiceServer, ctrl gen.ControlServiceServer, readOnly ...string) *grpc.Server {
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsutil.ServerTLSConfig(cert))),
		grpc.ChainUnaryInterceptor(
			tlsutil.NodeAuthInterceptor(isPinned),
			tlsutil.ControlAuthInterceptorLookup(adminToken, lookup, readOnly...),
		),
		grpc.ChainStreamInterceptor(
			tlsutil.NodeAuthStreamInterceptor(isPinned),
			tlsutil.ControlAuthStreamInterceptorLookup(adminToken, lookup, readOnly...),
		),
	)
	gen.RegisterNodeServiceServer(srv, node)
	gen.RegisterControlServiceServer(srv, ctrl)
	return srv
}

// nodeServer wraps agent.Agent and overrides Heartbeat with Raft membership logic.
type nodeServer struct {
	ctrl *control.Server

	*agent.Agent
	peer       *internraft.Peer
	observed   *observed.Store // what every node reports
	nodeID     string          // this node
	grpcAddr   string
	joinToken  string // empty = no new nodes admitted; non-empty = enforced
	ownCertDER []byte // returned in HeartbeatResponse so joining nodes can pin us
}

func (ns *nodeServer) Heartbeat(ctx context.Context, req *gen.HeartbeatRequest) (*gen.HeartbeatResponse, error) {
	if req.NodeId == "" || req.Address == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id and address are required")
	}

	// The certificate the caller actually holds — the claimed req.TlsCert is
	// only accepted when it matches, so a token holder cannot pin a
	// certificate it does not possess.
	presented := tlsutil.PeerCertDER(ctx)
	if len(presented) == 0 {
		return nil, status.Error(codes.Unauthenticated, "mTLS client certificate required")
	}
	if len(req.TlsCert) > 0 && !bytes.Equal(req.TlsCert, presented) {
		return nil, status.Error(codes.Unauthenticated, "tls_cert does not match the certificate presented on the connection")
	}

	if ns.peer.IsRevoked(presented) {
		return nil, status.Error(codes.PermissionDenied, "this node was removed from the cluster")
	}

	// Enforce join token when configured. Constant-time compare prevents timing attacks.
	if ns.joinToken != "" {
		if subtle.ConstantTimeCompare([]byte(req.JoinToken), []byte(ns.joinToken)) != 1 {
			return nil, status.Error(codes.Unauthenticated, "invalid or missing join token")
		}
	}

	// When we are the leader, register unknown callers in the cluster state
	// and admit them as Raft voters.
	if ns.peer.IsLeader() {
		state := ns.peer.State()
		if existing, known := state.Nodes[req.NodeId]; known {
			// A registered node ID may only be claimed by the holder of its
			// pinned certificate.
			if !bytes.Equal(existing.TLSCert, presented) {
				return nil, status.Errorf(codes.Unauthenticated, "node %q is registered with a different certificate", req.NodeId)
			}
			if existing.Address != req.Address {
				slog.Warn("heartbeat from known node with mismatched address — ignoring",
					"node", req.NodeId, "registered", existing.Address, "received", req.Address)
			}
			if r := req.Resources; r != nil && ns.peer.IsLeader() {
				res := types.NodeResources{CPUCores: r.CpuCores, MemoryBytes: r.MemoryBytes, DiskBytes: r.DiskBytes}
				if _, err := ns.peer.UpdateNodeResources(req.NodeId, res); err != nil {
					slog.Warn("node resources update failed", "node", req.NodeId, "err", err) // the next heartbeat retries
				}
			}
			// Mesh identity is node-owned: refresh it from the authenticated
			// caller's facts. Addresses and leader-assigned fields stay put.
			if err := refreshMeshFacts(ns.peer, req.NodeId, req.MeshPubKey, req.MeshEndpoint); err != nil {
				return nil, err
			}
		} else {
			// Without a join token there is no way to authenticate a new
			// member, so admit nobody rather than everybody.
			if ns.joinToken == "" {
				return nil, status.Error(codes.PermissionDenied, "this leader has no join token configured; new nodes cannot be admitted")
			}
			// An older build would silently drop state it does not know.
			if req.ProtocolVersion < types.ProtocolVersion {
				return nil, status.Error(codes.FailedPrecondition, "this node runs an older version than the leader; upgrade it before joining")
			}
			n := types.Node{
				ID:           req.NodeId,
				Address:      req.Address,
				Status:       types.NodeHealthy,
				TLSCert:      presented,
				DataIP:       req.DataIp,
				MeshPubKey:   req.MeshPubKey,
				MeshEndpoint: req.MeshEndpoint,
				LastSeenAt:   time.Now(),

				ProtocolVersion: req.ProtocolVersion,
			}
			if req.Resources != nil {
				n.Resources = types.NodeResources{
					CPUCores:    req.Resources.CpuCores,
					MemoryBytes: req.Resources.MemoryBytes,
					DiskBytes:   req.Resources.DiskBytes,
				}
			}
			if err := ns.peer.RegisterNode(n); err != nil {
				slog.Warn("register node failed", "node", req.NodeId, "err", err)
			}
			if req.RaftAddress != "" {
				if err := ns.peer.AddVoter(req.NodeId, req.RaftAddress); err != nil {
					slog.Warn("add voter failed", "node", req.NodeId, "raft-addr", req.RaftAddress, "err", err)
				}
			}
			slog.Info("admitted new node", "node-id", req.NodeId, "grpc", req.Address, "raft", req.RaftAddress)
		}
	}

	// Resolve the leader's gRPC address from cluster state (not the Raft transport addr).
	leaderID := ns.peer.LeaderID()
	leaderGRPCAddr := ""
	if s := ns.peer.State(); leaderID != "" {
		if n, ok := s.Nodes[leaderID]; ok {
			leaderGRPCAddr = n.Address
		}
	}

	resp := &gen.HeartbeatResponse{
		LeaderId:      leaderID,
		LeaderAddress: leaderGRPCAddr,
		TlsCert:       ns.ownCertDER,
	}
	if ns.peer.IsLeader() {
		resp.LeaderTlsCert = ns.ownCertDER
	} else if n, ok := ns.peer.State().Nodes[leaderID]; ok {
		resp.LeaderTlsCert = n.TLSCert
	}
	return resp, nil
}

// ForwardHTTP tunnels an HTTP request to a container bound on 127.0.0.1 on this node.
// Called by the ingress proxy on a remote node when the target container is local here.
func (ns *nodeServer) ForwardHTTP(ctx context.Context, req *gen.ForwardHTTPRequest) (*gen.ForwardHTTPResponse, error) {
	if req.AllocatedPort == 0 {
		return nil, status.Error(codes.InvalidArgument, "allocated_port is required")
	}
	if err := ns.checkForwardPort(req.AllocatedPort); err != nil {
		return nil, err
	}
	httpReq, err := forwardRequest(ctx, req.Method, req.AllocatedPort, req.Path)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "build request: %v", err)
	}
	if len(req.Body) > 0 {
		httpReq.Body = io.NopCloser(bytes.NewReader(req.Body))
		httpReq.ContentLength = int64(len(req.Body))
	}
	for _, h := range req.Headers {
		httpReq.Header.Add(h.Name, h.Value)
	}
	resp, err := forwardClient.Do(httpReq)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "forward: %v", err)
	}
	defer resp.Body.Close()
	// A larger body could not be sent back anyway: it exceeds the gRPC message limit.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxForwardBody+1))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read body: %v", err)
	}
	if len(body) > maxForwardBody {
		return nil, status.Errorf(codes.ResourceExhausted, "response body exceeds %d bytes", maxForwardBody)
	}
	out := &gen.ForwardHTTPResponse{StatusCode: int32(resp.StatusCode), Body: body}
	for name, vals := range resp.Header {
		for _, v := range vals {
			out.Headers = append(out.Headers, &gen.HttpHeader{Name: name, Value: v})
		}
	}
	return out, nil
}

// ForwardTCP tunnels raw TCP bytes to a container bound on 127.0.0.1 on this node.
// The first stream message must supply the allocated_port; subsequent messages carry data.
func (ns *nodeServer) ForwardTCP(stream gen.NodeService_ForwardTCPServer) error {
	// First message: get the port to dial.
	first, err := stream.Recv()
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "receive port: %v", err)
	}
	portMsg, ok := first.Payload.(*gen.ForwardTCPRequest_AllocatedPort)
	if !ok || portMsg.AllocatedPort == 0 {
		return status.Error(codes.InvalidArgument, "first message must set allocated_port")
	}

	if err := ns.checkForwardPort(portMsg.AllocatedPort); err != nil {
		return err
	}

	backend, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", portMsg.AllocatedPort))
	if err != nil {
		return status.Errorf(codes.Unavailable, "dial backend: %v", err)
	}
	defer backend.Close()

	ctx := stream.Context()
	errCh := make(chan error, 2)

	// stream → backend
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				backend.(*net.TCPConn).CloseWrite() //nolint:errcheck
				errCh <- err
				return
			}
			if d, ok := msg.Payload.(*gen.ForwardTCPRequest_Data); ok {
				if _, err := backend.Write(d.Data); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	// backend → stream
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := backend.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				if sendErr := stream.Send(&gen.ForwardTCPChunk{Data: chunk}); sendErr != nil {
					errCh <- sendErr
					return
				}
			}
			if err != nil {
				errCh <- err
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		if err == io.EOF {
			return nil
		}
		return err
	}
}

// ── Background goroutines ─────────────────────────────────────────────────────

// ReportState accepts a node's report about itself. The leader also records
// the sender's protocol version; an older node sends none, which records 0.
func (ns *nodeServer) ReportState(ctx context.Context, req *gen.ReportStateRequest) (*gen.ReportStateResponse, error) {
	if req.State == nil {
		return &gen.ReportStateResponse{}, nil
	}
	id := req.State.NodeId
	// Only the holder of a node's pinned certificate may speak for it: these
	// reports drive placement, DNS and ingress.
	n, known := ns.peer.State().Nodes[id]
	if !known || !bytes.Equal(n.TLSCert, tlsutil.PeerCertDER(ctx)) {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to report state for node %q", id)
	}
	if ns.peer.IsLeader() {
		if _, err := ns.peer.UpdateNodeProtocol(id, req.ProtocolVersion); err != nil {
			slog.Warn("protocol version update failed", "node", id, "err", err) // the next report retries
		}
	}
	ns.observed.Record(types.ActualWorkloadStateFromProto(req.State))
	return &gen.ReportStateResponse{}, nil
}

// refreshMeshFacts commits a registered node's changed mesh public key and
// endpoint. Missing facts (older or mesh-disabled sender) are not an update;
// a partial or malformed pair is rejected with InvalidArgument. Callers have
// already authenticated nodeID.
func refreshMeshFacts(peer *internraft.Peer, nodeID, pubKey, endpoint string) error {
	ok, err := meshd.ValidateFacts(pubKey, endpoint)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "mesh facts: %v", err)
	}
	if !ok {
		return nil
	}
	changed, err := peer.UpdateNodeMesh(nodeID, pubKey, endpoint)
	if err != nil {
		slog.Warn("mesh identity update failed", "node", nodeID, "err", err)
		return nil // transient Raft failure; the next heartbeat retries
	}
	if changed {
		slog.Info("mesh identity updated", "node", nodeID, "endpoint", endpoint, "pubkey", pubKey)
	}
	return nil
}

// nodeResources is this machine's size, as placement counts it. Memory is 0
// where /proc/meminfo cannot be read, and nothing with a memory limit is then
// placed here.
func nodeResources() types.NodeResources {
	res := types.NodeResources{CPUCores: uint32(runtime.NumCPU())}
	data, _ := os.ReadFile("/proc/meminfo")
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "MemTotal:" {
			kib, _ := strconv.ParseUint(fields[1], 10, 64)
			res.MemoryBytes = kib << 10
		}
	}
	return res
}

// selfRegisterLoop runs while this node is leader: it writes its own Node
// record into the Raft state once so the cluster knows its gRPC address and
// cert, then keeps its mesh identity current (followers do the same through
// their heartbeats).
func selfRegisterLoop(ctx context.Context, peer *internraft.Peer, nodeID, grpcAddr, dataIP string, ownCertDER []byte, meshPubKey, meshEndpoint, meshRange string, strictByDefault bool) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !peer.IsLeader() {
				continue
			}
			if _, ok := peer.State().Nodes[nodeID]; ok {
				if _, err := peer.UpdateNodeProtocol(nodeID, types.ProtocolVersion); err != nil {
					slog.Warn("own protocol version update failed", "err", err)
				}
				if _, err := peer.UpdateNodeResources(nodeID, nodeResources()); err != nil {
					slog.Warn("own resources update failed", "err", err)
				}
				if err := refreshMeshFacts(peer, nodeID, meshPubKey, meshEndpoint); err != nil {
					slog.Error("own mesh facts are invalid; not publishing them", "err", err)
					return
				}
				continue
			}
			// The range is chosen before the first mesh subnet is handed out,
			// because the node's subnet comes from it.
			if meshPubKey != "" {
				if err := ensureMeshRange(peer, meshRange); err != nil {
					var clash *meshRangeClash
					if errors.As(err, &clash) {
						slog.Error("refusing to start the mesh: " + clash.Error() +
							"\nset --mesh-cidr to a range that overlaps none of them")
						os.Exit(1)
					}
					if internraft.IsRejected(err) {
						slog.Warn("the cluster keeps its previous mesh range until every node is upgraded", "err", err)
					} else {
						slog.Warn("could not set the mesh range yet; retrying", "err", err)
						continue
					}
				}
			}
			// A new cluster starts strict. An existing one stays off until an
			// administrator migrates it.
			if strictByDefault {
				if err := defaultStrictMTLS(peer); err != nil {
					slog.Warn("could not enable workload mTLS for the new cluster yet; retrying", "err", err)
					continue
				}
			}
			n := types.Node{
				ID:           nodeID,
				Address:      grpcAddr,
				Status:       types.NodeHealthy,
				TLSCert:      ownCertDER,
				DataIP:       dataIP,
				MeshPubKey:   meshPubKey,
				MeshEndpoint: meshEndpoint,
				Resources:    nodeResources(),
				LastSeenAt:   time.Now(),

				ProtocolVersion: types.ProtocolVersion,
			}
			if err := peer.RegisterNode(n); err != nil {
				if internraft.IsRejected(err) {
					// Permanent (e.g. mesh subnet pool exhausted); retrying every
					// second would only repeat the rejection.
					slog.Error("self-register rejected by cluster state", "err", err)
					return
				}
				slog.Warn("self-register failed", "err", err)
				continue
			}
			slog.Info("registered self in cluster state", "node-id", nodeID)
		}
	}
}

// registryRegisterLoop polls until this node becomes leader, then writes an entry
// for the built-in local registry into the Raft state so the web UI and scheduler
// can discover it. The registry is loopback-only; the URL reflects that.
func registryRegisterLoop(ctx context.Context, peer *internraft.Peer, nodeID, registryAddr string) {
	id := nodeID + ":local"
	url := "http://" + registryAddr
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !peer.IsLeader() {
				continue
			}
			if _, ok := peer.State().Registries[id]; ok {
				return // already registered
			}
			r := types.Registry{
				ID:        id,
				Name:      "local (" + nodeID + ")",
				URL:       url,
				CreatedAt: time.Now(),
			}
			if err := peer.ApplyRegistry(r); err != nil {
				if internraft.IsRejected(err) {
					// Permanent (e.g. the name is taken by a user-created registry).
					slog.Error("local registry auto-register rejected by cluster state", "err", err)
					return
				}
				slog.Warn("local registry auto-register failed", "err", err)
				continue
			}
			slog.Info("registered local registry in cluster state", "url", url)
			return
		}
	}
}

// heartbeatLoop sends periodic gRPC Heartbeats to the leader so the leader can
// add this node as a Raft voter and track it in cluster state.
//
// The seed is verified before the join token is sent: by joinPin (from a
// TOKEN@sha256:PIN join string), or by the pin this node recorded for that
// address on an earlier run (known-seeds.json, like SSH known_hosts — the
// Raft state is not usable here, since a restarted node has not replayed its
// log until it reaches the leader). Only with neither is the first contact
// trust-on-first-use, and a warning says so. After that, the leader's
// certificate from each authenticated response is pinned — including across
// redirects — and trusted on the Raft transport, so the leader can replicate
// to this node.
func heartbeatLoop(
	ctx context.Context,
	peer *internraft.Peer,
	dataDir string,
	ownCert tls.Certificate,
	ownCertDER []byte,
	nodeID, grpcAddr, raftAddr, dataIP, seedAddr, token, joinPin, meshPubKey, meshEndpoint string,
) {
	known := loadKnownSeeds(dataDir)
	target := heartbeatTarget{addr: seedAddr, pin: joinPin}
	if target.pin == "" {
		target.pin = known[seedAddr]
	}
	if target.pin == "" {
		slog.Warn("joining without a certificate pin: the seed is trusted on first use; pass --join-token TOKEN@sha256:PIN to verify it",
			"seed", seedAddr)
	}

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if next, responder, ok := doHeartbeat(ctx, target, ownCert, ownCertDER, nodeID, grpcAddr, raftAddr, dataIP, token, meshPubKey, meshEndpoint); ok {
			if err := peer.TrustPeerCert(next.cert); err != nil {
				slog.Warn("trust leader certificate for raft failed", "err", err)
			}
			if pin := tlsutil.CertPin(responder); len(responder) > 0 && known[target.addr] != pin {
				known[target.addr] = pin
				saveKnownSeeds(dataDir, known)
			}
			target = next
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if peer.IsLeader() {
				return // we became leader; no need to heartbeat outward
			}
		}
	}
}

// heartbeatTarget is where the next heartbeat goes and how its server is
// verified: by exact certificate, else by pin, else not at all (TOFU).
type heartbeatTarget struct {
	addr string
	cert []byte
	pin  string
}

// knownSeedsFile maps node gRPC addresses to the certificate pin this node
// last verified there.
func knownSeedsFile(dataDir string) string { return filepath.Join(dataDir, "known-seeds.json") }

func loadKnownSeeds(dataDir string) map[string]string {
	known := map[string]string{}
	if data, err := os.ReadFile(knownSeedsFile(dataDir)); err == nil {
		if err := json.Unmarshal(data, &known); err != nil {
			slog.Warn("ignoring unreadable known-seeds.json", "err", err)
			known = map[string]string{}
		}
	}
	return known
}

func saveKnownSeeds(dataDir string, known map[string]string) {
	data, err := json.Marshal(known)
	if err == nil {
		err = os.WriteFile(knownSeedsFile(dataDir), data, 0o600)
	}
	if err != nil {
		slog.Warn("could not save known-seeds.json", "err", err)
	}
}

// doHeartbeat sends one Heartbeat to target. On success it returns the
// leader to heartbeat next, with the leader certificate the (verified)
// responder reported, and the responder's own certificate.
func doHeartbeat(
	ctx context.Context,
	target heartbeatTarget,
	ownCert tls.Certificate,
	ownCertDER []byte,
	nodeID, grpcAddr, raftAddr, dataIP, token, meshPubKey, meshEndpoint string,
) (next heartbeatTarget, responder []byte, ok bool) {
	tlsCfg := tlsutil.ClientTLSConfig(ownCert, target.cert)
	if target.cert == nil && target.pin != "" {
		tlsCfg = tlsutil.ClientTLSConfigPin(&ownCert, target.pin)
	}
	conn, err := grpc.NewClient(target.addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		slog.Warn("heartbeat dial failed", "target", target.addr, "err", err)
		return heartbeatTarget{}, nil, false
	}
	defer conn.Close()

	resp, err := gen.NewNodeServiceClient(conn).Heartbeat(ctx, &gen.HeartbeatRequest{
		NodeId:       nodeID,
		Address:      grpcAddr,
		RaftAddress:  raftAddr,
		JoinToken:    token,
		TlsCert:      ownCertDER,
		DataIp:       dataIP,
		MeshPubKey:   meshPubKey,
		MeshEndpoint: meshEndpoint,
		Resources: &gen.NodeResources{
			CpuCores:    nodeResources().CPUCores,
			MemoryBytes: nodeResources().MemoryBytes,
		},

		ProtocolVersion: types.ProtocolVersion,
	})
	if err != nil {
		slog.Warn("heartbeat RPC failed", "target", target.addr, "err", err)
		return heartbeatTarget{}, nil, false
	}

	leaderCert := resp.LeaderTlsCert
	if len(leaderCert) == 0 {
		leaderCert = resp.TlsCert // an older responder: only right when it is the leader
	}
	if resp.LeaderAddress != "" && resp.LeaderAddress != target.addr {
		slog.Info("leader redirect", "from", target.addr, "to", resp.LeaderAddress)
		return heartbeatTarget{addr: resp.LeaderAddress, cert: leaderCert}, resp.TlsCert, true
	}
	return heartbeatTarget{addr: target.addr, cert: leaderCert}, resp.TlsCert, true
}

// stateReportLoop sends each local snapshot to every other node. Actual state
// is not replicated by Raft, but each node's DNS and ingress need remote IPs.
func stateReportLoop(
	ctx context.Context,
	peer *internraft.Peer,
	ownCert tls.Certificate,
	nodeID, selfGRPCAddr string,
	stateCh <-chan types.ActualWorkloadState,
) {
	for {
		select {
		case <-ctx.Done():
			return
		case snapshot, ok := <-stateCh:
			if !ok {
				return
			}
			reportStateToNodes(ctx, ownCert, nodeID, selfGRPCAddr, peer.State().Nodes, snapshot)
		}
	}
}

func reportStateToNodes(ctx context.Context, ownCert tls.Certificate, nodeID, selfGRPCAddr string, nodes map[string]types.Node, snapshot types.ActualWorkloadState) {
	var wg sync.WaitGroup
	for id, node := range nodes {
		if id == nodeID || node.Address == "" || node.Address == selfGRPCAddr {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			reportCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			tlsCfg := tlsutil.ClientTLSConfig(ownCert, node.TLSCert)
			conn, err := grpc.NewClient(node.Address, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
			if err == nil {
				defer conn.Close()
				_, err = gen.NewNodeServiceClient(conn).ReportState(reportCtx, &gen.ReportStateRequest{
					State:           types.ActualWorkloadStateToProto(snapshot),
					ProtocolVersion: types.ProtocolVersion,
				})
			}
			if err != nil {
				slog.Warn("ReportState failed", "node", nodeID, "target", node.Address, "err", err)
			}
		}()
	}
	wg.Wait()
}

// ── Utilities ─────────────────────────────────────────────────────────────────

// resolveJoinToken returns the join token to use, in priority order:
//  1. Explicit --join-token flag value (saved to disk on this node).
//  2. Token previously saved to <data-dir>/join-token.
//  3. Auto-generated random token (bootstrap only — saved and printed).
//
// Returns "" on non-bootstrap nodes with no token configured; the caller
// emits the "cluster is open" warning in that case.
func resolveJoinToken(dataDir, flagToken string, bootstrap bool) string {
	tokenFile := filepath.Join(dataDir, "join-token")

	if flagToken != "" {
		if err := os.MkdirAll(dataDir, 0o700); err == nil {
			if err := os.WriteFile(tokenFile, []byte(flagToken), 0o600); err != nil {
				slog.Warn("could not save join token to file", "path", tokenFile, "err", err)
			}
		}
		return flagToken
	}

	// Load from a previous run.
	if raw, err := os.ReadFile(tokenFile); err == nil {
		if t := strings.TrimSpace(string(raw)); t != "" {
			slog.Info("loaded join token from file", "path", tokenFile)
			return t
		}
	}

	if !bootstrap {
		return "" // non-bootstrap with no token — warning emitted by caller
	}

	// Bootstrap with no token: generate, persist, and print.
	token := generateToken()
	announceSecret("Join token", tokenFile, token)
	return token
}

// loadReadOnlyToken returns the token in <data-dir>/readonly-token, or "" when
// there is none. It is opt-in and never generated. Every node needs the same
// file, because any of them can be asked.
func loadReadOnlyToken(dataDir, adminToken string) string {
	path := filepath.Join(dataDir, "readonly-token")
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("could not read the read-only token; it is disabled", "path", path, "err", err)
		}
		return ""
	}
	token := strings.TrimSpace(string(raw))
	if len(token) < 32 || token == adminToken {
		slog.Warn("read-only token ignored: it must be at least 32 characters and differ from the admin token", "path", path)
		return ""
	}
	slog.Info("read-only token enabled", "path", path)
	return token
}

// announceSecret saves a generated credential and says where it is. Output goes
// to the system journal, so the value is printed only if it cannot be saved and
// would otherwise be lost.
func announceSecret(label, path, value string) {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = os.WriteFile(path, []byte(value), 0o600)
	}
	if err != nil {
		slog.Warn("could not save generated credential", "path", path, "err", err)
		fmt.Printf("\n  *** %s: %s ***\n\n", label, value)
		return
	}
	fmt.Printf("\n  *** %s saved to %s ***\n\n", label, path)
}

// resolveAdminToken follows the same precedence as resolveJoinToken:
// explicit flag → saved file → auto-generate (bootstrap only).
func resolveAdminToken(dataDir, flagToken string, bootstrap bool) string {
	tokenFile := filepath.Join(dataDir, "admin-token")

	if flagToken != "" {
		if err := os.MkdirAll(dataDir, 0o700); err == nil {
			if err := os.WriteFile(tokenFile, []byte(flagToken), 0o600); err != nil {
				slog.Warn("could not save admin token to file", "path", tokenFile, "err", err)
			}
		}
		return flagToken
	}

	if raw, err := os.ReadFile(tokenFile); err == nil {
		if t := strings.TrimSpace(string(raw)); t != "" {
			slog.Info("loaded admin token from file", "path", tokenFile)
			return t
		}
	}

	if !bootstrap {
		slog.Warn("no admin token configured; ControlService RPCs are unauthenticated")
		return ""
	}

	token := generateToken()
	announceSecret("Admin token", tokenFile, token)
	return token
}

// resolveWebPassword follows the same precedence as resolveAdminToken.
// The web password is separate from the admin token — it authenticates the
// browser login form and is never shown again after bootstrap.
func resolveWebPassword(dataDir, flagVal string, bootstrap bool) string {
	pwFile := filepath.Join(dataDir, "web-password")

	if flagVal != "" {
		if bootstrap {
			if err := os.MkdirAll(dataDir, 0o700); err == nil {
				_ = os.WriteFile(pwFile, []byte(flagVal), 0o600)
			}
		}
		return flagVal
	}

	if raw, err := os.ReadFile(pwFile); err == nil {
		if p := strings.TrimSpace(string(raw)); p != "" {
			slog.Info("loaded web console password from file", "path", pwFile)
			return p
		}
	}

	if !bootstrap {
		slog.Warn("no web console password configured; web console login is disabled")
		return ""
	}

	pw := generateToken()
	announceSecret("Web console password (user: admin)", pwFile, pw)
	return pw
}

func generateToken() string {
	b := make([]byte, 16) // 128-bit, 32 hex chars
	if _, err := crand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// advertiseAddr is listen with dataAddr in place of an unspecified host, which
// other nodes could not connect to.
func advertiseAddr(listen, dataAddr string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || !unspecified(host) || dataAddr == "" {
		return listen
	}
	return net.JoinHostPort(dataAddr, port)
}

// loopbackAddr is where this node reaches its own listener on listen.
func loopbackAddr(listen string) string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	return net.JoinHostPort("127.0.0.1", port)
}

func unspecified(host string) bool {
	ip := net.ParseIP(host)
	return host == "" || (ip != nil && ip.IsUnspecified())
}

func detectDataIP() string {
	ifaces, _ := net.Interfaces()
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			if ip, _, err := net.ParseCIDR(addr.String()); err == nil && ip.To4() != nil {
				return ip.String()
			}
		}
	}
	return "127.0.0.1"
}

func setOrUnset(s string) string {
	if s != "" {
		return "(set)"
	}
	return "(not set)"
}

func logConfig(cfg config) {
	slog.Info("configuration",
		"node-id", cfg.nodeID,
		"grpc-addr", cfg.grpcAddr,
		"raft-addr", cfg.raftAddr,
		"web-addr", cfg.webAddr,
		"web-prefix", cfg.webPrefix,
		"web-disable-mfa", cfg.webDisableMFA,
		"web-tls", cfg.webTLS,
		"web-tls-cert", cfg.webTLSCert,
		"ingress-addr", cfg.ingressAddr,
		"ingress-tls-addr", cfg.ingressTLSAddr,
		"dns-addr", cfg.dnsAddr,
		"data-addr", cfg.dataAddr,
		"data-dir", cfg.dataDir,
		"bootstrap", cfg.bootstrap,
		"join", cfg.joinAddr,
		"join-token", setOrUnset(cfg.joinToken),
		"admin-token", setOrUnset(cfg.adminToken),
		"web-password", setOrUnset(cfg.webPassword),
		"nerdctl", cfg.nerdctlBin,
		"namespace", cfg.namespace,
		"containerd-addr", cfg.containerdAddr,
		"registry-addr", cfg.registryAddr,
		"ingressd-http", cfg.ingressdHTTP,
		"ingressd-https", cfg.ingressdHTTPS,
		"ingressd-proxy-protocol", cfg.ingressdProxyProtocol,
		"mesh", cfg.mesh,
		"mesh-listen-port", cfg.meshListenPort,
		"mesh-endpoint", cfg.meshEndpoint,
		"mesh-roaming", cfg.meshRoaming,
		"ldap-addr", cfg.ldapAddr,
		"ldap-tls", cfg.ldapTLS,
		"ldap-insecure", cfg.ldapInsecure,
		"ldap-bind-dn-template", cfg.ldapBindDNTemplate,
		"ldap-base-dn", cfg.ldapBaseDN,
		"ldap-user-filter", cfg.ldapUserFilter,
		"ldap-group-dn", cfg.ldapGroupDN,
	)
}

func dieOnErr(err error, msg string) {
	if err != nil {
		slog.Error(msg, "err", err)
		os.Exit(1)
	}
}

// proxycfgWriteLoop polls Raft state every 2 seconds and rewrites the proxyd config file
// whenever it changes. proxyd watches the file and reloads; the orchestrator is not in the
// data path for DNS or TCP forwarding.
func proxycfgWriteLoop(ctx context.Context, peer *internraft.Peer, observations *observed.Store, dataDir, nodeID, dataIP, dnsAddr string) {
	var lastHash uint64
	var lastProblems []string
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			state := peer.State()
			idx := meshidx.Build(observations.AllStates(), state, time.Now())
			if !slices.Equal(idx.Problems, lastProblems) {
				for _, p := range idx.Problems {
					slog.Warn("mesh DNS record suppressed", "problem", p)
				}
				lastProblems = idx.Problems
			}
			meshEntries := idx.Entries
			h := stateHash(state) ^ meshEntriesHash(meshEntries)
			if h == lastHash {
				continue
			}
			if err := proxycfg.WriteWithMesh(dataDir, nodeID, dataIP, dnsAddr, state, meshEntries); err != nil {
				slog.Warn("proxycfg write failed", "err", err)
				continue
			}
			lastHash = h
		}
	}
}

// stateHash returns a cheap summary of the parts of ClusterState that affect the proxy config.
//
// Note: this deliberately does NOT cover mesh IPs — those live entirely in the
// non-Raft observed.Store, not in ClusterState. Callers
// that write mesh-aware config (proxycfgWriteLoop, ingresscfgWriteLoop) must
// XOR in meshEntriesHash(meshEntries) as well, or a container's mesh IP
// becoming known after Raft state has already stabilized will never trigger
// a config rewrite.
func stateHash(state internraft.ClusterState) uint64 {
	// Hash in a stable order. XORing fields lets matching changes to two
	// entries cancel out, leaving proxyd with a stale config.
	h := fnv.New64a()
	for _, id := range slices.Sorted(maps.Keys(state.Services)) {
		svc := state.Services[id]
		fmt.Fprintf(h, "svc %q %q %q %d %d\n", id, svc.Name, svc.ContainerFQDN, svc.ContainerPort, svc.SystemPort)
	}
	for _, id := range slices.Sorted(maps.Keys(state.IngressRules)) {
		rule := state.IngressRules[id]
		fmt.Fprintf(h, "rule %q %q %q %d %d\n", id, rule.Name, rule.ContainerFQDN, rule.ContainerPort, rule.SystemPort)
	}
	for _, id := range slices.Sorted(maps.Keys(state.Workloads)) {
		wl := state.Workloads[id]
		fmt.Fprintf(h, "workload %q %q %q %v %d %v %q", id, wl.Name(), wl.GroupName, wl.Kind, wl.ReplicaCount(), wl.Phase, wl.NodeID)
		for _, pa := range wl.PortAllocations {
			fmt.Fprintf(h, " %d:%d", pa.ContainerPort, pa.AllocatedPort)
		}
		fmt.Fprintln(h)
	}
	for _, id := range slices.Sorted(maps.Keys(state.Nodes)) {
		n := state.Nodes[id]
		fmt.Fprintf(h, "node %q %q %v\n", id, n.DataIP, n.Status)
	}
	return h.Sum64()
}

// meshEntriesHash returns a cheap summary of []meshidx.MeshEntry, mirroring the
// fnvStr-based XOR style of ingressStateHash. Folded into both hashes
// so that mesh IP data becoming known (or changing) after Raft state has
// already stabilized still triggers a config rewrite — see the prerequisite
// fix documented on stateHash.
func meshEntriesHash(entries []meshidx.MeshEntry) uint64 {
	var h uint64
	for _, e := range entries {
		// The name alone counts too: a configured alias with no endpoints
		// must still reach DNS (it answers NOERROR, not NXDOMAIN).
		h ^= fnvStr(e.Name + "\x01")
		for _, ip := range e.MeshIPs {
			h ^= fnvStr(e.Name + "\x00" + ip)
		}
	}
	return h
}

// ── ingressd system container ─────────────────────────────────────────────────

type ingressdState struct {
	ContainerID  string `json:"container_id"`
	RegistryAddr string `json:"registry_addr"`
	HTTPBind     string `json:"http_bind"`
	HTTPSBind    string `json:"https_bind"`
	ImageDigest  string `json:"image_digest"`  // manifest digest of the image this container runs
	MeshAttached bool   `json:"mesh_attached"` // whether the running container was started with --network mesh0
	// ProxyProtocol is whether the container was started with --proxy-protocol.
	ProxyProtocol bool `json:"proxy_protocol"`
	// MissingBinds are configured addresses the host did not have when the
	// container was started.
	MissingBinds []string `json:"missing_binds,omitempty"`
}

func ingressdStatePath(dataDir string) string {
	return filepath.Join(dataDir, "system", "ingressd.json")
}

func readIngressdState(dataDir string) (ingressdState, bool) {
	data, err := os.ReadFile(ingressdStatePath(dataDir))
	if err != nil {
		return ingressdState{}, false
	}
	var s ingressdState
	if err := json.Unmarshal(data, &s); err != nil {
		return ingressdState{}, false
	}
	return s, true
}

func writeIngressdState(dataDir string, s ingressdState) error {
	dir := filepath.Join(dataDir, "system")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(ingressdStatePath(dataDir), data, 0o600)
}

// nerdctlCmd builds a nerdctl exec.Cmd with the given namespace and socket.
func nerdctlCmd(ctx context.Context, bin, namespace, sockAddr string, args ...string) *exec.Cmd {
	full := []string{"--namespace", namespace}
	if sockAddr != "" {
		full = append(full, "--address", sockAddr)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, bin, full...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if sockAddr != "" {
		cmd.Env = append(os.Environ(), "CONTAINERD_ADDRESS="+sockAddr)
	}
	return cmd
}

// runningImageDigest resolves the manifest digest that the named container's
// image reference currently points to in the local image store. It does not
// rely on any locally cached bookkeeping (the ingressd.json/meshrouterd.json
// state files) — those can be stale, missing, or predate digest tracking
// entirely, in which case a reconciler that trusts them alone can conclude
// "no action needed" while the running container is actually serving
// different content. Returns "" if the container isn't running or its image
// can't be resolved, so callers should treat "" as "unknown", not "match".
func runningImageDigest(ctx context.Context, bin, namespace, sockAddr, name string) string {
	imgOut, err := nerdctlCmd(ctx, bin, namespace, sockAddr,
		"inspect", "--type=container", "--format", "{{.Image}}", name).Output()
	if err != nil {
		return ""
	}
	imageRef := strings.TrimSpace(string(imgOut))
	if imageRef == "" {
		return ""
	}
	// A container created from a digest reference already names its content,
	// and nerdctl cannot inspect an image by such a reference.
	if _, digest, pinned := strings.Cut(imageRef, "@"); pinned {
		return digest
	}
	digOut, err := nerdctlCmd(ctx, bin, namespace, sockAddr,
		"inspect", "--type=image", "--format", "{{if .RepoDigests}}{{index .RepoDigests 0}}{{end}}", imageRef).Output()
	if err != nil {
		return ""
	}
	repoDigest := strings.TrimSpace(string(digOut))
	if i := strings.LastIndex(repoDigest, "@"); i >= 0 {
		return repoDigest[i+1:]
	}
	return ""
}

// reconcileIngressd ensures the ingressd container is running with the ports
// specified in cfg. If the container exists with different settings it is stopped
// and restarted. meshReady indicates whether the mesh0 network exists and is
// ready to attach to (see reconcileIngressdLoop, which supplies this and
// retries until it goes true); ingressd needs to be on mesh0, in addition to
// the default bridge network, to dial containers' mesh addresses directly
// (see docs/mesh-network.md and buildRunArgs in internal/nerdctl/client.go).
func reconcileIngressd(ctx context.Context, cfg config, meshReady bool) error {
	const name = "ingressd"
	tag := cfg.ingressdImageTag
	if tag == "" {
		tag = "ingressd:latest"
	}
	image := localregistry.PinnedRef(cfg.registryAddr, tag, cfg.ingressdImageDigest)
	if image == "" {
		return fmt.Errorf("no embedded ingressd image to run")
	}

	prev, hasPrev := readIngressdState(cfg.dataDir)
	// Replace the container when its bind settings change or when the embedded
	// image content changes. The version tag is for human readability; the
	// digest is the source of truth, so a rebuilt image (even one reusing the
	// same version string, e.g. a dirty dev build) is still detected here.
	// Also replace once mesh0 becomes ready if the running container predates
	// it (started bridge-only); we never downgrade the other way (a
	// momentarily-unready mesh network shouldn't tear down a working mesh
	// attachment).
	stale := !hasPrev ||
		prev.RegistryAddr != cfg.registryAddr ||
		prev.HTTPBind != cfg.ingressdHTTP ||
		prev.HTTPSBind != cfg.ingressdHTTPS ||
		prev.ImageDigest != cfg.ingressdImageDigest ||
		prev.ProxyProtocol != cfg.ingressdProxyProtocol ||
		(meshReady && !prev.MeshAttached) ||
		// An address left out because the host did not have it has appeared.
		slices.ContainsFunc(prev.MissingBinds, hostHasAddr)

	// Check whether the container is currently running.
	state, exists, err := inspectSystemContainer(ctx, cfg, name)
	if err != nil {
		return err
	}
	running := exists && state == "running"

	// Our own bookkeeping can say "unchanged" while the running container is
	// actually serving different content (stale/missing/pre-digest state
	// file). Verify against ground truth before trusting it.
	if running && !stale && cfg.ingressdImageDigest != "" {
		if actual := runningImageDigest(ctx, cfg.nerdctlBin, cfg.namespace, cfg.containerdAddr, name); actual != "" && actual != cfg.ingressdImageDigest {
			slog.Info("ingressd running container's image does not match embedded image, replacing",
				"running_digest", actual, "expected_digest", cfg.ingressdImageDigest)
			stale = true
		}
	}

	if stale && exists {
		if err := stopSystemContainer(ctx, cfg, name); err != nil {
			return err
		}
		running = false
		exists = false
	}

	if running {
		slog.Debug("ingressd already running, no action needed")
		return nil
	}
	if exists {
		if _, err := startSystemContainer(ctx, cfg, name, "start", name); err == nil {
			return nil
		} else {
			// A reboot can leave an exited container tied to runtime state
			// that no longer exists. Retrying start forever leaves ingress down.
			slog.Warn("ingressd existing container could not start; recreating", "err", err)
			if cleanupErr := stopSystemContainer(ctx, cfg, name); cleanupErr != nil {
				return fmt.Errorf("start existing ingressd: %w; cleanup: %v", err, cleanupErr)
			}
		}
	}

	// An address the host does not have would fail the whole container, so
	// leave it out and replace the container once it appears.
	httpBinds, httpMissing := splitPresent(cfg.ingressdHTTP)
	httpsBinds, httpsMissing := splitPresent(cfg.ingressdHTTPS)
	missing := append(httpMissing, httpsMissing...)
	if len(httpBinds) == 0 {
		return fmt.Errorf("ingressd: this host has none of the addresses in --ingressd-http %s", cfg.ingressdHTTP)
	}
	if len(missing) > 0 {
		slog.Warn("ingressd: not listening on addresses this host does not have yet", "addrs", missing)
	}

	// Pull the image from the local registry.
	slog.Info("pulling ingressd image", "image", image)
	if out, err := systemCommand(ctx, cfg, "pull", "--insecure-registry", image); err != nil {
		slog.Error("ingressd image pull failed", "err", err, "output", strings.TrimSpace(string(out)))
		return err
	}

	// Ensure the ingress config directory exists before bind-mounting it.
	_ = os.MkdirAll(filepath.Join(cfg.dataDir, "ingress"), 0o700)

	args := []string{
		"run", "-d", "--name", name,
		"--restart", "always",
		"--insecure-registry",
		"--label", nerdctl.SystemServiceLabel + "=" + name,
	}
	if meshReady {
		// Keep bridge alongside mesh0: a bare "--network mesh0" would make the
		// mesh network ingressd's only network, so its own egress and the
		// -p port publishing below would depend on the mesh network's NAT
		// path rather than the bridge's. See buildRunArgs in
		// internal/nerdctl/client.go for the identical rationale.
		args = append(args, "--network", "bridge", "--network", meshNetworkName)
	}
	args = append(args,
		"-v", filepath.Join(cfg.dataDir, "ingress")+":/data/ingress",
	)
	for _, addr := range httpBinds {
		args = append(args, "-p", addr+":80")
	}
	for _, addr := range httpsBinds {
		args = append(args, "-p", addr+":443")
	}
	args = append(args, image)
	if cfg.ingressdProxyProtocol {
		// Arguments after the image replace its CMD, so repeat what
		// cmd/ingressd/Dockerfile passes there.
		args = append(args,
			"--config", "/data/ingress/config.json",
			"--haproxy-cfg", "/data/ingress/haproxy.cfg",
			"--certs-dir", "/data/ingress/certs",
			"--proxy-protocol")
	}

	out, err := startSystemContainer(ctx, cfg, name, args...)
	if err != nil {
		slog.Error("ingressd container start failed", "err", err, "output", strings.TrimSpace(string(out)))
		return err
	}
	containerID := strings.TrimSpace(string(out))
	slog.Info("ingressd container started", "id", containerID,
		"http", cfg.ingressdHTTP, "https", cfg.ingressdHTTPS, "mesh_attached", meshReady)

	return writeIngressdState(cfg.dataDir, ingressdState{
		ContainerID:   containerID,
		RegistryAddr:  cfg.registryAddr,
		HTTPBind:      cfg.ingressdHTTP,
		HTTPSBind:     cfg.ingressdHTTPS,
		MissingBinds:  missing,
		ImageDigest:   cfg.ingressdImageDigest,
		MeshAttached:  meshReady,
		ProxyProtocol: cfg.ingressdProxyProtocol,
	})
}

// ── meshrouterd reconciliation ───────────────────────────────────────────────

type meshrouterdState struct {
	ContainerID   string `json:"container_id"`
	RegistryAddr  string `json:"registry_addr"`
	MeshAddr      string `json:"mesh_addr"`
	MeshCIDR      string `json:"mesh_cidr"`
	MeshSubnet    string `json:"mesh_subnet"`
	MeshBridgeDev string `json:"mesh_bridge_dev"`
	ListenPort    int    `json:"listen_port"`
	ImageDigest   string `json:"image_digest"`
	Roaming       bool   `json:"roaming,omitempty"`
	RlkPortID     int    `json:"rlk_port_id"` // rootlesskit port-mapping ID; 0 if not registered
	DNS           bool   `json:"dns"`
}

func meshrouterdStatePath(dataDir string) string {
	return filepath.Join(dataDir, "system", "meshrouterd.json")
}

func readMeshrouterdState(dataDir string) (meshrouterdState, bool) {
	data, err := os.ReadFile(meshrouterdStatePath(dataDir))
	if err != nil {
		return meshrouterdState{}, false
	}
	var s meshrouterdState
	if err := json.Unmarshal(data, &s); err != nil {
		return meshrouterdState{}, false
	}
	return s, true
}

func writeMeshrouterdState(dataDir string, s meshrouterdState) error {
	dir := filepath.Join(dataDir, "system")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(meshrouterdStatePath(dataDir), data, 0o600)
}

// reconcileMeshRouter ensures the meshrouterd container is running in the
// RootlessKit network namespace. If it already exists with the same config it
// is left untouched; if config or image changed it is replaced. After a
// successful start the WireGuard UDP port is registered with rootlesskit so
// inbound encrypted packets reach the container.
func reconcileMeshRouter(ctx context.Context, cfg config, meshAddr, meshSubnet, meshCIDR, meshBridgeDev string) error {
	const name = "meshrouterd"

	tag := cfg.meshrouterdImageTag
	if tag == "" {
		tag = "meshrouterd:latest"
	}
	image := localregistry.PinnedRef(cfg.registryAddr, tag, cfg.meshrouterdImageDigest)
	if image == "" {
		return fmt.Errorf("no embedded meshrouterd image to run")
	}

	prev, hasPrev := readMeshrouterdState(cfg.dataDir)
	stale := !hasPrev ||
		prev.RegistryAddr != cfg.registryAddr ||
		prev.MeshAddr != meshAddr ||
		prev.MeshCIDR != meshCIDR ||
		prev.MeshSubnet != meshSubnet ||
		prev.MeshBridgeDev != meshBridgeDev ||
		prev.ListenPort != cfg.meshListenPort ||
		prev.DNS != (cfg.dnsAddr != "") ||
		prev.Roaming != cfg.meshRoaming ||
		prev.ImageDigest != cfg.meshrouterdImageDigest

	state, exists, err := inspectSystemContainer(ctx, cfg, name)
	if err != nil {
		return err
	}
	running := exists && state == "running"

	// Our own bookkeeping can say "unchanged" while the running container is
	// actually serving different content (stale/missing/pre-digest state
	// file). Verify against ground truth before trusting it.
	if running && !stale && cfg.meshrouterdImageDigest != "" {
		if actual := runningImageDigest(ctx, cfg.nerdctlBin, cfg.namespace, cfg.containerdAddr, name); actual != "" && actual != cfg.meshrouterdImageDigest {
			slog.Info("meshrouterd running container's image does not match embedded image, replacing",
				"running_digest", actual, "expected_digest", cfg.meshrouterdImageDigest)
			stale = true
		}
	}

	if stale && exists {
		if err := stopSystemContainer(ctx, cfg, name); err != nil {
			return err
		}
		running = false
		exists = false
	}

	if running {
		// A recorded mapping can vanish (RootlessKit restarted); verify it
		// rather than trusting the state file, or inbound WireGuard stops.
		if prev.RlkPortID != 0 {
			if ok, err := rlkHasUDPPort(xdgRuntimeDir(), prev.RlkPortID, cfg.meshListenPort); err == nil && !ok {
				slog.Warn("rootlesskit UDP port mapping is gone; re-registering", "rlk_id", prev.RlkPortID, "port", cfg.meshListenPort)
				prev.RlkPortID = 0
			}
		}
		if prev.RlkPortID == 0 {
			portID, err := rlkRegisterPort(xdgRuntimeDir(), cfg.meshListenPort)
			if err != nil {
				return err
			}
			prev.RlkPortID = portID
			return writeMeshrouterdState(cfg.dataDir, prev)
		}
		slog.Debug("meshrouterd already running, no action needed")
		return nil
	}
	if exists {
		if _, err := startSystemContainer(ctx, cfg, name, "start", name); err != nil {
			return err
		}
		return nil
	}

	slog.Info("pulling meshrouterd image", "image", image)
	// A previous Stop may have removed the container before the RootlessKit
	// API became available to release its mapping. Finish that cleanup first.
	if previous, ok := readMeshrouterdState(cfg.dataDir); ok && previous.RlkPortID != 0 {
		if err := rlkDeletePort(xdgRuntimeDir(), previous.RlkPortID); err != nil {
			return err
		}
		previous.RlkPortID = 0
		if err := writeMeshrouterdState(cfg.dataDir, previous); err != nil {
			return err
		}
	}
	if out, err := systemCommand(ctx, cfg, "pull", "--insecure-registry", image); err != nil {
		slog.Error("meshrouterd image pull failed", "err", err, "output", strings.TrimSpace(string(out)))
		return err
	}

	_ = os.MkdirAll(filepath.Join(cfg.dataDir, "mesh"), 0o700)

	rlkNetnsPath := filepath.Join(xdgRuntimeDir(), "containerd-rootless", "netns")

	args := []string{
		"run", "-d", "--name", name,
		"--restart", "always",
		"--network", "ns:" + rlkNetnsPath,
		"--label", nerdctl.SystemServiceLabel + "=" + name,
		"--cap-add", "NET_ADMIN",
		"--device", "/dev/net/tun",
		"--insecure-registry",
		"-v", filepath.Join(cfg.dataDir, "mesh") + ":/data/mesh",
	}
	if cfg.dnsAddr != "" {
		_ = os.MkdirAll(filepath.Join(cfg.dataDir, "proxy"), 0o700)
		args = append(args, "--cap-add", "NET_BIND_SERVICE", "-v", filepath.Join(cfg.dataDir, "proxy")+":/data/proxy:ro")
	}
	args = append(args, image,
		"--mesh-addr", meshAddr,
		"--mesh-cidr", meshCIDR,
		"--mesh-subnet", meshSubnet,
		"--mesh-bridge-dev", meshBridgeDev,
		"--listen-port", fmt.Sprintf("%d", cfg.meshListenPort),
		"--private-key-file", "/data/mesh/private.key",
		"--config", "/data/mesh/peers.conf",
	)
	if cfg.dnsAddr != "" {
		args = append(args, "--dns-config", "/data/proxy/config.json")
	}
	// Passed only when set, so that an image from before the flag still starts.
	if cfg.meshRoaming {
		args = append(args, "--roaming")
	}

	out, err := startSystemContainer(ctx, cfg, name, args...)
	if err != nil {
		slog.Error("meshrouterd container start failed", "err", err, "output", strings.TrimSpace(string(out)))
		return err
	}
	containerID := strings.TrimSpace(string(out))
	slog.Info("meshrouterd container started", "id", containerID, "mesh_addr", meshAddr)

	portID, err := rlkRegisterPort(xdgRuntimeDir(), cfg.meshListenPort)
	if err != nil {
		slog.Warn("rootlesskit UDP port registration failed — inbound WireGuard will not be forwarded",
			"port", cfg.meshListenPort, "err", err)
	} else {
		slog.Info("rootlesskit UDP port registered", "port", cfg.meshListenPort, "rlk_id", portID)
	}

	return writeMeshrouterdState(cfg.dataDir, meshrouterdState{
		ContainerID:   containerID,
		RegistryAddr:  cfg.registryAddr,
		MeshAddr:      meshAddr,
		MeshCIDR:      meshCIDR,
		MeshSubnet:    meshSubnet,
		MeshBridgeDev: meshBridgeDev,
		ListenPort:    cfg.meshListenPort,
		ImageDigest:   cfg.meshrouterdImageDigest,
		Roaming:       cfg.meshRoaming,
		RlkPortID:     portID,
		DNS:           cfg.dnsAddr != "",
	})
}

// xdgRuntimeDir returns $XDG_RUNTIME_DIR or falls back to /run/user/<uid>.
func xdgRuntimeDir() string {
	if v := os.Getenv("XDG_RUNTIME_DIR"); v != "" {
		return v
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

// rlkRegisterPort calls the rootlesskit port API to add a UDP forward from
// parentPort on the host into the RootlessKit netns. Returns the port-mapping
// ID that must be passed to rlkDeletePort to remove the forward.
func rlkRegisterPort(rlkDir string, port int) (int, error) {
	sockPath := filepath.Join(rlkDir, "containerd-rootless", "api.sock")
	c := rlkHTTPClient(sockPath)

	body, _ := json.Marshal(map[string]any{
		"proto":      "udp",
		"parentIP":   "",
		"parentPort": port,
		"childIP":    "",
		"childPort":  port,
	})
	resp, err := c.Post("http://local/v1/ports", "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("POST /v1/ports: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("POST /v1/ports: status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var result struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, fmt.Errorf("decode response: %w", err)
	}
	return result.ID, nil
}

// rlkDeletePort removes a rootlesskit port forward by its ID.
func rlkDeletePort(rlkDir string, portID int) error {
	sockPath := filepath.Join(rlkDir, "containerd-rootless", "api.sock")
	c := rlkHTTPClient(sockPath)

	req, err := http.NewRequest(http.MethodDelete,
		fmt.Sprintf("http://local/v1/ports/%d", portID), nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("DELETE /v1/ports/%d: %w", portID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		msg := strings.TrimSpace(string(b))
		// RootlessKit answers 400 "unknown id" for a mapping it no longer
		// has, e.g. after it restarted: the forward is already gone.
		if resp.StatusCode == http.StatusBadRequest && strings.Contains(strings.ToLower(msg), "unknown id") {
			return nil
		}
		return fmt.Errorf("DELETE /v1/ports/%d: status %d: %s", portID, resp.StatusCode, msg)
	}
	return nil
}

// rlkHasUDPPort reports whether the rootlesskit port API currently lists a
// UDP forward with the given ID for port.
func rlkHasUDPPort(rlkDir string, portID, port int) (bool, error) {
	c := rlkHTTPClient(filepath.Join(rlkDir, "containerd-rootless", "api.sock"))
	resp, err := c.Get("http://local/v1/ports")
	if err != nil {
		return false, fmt.Errorf("GET /v1/ports: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return false, fmt.Errorf("GET /v1/ports: status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var ports []struct {
		ID   int `json:"id"`
		Spec struct {
			Proto      string `json:"proto"`
			ParentPort int    `json:"parentPort"`
		} `json:"spec"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ports); err != nil {
		return false, fmt.Errorf("decode /v1/ports: %w", err)
	}
	for _, p := range ports {
		if p.ID == portID && p.Spec.ParentPort == port && strings.HasPrefix(p.Spec.Proto, "udp") {
			return true, nil
		}
	}
	return false, nil
}

// rlkHTTPClient returns an http.Client that dials the given Unix socket.
// The "local" host in request URLs is a placeholder; the transport ignores it.
func rlkHTTPClient(sockPath string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

// sanitizeImageTag coerces an arbitrary version string into a valid OCI tag:
// up to 128 chars from [A-Za-z0-9_.-], with anything else replaced by '-'.
// git-describe output (e.g. "v1.4.0-5-gabc123-dirty") already qualifies.
func sanitizeImageTag(v string) string {
	if v == "" {
		return "latest"
	}
	var sb strings.Builder
	for i, c := range v {
		if i >= 128 {
			break
		}
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '_', c == '.', c == '-':
			sb.WriteRune(c)
		default:
			sb.WriteRune('-')
		}
	}
	return sb.String()
}

// ingresscfgWriteLoop polls Raft state every 2 seconds and rewrites the ingressd config file
// whenever ingress-relevant state changes. ingressd watches the file and reloads HAProxy.
func ingresscfgWriteLoop(ctx context.Context, peer *internraft.Peer, observations *observed.Store, dataDir string) {
	var lastHash uint64
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			state := peer.State()
			meshEntries := meshidx.BuildMeshEntries(observations.AllStates(), state)
			h := ingressStateHash(state) ^ meshEntriesHash(meshEntries) ^
				fnvStr(string(wlmtls.Settings(state).Mode)+ingresscfg.ClientCertFingerprint(dataDir))
			if h == lastHash {
				continue
			}
			// ingressd polls this file by mtime and reloads HAProxy in place, so
			// publishing a new HTTP service takes effect without restarting the
			// container — no dropped connections.
			if err := ingresscfg.Write(dataDir, state, meshEntries); err != nil {
				slog.Warn("ingresscfg write failed", "err", err)
				continue
			}
			lastHash = h
		}
	}
}

// ingressStateHash returns a cheap summary of the parts of ClusterState that affect the ingress config.
func ingressStateHash(state internraft.ClusterState) uint64 {
	var h uint64
	if policy := state.IngressTLSPolicy; policy != nil {
		h ^= fnvStr(policy.MinVersion) ^ fnvStr(policy.TLS12Ciphers) ^ fnvStr(policy.TLS13Ciphers)
		h ^= uint64(policy.HSTSMaxAge)
		if policy.StrictSNI {
			h ^= 1 << 32
		}
		if policy.RedirectHTTP {
			h ^= 1 << 33
		}
	}
	// Hash rules in a stable order. XORing their fields lets matching changes to
	// two rules cancel out, leaving ingressd with a stale config.
	ids := make([]string, 0, len(state.IngressRules))
	for id := range state.IngressRules {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	const prime uint64 = 1099511628211
	var rulesHash uint64 = 14695981039346656037
	for _, id := range ids {
		rule := state.IngressRules[id]
		for _, part := range [...]uint64{
			fnvStr(id), fnvStr(rule.ID), fnvStr(rule.Host), fnvStr(rule.PathPrefix),
			fnvStr(rule.ContainerFQDN), fnvStr(rule.DomainID), uint64(rule.ContainerPort),
			uint64(rule.ResponseTimeoutSeconds), uint64(rule.SystemPort),
		} {
			rulesHash = (rulesHash ^ part) * prime
		}
		if rule.StripPrefix {
			rulesHash = (rulesHash ^ 1) * prime
		} else {
			rulesHash *= prime
		}
	}
	h ^= rulesHash
	for _, svc := range state.Services {
		h ^= fnvStr(svc.Name) ^ uint64(svc.SystemPort)*2654435761
	}
	for _, d := range state.Domains {
		h ^= fnvStr(d.ID) ^ fnvStr(d.Name) ^ fnvStr(d.TLSCert) ^ fnvStr(d.ACMEToken) ^ fnvStr(d.ACMEKeyAuth)<<1
		if d.Enabled {
			h ^= 1
		}
	}
	for _, wl := range state.Workloads {
		h ^= fnvStr(wl.Name()) ^ fnvStr(wl.NodeID)
	}
	for _, n := range state.Nodes {
		h ^= fnvStr(n.ID) ^ fnvStr(n.DataIP)
	}
	return h
}

func fnvStr(s string) uint64 {
	const prime = 1099511628211
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime
	}
	return h
}

// parseDNSPort extracts the port number from a listen address like ":5353" or "0.0.0.0:5353".
// Returns 53 if the address cannot be parsed.
func parseDNSPort(addr string) uint32 {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 53
	}
	var p uint32
	if _, err := fmt.Sscanf(portStr, "%d", &p); err != nil || p == 0 {
		return 53
	}
	return p
}
