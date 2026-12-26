package webui

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/pquerna/otp/totp"

	"github.com/eghansah/orchestrator/docs"
	"github.com/eghansah/orchestrator/internal/acmecert"
	"github.com/eghansah/orchestrator/internal/agent"
	"github.com/eghansah/orchestrator/internal/apitoken"
	"github.com/eghansah/orchestrator/internal/baoclient"
	"github.com/eghansah/orchestrator/internal/control"
	"github.com/eghansah/orchestrator/internal/domaincert"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/registry"
	"github.com/eghansah/orchestrator/internal/systemservices"
	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

// Server serves the Cloudscape web console and JSON REST API.
type Server struct {
	peer           *internraft.Peer
	ctrl           *control.Server
	agent          *agent.Agent
	adminToken     string // required Bearer token for /api/* routes; empty = no auth
	webPassword    string // password for the /api/auth/login endpoint; empty = login disabled
	prefix         string // URL path prefix, e.g. "/console" (no trailing slash, may be "")
	disableMFA     bool   // when true, skip TOTP step and issue session on password success
	ldap           LDAPConfig
	version        string // stamped at build time; "dev" in local builds
	systemServices *systemservices.Controller

	sessionsMu sync.RWMutex
	sessions   map[string]session // per-login token → owner and expiry

	logins attemptLimiter

	pendingMu sync.Mutex
	pending   map[string]pendingMFA // short-lived token → pending MFA state
}

// SetSystemServices connects UI actions to the same controller as recovery.
// Call before serving requests.
func (s *Server) SetSystemServices(controller *systemservices.Controller) {
	s.systemServices = controller
}

const sessionTTL = 8 * time.Hour
const pendingTTL = 5 * time.Minute

// session is one login. userID is empty for the bootstrap admin.
type session struct {
	userID string
	expiry time.Time
}

type pendingMFA struct {
	username string
	isSetup  bool   // true = first-time enrollment; false = regular verify
	secret   string // non-empty only during setup (new secret, not yet persisted)
	expiry   time.Time
}

func (s *Server) newSession(userID string) string {
	b := make([]byte, 16)
	_, _ = crand.Read(b)
	token := fmt.Sprintf("%x", b)
	s.sessionsMu.Lock()
	s.sessions[token] = session{userID: userID, expiry: time.Now().Add(sessionTTL)}
	s.sessionsMu.Unlock()
	return token
}

// isValidSession checks the token against the current user list on every
// request, so a disabled or deleted user is locked out at once, including when
// the change was made on another node.
func (s *Server) isValidSession(token string) bool {
	s.sessionsMu.Lock()
	sess, ok := s.sessions[token]
	s.sessionsMu.Unlock()
	if !ok {
		return false
	}
	if time.Now().After(sess.expiry) || !sessionOwnerActive(s.peer.State().Users, sess.userID) {
		s.revokeSession(token)
		return false
	}
	return true
}

// sessionOwnerActive reports whether a session's owner may still use it. The
// bootstrap admin is not a stored user; its session lasts until it expires, so
// that creating the first user does not lock the operator out mid-setup.
func sessionOwnerActive(users map[string]types.User, userID string) bool {
	if userID == "" {
		return true
	}
	u, ok := users[userID]
	return ok && u.Enabled
}

// revokeUserSessions ends every session a user holds on this node.
func (s *Server) revokeUserSessions(userID string) {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	for token, sess := range s.sessions {
		if sess.userID == userID {
			delete(s.sessions, token)
		}
	}
}

func (s *Server) revokeSession(token string) {
	s.sessionsMu.Lock()
	delete(s.sessions, token)
	s.sessionsMu.Unlock()
}

func (s *Server) newPendingToken(pm pendingMFA) string {
	b := make([]byte, 16)
	_, _ = crand.Read(b)
	token := fmt.Sprintf("%x", b)
	s.pendingMu.Lock()
	s.pending[token] = pm
	s.pendingMu.Unlock()
	return token
}

func (s *Server) consumePendingToken(token string) (pendingMFA, bool) {
	s.pendingMu.Lock()
	pm, ok := s.pending[token]
	delete(s.pending, token)
	s.pendingMu.Unlock()
	if !ok || time.Now().After(pm.expiry) {
		return pendingMFA{}, false
	}
	return pm, true
}

// New creates a Server. prefix is an optional URL subdirectory (e.g. "/console");
// pass "" to serve at the root. A trailing slash is stripped automatically.
func New(peer *internraft.Peer, ctrl *control.Server, ag *agent.Agent, adminToken, webPassword, prefix, version string, disableMFA bool, ldapCfg LDAPConfig) *Server {
	p := strings.TrimRight(prefix, "/")
	if p != "" && !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if ldapCfg.UserFilter == "" {
		ldapCfg.UserFilter = "(sAMAccountName=%s)"
	}
	if version == "" {
		version = "dev"
	}
	return &Server{
		peer:        peer,
		ctrl:        ctrl,
		agent:       ag,
		adminToken:  adminToken,
		webPassword: webPassword,
		prefix:      p,
		version:     version,
		disableMFA:  disableMFA,
		ldap:        ldapCfg,
		sessions:    make(map[string]session),
		pending:     make(map[string]pendingMFA),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Unauthenticated routes.
	mux.Handle("GET /api/version", http.HandlerFunc(s.handleVersion))
	mux.Handle("POST /api/auth/login", http.HandlerFunc(s.handleLogin))
	mux.Handle("POST /api/auth/logout", http.HandlerFunc(s.handleLogout))
	mux.Handle("POST /api/auth/mfa", http.HandlerFunc(s.handleMFA))

	// API routes — all require a valid admin token when one is configured.
	a := s.auth
	mux.Handle("GET /api/state", a(s.handleState))
	mux.Handle("GET /api/workloads/{id}", a(s.handleGetWorkload))
	mux.Handle("POST /api/workloads/run", a(s.handleRun))
	mux.Handle("POST /api/workloads/stack", a(s.handleStack))
	mux.Handle("POST /api/workloads/{id}/remove", a(s.handleRemove))
	mux.Handle("POST /api/workloads/{id}/save-definition", a(s.handleSaveDefinition))
	mux.Handle("POST /api/nodes/{id}/drain", a(s.handleDrain))
	mux.Handle("POST /api/nodes/{id}/undrain", a(s.handleUndrain))
	mux.Handle("GET /api/ingress", a(s.handleListIngress))
	mux.Handle("POST /api/ingress", a(s.handleCreateIngress))
	mux.Handle("POST /api/ingress/{id}/update", a(s.handleUpdateIngress))
	mux.Handle("POST /api/ingress/{id}/delete", a(s.handleDeleteIngress))
	mux.Handle("GET /api/services", a(s.handleListServices))
	mux.Handle("POST /api/services", a(s.handleCreateService))
	mux.Handle("POST /api/services/{id}/update", a(s.handleUpdateService))
	mux.Handle("POST /api/services/{id}/delete", a(s.handleDeleteService))
	mux.Handle("GET /api/headless-services", a(s.handleListHeadless))
	mux.Handle("GET /api/headless-services/targets", a(s.handleHeadlessTargets))
	mux.Handle("POST /api/headless-services", a(s.handleCreateHeadless))
	mux.Handle("POST /api/headless-services/preview", a(s.handlePreviewHeadless))
	mux.Handle("POST /api/headless-services/{id}/update", a(s.handleUpdateHeadless))
	mux.Handle("POST /api/headless-services/{id}/delete", a(s.handleDeleteHeadless))
	mux.Handle("GET /api/domains", a(s.handleListDomains))
	mux.Handle("POST /api/domains", a(s.handleCreateDomain))
	mux.Handle("POST /api/domains/{id}/update", a(s.handleUpdateDomain))
	mux.Handle("POST /api/domains/{id}/toggle", a(s.handleToggleDomain))
	mux.Handle("POST /api/domains/{id}/delete", a(s.handleDeleteDomain))
	mux.Handle("POST /api/domains/{id}/regenerate", a(s.handleRegenerateDomainKeys))
	mux.Handle("POST /api/domains/{id}/import-cert", a(s.handleImportDomainCert))
	mux.Handle("POST /api/domains/{id}/openbao", a(s.handleSetDomainOpenBao))
	mux.Handle("GET /api/mesh/cidr", a(s.handleGetMeshCIDR))
	mux.Handle("POST /api/mesh/cidr", a(s.handleSetMeshCIDR))
	mux.Handle("GET /api/mesh/status", a(s.handleMeshStatus))
	mux.Handle("GET /api/tokens", a(s.handleListTokens))
	mux.Handle("POST /api/tokens", a(s.handleCreateToken))
	mux.Handle("POST /api/tokens/{id}/revoke", a(s.handleRevokeToken))
	mux.Handle("POST /api/domains/{id}/acme", a(s.handleSetDomainACME))
	mux.Handle("POST /api/domains/{id}/renew", a(s.handleRenewDomainOpenBao))
	mux.Handle("GET /api/mtls", a(s.handleGetMTLS))
	mux.Handle("POST /api/mtls/settings", a(s.handleSetMTLSSettings))
	mux.Handle("POST /api/mtls/policy", a(s.handleSetMTLSPolicy))
	mux.Handle("POST /api/mtls/ca", a(s.handleRotateMTLSCA))
	mux.Handle("GET /api/ingress-tls-policy", a(s.handleGetIngressTLSPolicy))
	mux.Handle("POST /api/ingress-tls-policy", a(s.handleSetIngressTLSPolicy))
	mux.Handle("GET /api/users", a(s.handleListUsers))
	mux.Handle("POST /api/users", a(s.handleCreateUser))
	mux.Handle("POST /api/users/{id}/toggle", a(s.handleToggleUser))
	mux.Handle("POST /api/users/{id}/delete", a(s.handleDeleteUser))
	mux.Handle("POST /api/users/{id}/reset-mfa", a(s.handleResetUserMFA))
	mux.Handle("GET /api/registries", a(s.handleListRegistries))
	mux.Handle("POST /api/registries", a(s.handleCreateRegistry))
	mux.Handle("POST /api/registries/{id}/update", a(s.handleUpdateRegistry))
	mux.Handle("POST /api/registries/{id}/delete", a(s.handleDeleteRegistry))
	mux.Handle("GET /api/workload-secrets/{workload}", a(s.handleListWorkloadSecrets))
	mux.Handle("POST /api/workload-secrets/set", a(s.handleSetWorkloadSecret))
	mux.Handle("POST /api/workload-secrets/delete", a(s.handleDeleteWorkloadSecret))
	mux.Handle("GET /api/apps", a(s.handleListApps))
	mux.Handle("GET /api/apps/{name}", a(s.handleGetApp))
	mux.Handle("GET /api/apps/{name}/compose", a(s.handleExportApp))
	mux.Handle("GET /api/deleted", a(s.handleListDeleted))
	mux.Handle("POST /api/deleted/{name}/restore", a(s.handleRestoreDeleted))
	mux.Handle("POST /api/deleted/{name}/delete", a(s.handleDeleteDeleted))
	mux.Handle("GET /api/templates", a(s.handleListTemplates))
	mux.Handle("POST /api/templates", a(s.handleCreateTemplate))
	mux.Handle("POST /api/templates/{id}/update", a(s.handleUpdateTemplate))
	mux.Handle("POST /api/templates/{id}/delete", a(s.handleDeleteTemplate))
	mux.Handle("POST /api/templates/{id}/deploy", a(s.handleDeployTemplate))
	mux.Handle("GET /api/templates/{id}/export", a(s.handleExportTemplate))
	mux.Handle("POST /api/templates/import", a(s.handleImportTemplate))
	mux.Handle("GET /api/containers/{name}/logs", a(s.handleContainerLogs))
	mux.Handle("GET /api/containers/{name}/inspect", a(s.handleInspectContainer))
	mux.Handle("POST /api/containers/{name}/restart", a(s.handleRestartContainer))
	mux.Handle("GET /api/stacks/{name}/compose-file", a(s.handleComposeFile))
	mux.Handle("GET /api/registries/{id}/catalog", a(s.handleRegistryCatalog))
	mux.Handle("GET /api/registries/{id}/tags", a(s.handleRegistryTags))
	mux.Handle("GET /api/registries/{id}/env", a(s.handleRegistryEnv))
	mux.Handle("GET /api/secrets", a(s.handleListSecrets))
	mux.Handle("POST /api/secrets", a(s.handleCreateSecret))
	mux.Handle("POST /api/secrets/{id}/delete", a(s.handleDeleteSecret))
	mux.Handle("POST /api/secrets/{id}/update", a(s.handleUpdateSecret))
	mux.Handle("GET /api/config-values", a(s.handleListConfigValues))
	mux.Handle("POST /api/config-values", a(s.handleCreateConfigValue))
	mux.Handle("POST /api/config-values/{id}/update", a(s.handleUpdateConfigValue))
	mux.Handle("POST /api/config-values/{id}/delete", a(s.handleDeleteConfigValue))
	mux.Handle("GET /api/cron", a(s.handleListCronJobs))
	mux.Handle("POST /api/cron", a(s.handleCreateCronJob))
	mux.Handle("POST /api/cron/{id}/delete", a(s.handleDeleteCronJob))
	mux.Handle("POST /api/cron/{id}/pause", a(s.handleSetCronJobPaused))
	mux.Handle("POST /api/cron/{id}/run-now", a(s.handleRunCronJobNow))
	mux.Handle("GET /api/cron/{id}/firings", a(s.handleListCronFirings))
	mux.Handle("GET /api/openbao/status", a(s.handleOpenBaoStatus))
	mux.Handle("POST /api/openbao/config", a(s.handleSetOpenBaoConfig))
	mux.Handle("GET /api/openbao/seal-status", a(s.handleBaoSealStatus))
	mux.Handle("POST /api/openbao/unseal", a(s.handleUnsealBao))
	mux.Handle("GET /api/trusted-cas", a(s.handleListTrustedCAs))
	mux.Handle("POST /api/trusted-cas", a(s.handleCreateTrustedCA))
	mux.Handle("POST /api/trusted-cas/{id}/update", a(s.handleUpdateTrustedCA))
	mux.Handle("POST /api/trusted-cas/{id}/delete", a(s.handleDeleteTrustedCA))
	mux.Handle("POST /api/admin/compact", a(s.handleAdminCompact))
	mux.Handle("GET /api/export", a(s.handleExport))
	mux.Handle("POST /api/import", a(s.handleImport))
	mux.Handle("GET /api/docs/{name}", a(s.handleDocs))
	mux.Handle("GET /api/networks", a(s.handleListNetworks))
	mux.Handle("GET /api/networks/{name}/inspect", a(s.handleInspectNetwork))
	mux.Handle("GET /api/volumes", a(s.handleListVolumes))
	mux.Handle("GET /api/volumes/{name}/inspect", a(s.handleInspectVolume))
	mux.Handle("GET /api/system/services", a(s.handleSystemServices))
	mux.Handle("POST /api/system/services/{name}/start", a(s.handleSystemServiceStart))
	mux.Handle("POST /api/system/services/{name}/stop", a(s.handleSystemServiceStop))
	mux.Handle("GET /api/system/changelog", a(s.handleChangelog))
	mux.Handle("GET /api/system/diagnostics", a(s.handleSystemDiagnostics))
	mux.Handle("GET /api/system/network-troubleshoot", a(s.handleNetworkTroubleshoot))
	mux.Handle("POST /api/system/network-troubleshoot", a(s.handleNetworkTroubleshoot))

	// SPA: serve embedded dist/ with index.html fallback for client-side routing.
	sub, _ := fs.Sub(distFS, "dist")
	mux.Handle("/", spaHandler{fs: http.FS(sub), prefix: s.prefix})

	if s.prefix == "" {
		return securityHeaders("", mux)
	}

	// Mount the inner mux under the prefix and redirect bare prefix → prefix/.
	outer := http.NewServeMux()
	outer.Handle(s.prefix+"/", http.StripPrefix(s.prefix, mux))
	outer.HandleFunc(s.prefix, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, s.prefix+"/", http.StatusMovedPermanently)
	})
	return securityHeaders(s.prefix, outer)
}

// auth wraps a handler to require either a valid session token (from login) or
// the static adminToken (for CLI/programmatic access).
func (s *Server) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		staticOK := s.adminToken != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(s.adminToken)) == 1
		who := caller{name: "admin token"}
		switch {
		case staticOK:
		case s.isValidSession(provided):
			who = s.sessionCaller(provided)
		default:
			st := s.peer.State()
			t, ok := apitoken.Verify(st.APITokens, st.Users, provided, time.Now())
			if !ok {
				writeError(w, http.StatusUnauthorized, "invalid or missing token")
				return
			}
			// The web API has no read-only level: several GET routes return
			// private keys. Read-only tokens work with ctl's read commands only.
			if t.Role != types.TokenRoleAdmin {
				writeError(w, http.StatusForbidden, "this token is read-only and cannot use the web API")
				return
			}
			who = caller{name: t.Owner, userID: t.OwnerID, tokenID: t.ID}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, who)))
	})
}

// ── Auth handlers ─────────────────────────────────────────────────────────────

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	succeeded, ok := s.allowAttempt(w, r, req.Username)
	if !ok {
		return
	}
	state := s.peer.State()

	if hasActiveUsers(state.Users) {
		// User-store mode: bootstrap admin is fully bypassed.
		// Authenticate registered AD users via LDAP bind.
		u, found := findUserByUsername(state.Users, req.Username)
		if !found || !u.Enabled {
			writeError(w, http.StatusUnauthorized, "invalid credentials")
			return
		}
		if s.ldap.Addr == "" {
			writeError(w, http.StatusServiceUnavailable, "LDAP not configured")
			return
		}
		if err := ldapAuthenticate(s.ldap, req.Username, req.Password); err != nil {
			slog.Warn("LDAP auth failed", "user", req.Username, "err", err)
			writeError(w, http.StatusUnauthorized, "invalid credentials")
			return
		}
		succeeded()
		if s.disableMFA {
			writeJSON(w, map[string]string{"token": s.newSession(u.ID)})
			return
		}
		if !u.MFAEnabled {
			key, err := totp.Generate(totp.GenerateOpts{
				Issuer:      "Orchestrator",
				AccountName: u.Username,
			})
			if err != nil {
				writeError(w, http.StatusInternalServerError, "mfa setup error")
				return
			}
			pt := s.newPendingToken(pendingMFA{
				username: u.Username,
				isSetup:  true,
				secret:   key.Secret(),
				expiry:   time.Now().Add(pendingTTL),
			})
			writeJSON(w, map[string]any{
				"status":        "mfa_setup",
				"pending_token": pt,
				"secret":        key.Secret(),
				"qr_uri":        key.URL(),
			})
			return
		}
		pt := s.newPendingToken(pendingMFA{
			username: u.Username,
			isSetup:  false,
			expiry:   time.Now().Add(pendingTTL),
		})
		writeJSON(w, map[string]any{
			"status":        "mfa_required",
			"pending_token": pt,
		})
		return
	}

	// Bootstrap mode: no enabled users exist — only local admin account is active.
	if s.webPassword == "" {
		writeError(w, http.StatusServiceUnavailable, "web console login is not configured")
		return
	}
	userOK := subtle.ConstantTimeCompare([]byte(req.Username), []byte("admin"))
	passOK := subtle.ConstantTimeCompare([]byte(req.Password), []byte(s.webPassword))
	if userOK != 1 || passOK != 1 {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	succeeded()
	writeJSON(w, map[string]string{"token": s.newSession("")})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.revokeSession(token)
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleMFA(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PendingToken string `json:"pending_token"`
		Code         string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	pm, ok := s.consumePendingToken(req.PendingToken)
	if !ok {
		writeError(w, http.StatusUnauthorized, "invalid or expired pending token")
		return
	}
	state := s.peer.State()
	u, found := findUserByUsername(state.Users, pm.username)
	if !found || !u.Enabled {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	succeeded, ok := s.allowAttempt(w, r, "mfa:"+pm.username)
	if !ok {
		return
	}
	secret := pm.secret
	if !pm.isSetup {
		secret = u.MFASecret
	}
	if !totp.Validate(req.Code, secret) {
		writeError(w, http.StatusUnauthorized, "invalid MFA code")
		return
	}
	succeeded()
	if pm.isSetup {
		if !s.peer.IsLeader() {
			writeError(w, http.StatusServiceUnavailable, "not the leader")
			return
		}
		u.MFASecret = secret
		u.MFAEnabled = true
		if err := s.peer.ApplyUser(u); err != nil {
			writeError(w, raftHTTPStatus(err), "save mfa: "+err.Error())
			return
		}
	}
	writeJSON(w, map[string]string{"token": s.newSession(u.ID)})
}

// ── API handlers ──────────────────────────────────────────────────────────────

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	state := s.peer.State()
	leaderID := s.peer.LeaderID()
	isLeader := s.peer.IsLeader()

	leaderAddr := ""
	if !isLeader {
		if n, ok := state.Nodes[leaderID]; ok {
			leaderAddr = n.Address
		}
	}

	type nodeJSON struct {
		ID             string `json:"id"`
		Address        string `json:"address"`
		Status         string `json:"status"`
		CPUCores       uint32 `json:"cpu_cores"`
		MemoryBytes    uint64 `json:"memory_bytes"`
		CPUReserved    uint64 `json:"cpu_millis_reserved"`
		MemReserved    uint64 `json:"memory_bytes_reserved"`
		DiskBytes      uint64 `json:"disk_bytes"`
		DataIP         string `json:"data_ip"`
		LastSeenAt     int64  `json:"last_seen_at"`
		MemTotalBytes  uint64 `json:"mem_total_bytes"`
		MemUsedBytes   uint64 `json:"mem_used_bytes"`
		DiskTotalBytes uint64 `json:"disk_total_bytes"`
		DiskUsedBytes  uint64 `json:"disk_used_bytes"`
	}
	type containerStatsJSON struct {
		WorkloadID    string  `json:"workload_id"`
		ContainerID   string  `json:"container_id"`
		Name          string  `json:"name"`
		CPUPercent    float64 `json:"cpu_percent"`
		MemUsedBytes  uint64  `json:"mem_used_bytes"`
		MemLimitBytes uint64  `json:"mem_limit_bytes"`
	}
	type portAllocJSON struct {
		ContainerPort uint32 `json:"container_port"`
		AllocatedPort uint32 `json:"allocated_port"`
		Protocol      string `json:"protocol"`
	}
	type workloadJSON struct {
		ID              string          `json:"id"`
		NodeID          string          `json:"node_id"`
		Phase           string          `json:"phase"`
		Kind            string          `json:"kind"`
		Name            string          `json:"name"`
		CreatedAt       int64           `json:"created_at"`
		PortAllocations []portAllocJSON `json:"port_allocations"`
	}
	type actualContainerJSON struct {
		WorkloadID  string `json:"workload_id"`
		ContainerID string `json:"container_id"`
		Name        string `json:"name"`
		Status      string `json:"status"`
		StartedAt   int64  `json:"started_at"` // unix seconds; 0 when not running
		// ComposeProject is set for stack service containers, which also
		// carry their stack's workload ID.
		ComposeProject string `json:"compose_project,omitempty"`
	}
	type actualStackJSON struct {
		WorkloadID string                `json:"workload_id"`
		Name       string                `json:"name"`
		Services   []actualContainerJSON `json:"services"`
	}
	startedAt := func(t time.Time) int64 {
		if t.IsZero() {
			return 0
		}
		return t.Unix()
	}
	type resp struct {
		LeaderID         string                `json:"leader_id"`
		IsLeader         bool                  `json:"is_leader"`
		LeaderAddr       string                `json:"leader_addr,omitempty"`
		Nodes            []nodeJSON            `json:"nodes"`
		Workloads        []workloadJSON        `json:"workloads"`
		ActualContainers []actualContainerJSON `json:"actual_containers"`
		ActualStacks     []actualStackJSON     `json:"actual_stacks"`
		ContainerStats   []containerStatsJSON  `json:"container_stats"`
		Registries       []registryJSON        `json:"registries"`
		Secrets          []secretJSON          `json:"secrets"`
		ConfigValues     []configValueJSON     `json:"config_values"`
		TrustedCAs       []trustedCAJSON       `json:"trusted_cas"`
	}

	allStates := s.ctrl.ActualStates()

	out := resp{
		LeaderID:         leaderID,
		IsLeader:         isLeader,
		LeaderAddr:       leaderAddr,
		Nodes:            []nodeJSON{},
		Workloads:        []workloadJSON{},
		ActualContainers: []actualContainerJSON{},
		ActualStacks:     []actualStackJSON{},
		ContainerStats:   []containerStatsJSON{},
		Registries:       []registryJSON{},
		Secrets:          []secretJSON{},
		ConfigValues:     []configValueJSON{},
		TrustedCAs:       []trustedCAJSON{},
	}

	reserved := control.Reserved(state)
	for _, n := range state.Nodes {
		nm := allStates[n.ID].Metrics
		out.Nodes = append(out.Nodes, nodeJSON{
			ID:             n.ID,
			Address:        n.Address,
			Status:         nodeStatusString(n.Status),
			CPUCores:       n.Resources.CPUCores,
			MemoryBytes:    n.Resources.MemoryBytes,
			DiskBytes:      n.Resources.DiskBytes,
			CPUReserved:    reserved[n.ID].CPUMillis,
			MemReserved:    reserved[n.ID].MemoryBytes,
			DataIP:         n.DataIP,
			LastSeenAt:     startedAt(n.LastSeenAt),
			MemTotalBytes:  nm.MemTotalBytes,
			MemUsedBytes:   nm.MemUsedBytes,
			DiskTotalBytes: nm.DiskTotalBytes,
			DiskUsedBytes:  nm.DiskUsedBytes,
		})
	}
	for _, wl := range state.Workloads {
		wj := workloadJSON{
			ID:              wl.ID,
			NodeID:          wl.NodeID,
			Phase:           wl.Phase.String(),
			Kind:            kindString(wl.Kind),
			Name:            workloadName(wl),
			CreatedAt:       wl.CreatedAt.Unix(),
			PortAllocations: []portAllocJSON{},
		}
		for _, pa := range wl.PortAllocations {
			wj.PortAllocations = append(wj.PortAllocations, portAllocJSON{
				ContainerPort: pa.ContainerPort,
				AllocatedPort: pa.AllocatedPort,
				Protocol:      pa.Protocol,
			})
		}
		out.Workloads = append(out.Workloads, wj)
	}

	for _, ns := range allStates {
		for _, c := range ns.Containers {
			out.ActualContainers = append(out.ActualContainers, actualContainerJSON{
				WorkloadID:     c.WorkloadID,
				ContainerID:    c.ContainerID,
				Name:           c.Name,
				Status:         c.Status,
				StartedAt:      startedAt(c.StartedAt),
				ComposeProject: c.ComposeProject,
			})
		}
		for _, st := range ns.Stacks {
			svcs := make([]actualContainerJSON, 0, len(st.Services))
			for _, svc := range st.Services {
				svcs = append(svcs, actualContainerJSON{
					WorkloadID:  svc.WorkloadID,
					ContainerID: svc.ContainerID,
					Name:        svc.Name,
					Status:      svc.Status,
					StartedAt:   startedAt(svc.StartedAt),
				})
			}
			sort.Slice(svcs, func(i, j int) bool { return svcs[i].Name < svcs[j].Name })
			out.ActualStacks = append(out.ActualStacks, actualStackJSON{
				WorkloadID: st.WorkloadID,
				Name:       st.Name,
				Services:   svcs,
			})
		}
		for _, cs := range ns.ContainerStats {
			out.ContainerStats = append(out.ContainerStats, containerStatsJSON{
				WorkloadID:    cs.WorkloadID,
				ContainerID:   cs.ContainerID,
				Name:          cs.Name,
				CPUPercent:    cs.CPUPercent,
				MemUsedBytes:  cs.MemUsedBytes,
				MemLimitBytes: cs.MemLimitBytes,
			})
		}
	}

	for _, r := range state.Registries {
		out.Registries = append(out.Registries, registryJSONOf(r))
	}

	for _, sec := range state.Secrets {
		out.Secrets = append(out.Secrets, secretJSON{ID: sec.ID, Name: sec.Name, CreatedAt: sec.CreatedAt.Unix()})
	}

	for _, cv := range state.ConfigValues {
		out.ConfigValues = append(out.ConfigValues, configValueToJSON(cv))
	}

	for _, ca := range state.TrustedCAs {
		out.TrustedCAs = append(out.TrustedCAs, trustedCAToJSON(ca))
	}

	// The slices above are built by ranging over Go maps, whose iteration
	// order is randomized per request. Sort by a stable key so the web UI
	// (which polls every few seconds) doesn't reshuffle rows on each refresh.
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].ID < out.Nodes[j].ID })
	sort.Slice(out.Workloads, func(i, j int) bool { return out.Workloads[i].ID < out.Workloads[j].ID })
	sort.Slice(out.ActualContainers, func(i, j int) bool { return out.ActualContainers[i].Name < out.ActualContainers[j].Name })
	sort.Slice(out.ActualStacks, func(i, j int) bool { return out.ActualStacks[i].Name < out.ActualStacks[j].Name })
	sort.Slice(out.ContainerStats, func(i, j int) bool { return out.ContainerStats[i].Name < out.ContainerStats[j].Name })
	sort.Slice(out.Registries, func(i, j int) bool { return out.Registries[i].Name < out.Registries[j].Name })
	sort.Slice(out.Secrets, func(i, j int) bool { return out.Secrets[i].Name < out.Secrets[j].Name })
	sort.Slice(out.ConfigValues, func(i, j int) bool { return out.ConfigValues[i].Name < out.ConfigValues[j].Name })
	sort.Slice(out.TrustedCAs, func(i, j int) bool { return out.TrustedCAs[i].Label < out.TrustedCAs[j].Label })

	writeJSON(w, out)
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string            `json:"name"`
		Image         string            `json:"image"`
		Command       []string          `json:"command"`
		Env           []string          `json:"env"`
		Ports         []string          `json:"ports"`
		Volumes       []volumeJSON      `json:"volumes,omitempty"`
		ConfigRefs    map[string]string `json:"config_refs,omitempty"`
		SecretRefs    map[string]string `json:"secret_refs,omitempty"`
		RestartPolicy string            `json:"restart_policy,omitempty"`
		Relocatable   bool              `json:"relocatable,omitempty"`
		limitsJSON
		secretDeclJSON
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var ports []*gen.PortMapping
	for _, p := range req.Ports {
		pm, err := parsePort(p)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		ports = append(ports, pm)
	}
	volumes := make([]*gen.VolumeMount, 0, len(req.Volumes))
	for _, v := range req.Volumes {
		volumes = append(volumes, &gen.VolumeMount{Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly, Type: v.Type, Mode: v.Mode})
	}

	cpuMillis, memoryBytes, err := req.parse()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := s.ctrl.SubmitContainer(r.Context(), &gen.SubmitContainerRequest{
		Spec: &gen.ContainerSpec{
			Name:          req.Name,
			Image:         req.Image,
			Command:       req.Command,
			Env:           req.Env,
			Ports:         ports,
			Volumes:       volumes,
			ConfigRefs:    req.ConfigRefs,
			SecretRefs:    req.SecretRefs,
			RestartPolicy: req.RestartPolicy,
			Relocatable:   req.Relocatable,
			CpuMillis:     cpuMillis,
			MemoryBytes:   memoryBytes,
			Secrets:       req.protoSecrets(),
			SecretOwners:  req.SecretOwners,
		},
	})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleStack(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name         string            `json:"name"`
		ComposeYAML  string            `json:"compose_yaml"`
		SecretRefs   map[string]string `json:"secret_refs,omitempty"`
		ConfigRefs   map[string]string `json:"config_refs,omitempty"`
		SecretMounts []secretMountJSON `json:"secret_mounts,omitempty"`
		ConfigMounts []configMountJSON `json:"config_mounts,omitempty"`
		Relocatable  bool              `json:"relocatable,omitempty"`
		secretDeclJSON
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var secretMounts []*gen.ComposeSecretMount
	for _, m := range req.SecretMounts {
		secretMounts = append(secretMounts, &gen.ComposeSecretMount{
			Service:    m.Service,
			SecretName: m.SecretName,
			Target:     m.Target,
			Mode:       m.Mode,
		})
	}
	var configMounts []*gen.ComposeConfigMount
	for _, m := range req.ConfigMounts {
		configMounts = append(configMounts, &gen.ComposeConfigMount{Service: m.Service, ConfigName: m.ConfigName, Target: m.Target, Mode: m.Mode})
	}
	resp, err := s.ctrl.SubmitStack(r.Context(), &gen.SubmitStackRequest{
		Spec: &gen.ComposeStackSpec{
			Name:         req.Name,
			ComposeYaml:  req.ComposeYAML,
			SecretRefs:   req.SecretRefs,
			ConfigRefs:   req.ConfigRefs,
			SecretMounts: secretMounts,
			ConfigMounts: configMounts,
			Relocatable:  req.Relocatable,
			Secrets:      req.protoSecrets(),
			SecretOwners: req.SecretOwners,
		},
	})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleRemove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// ?keep_volumes=true keeps the removed containers' anonymous volumes.
	keep := r.URL.Query().Get("keep_volumes") == "true"
	resp, err := s.ctrl.RemoveWorkload(r.Context(), &gen.RemoveWorkloadRequest{WorkloadId: id, KeepVolumes: keep})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleGetWorkload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	wl, ok := state.Workloads[id]
	if !ok {
		writeError(w, http.StatusNotFound, "workload not found")
		return
	}

	type portSpecJSON struct {
		ContainerPort uint32 `json:"container_port"`
		Protocol      string `json:"protocol"`
	}
	type volumeSpecJSON struct {
		Source   string `json:"source"`
		Target   string `json:"target"`
		ReadOnly bool   `json:"read_only"`
	}
	type workloadSpecJSON struct {
		ID          string            `json:"id"`
		Kind        string            `json:"kind"`
		Name        string            `json:"name"`
		Image       string            `json:"image,omitempty"`
		Command     []string          `json:"command,omitempty"`
		Env         []string          `json:"env,omitempty"`
		Ports       []portSpecJSON    `json:"ports,omitempty"`
		Volumes     []volumeSpecJSON  `json:"volumes,omitempty"`
		Labels      map[string]string `json:"labels,omitempty"`
		Namespace   string            `json:"namespace,omitempty"`
		ComposeYAML string            `json:"compose_yaml,omitempty"`
	}

	out := workloadSpecJSON{
		ID:   wl.ID,
		Kind: kindString(wl.Kind),
		Name: workloadName(wl),
	}
	if wl.Container != nil {
		c := wl.Container
		out.Image = c.Image
		out.Command = c.Command
		out.Env = c.Env
		out.Labels = c.Labels
		out.Namespace = c.Namespace
		for _, p := range c.Ports {
			out.Ports = append(out.Ports, portSpecJSON{ContainerPort: p.ContainerPort, Protocol: p.Protocol})
		}
		for _, v := range c.Volumes {
			out.Volumes = append(out.Volumes, volumeSpecJSON{Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly})
		}
	}
	if wl.Stack != nil {
		out.ComposeYAML = wl.Stack.ComposeYAML
	}
	writeJSON(w, out)
}

func (s *Server) handleUndrain(w http.ResponseWriter, r *http.Request) {
	resp, err := s.ctrl.UndrainNode(r.Context(), &gen.UndrainNodeRequest{NodeId: r.PathValue("id")})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	resp, err := s.ctrl.DrainNode(r.Context(), &gen.DrainNodeRequest{NodeId: id})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

// ── Ingress API handlers ──────────────────────────────────────────────────────

type ingressRuleJSON struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	DomainID               string `json:"domain_id"`
	Host                   string `json:"host"`
	PathPrefix             string `json:"path_prefix"`
	StripPrefix            bool   `json:"strip_prefix"`
	ContainerFQDN          string `json:"container_fqdn"`
	ContainerPort          uint32 `json:"container_port"`
	ResponseTimeoutSeconds uint32 `json:"response_timeout_seconds"`
	SystemPort             uint32 `json:"system_port"`
	CreatedAt              int64  `json:"created_at"`
}

func (s *Server) handleListIngress(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	rules := make([]ingressRuleJSON, 0, len(state.IngressRules))
	for _, r := range state.IngressRules {
		rules = append(rules, ingressRuleJSON{
			ID:                     r.ID,
			Name:                   r.Name,
			DomainID:               r.DomainID,
			Host:                   r.Host,
			PathPrefix:             r.PathPrefix,
			StripPrefix:            r.StripPrefix,
			ContainerFQDN:          r.ContainerFQDN,
			ContainerPort:          r.ContainerPort,
			ResponseTimeoutSeconds: r.ResponseTimeoutSeconds,
			SystemPort:             r.SystemPort,
			CreatedAt:              r.CreatedAt.Unix(),
		})
	}
	sort.Slice(rules, func(i, j int) bool {
		if rules[i].Host != rules[j].Host {
			return rules[i].Host < rules[j].Host
		}
		if rules[i].PathPrefix != rules[j].PathPrefix {
			return rules[i].PathPrefix < rules[j].PathPrefix
		}
		return rules[i].ID < rules[j].ID
	})
	writeJSON(w, rules)
}

func (s *Server) handleCreateIngress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name                   string `json:"name"`
		DomainID               string `json:"domain_id"`
		PathPrefix             string `json:"path_prefix"`
		StripPrefix            bool   `json:"strip_prefix"`
		ContainerFQDN          string `json:"container_fqdn"`
		ContainerPort          uint32 `json:"container_port"`
		ResponseTimeoutSeconds uint32 `json:"response_timeout_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.DomainID == "" {
		writeError(w, http.StatusBadRequest, "domain_id is required")
		return
	}
	if req.ContainerFQDN == "" {
		writeError(w, http.StatusBadRequest, "container_fqdn is required")
		return
	}
	if req.ContainerPort == 0 {
		writeError(w, http.StatusBadRequest, "container_port is required")
		return
	}
	if req.ResponseTimeoutSeconds > 86400 {
		writeError(w, http.StatusBadRequest, "response_timeout_seconds must be at most 86400")
		return
	}
	if msg := s.checkContainerPort(req.ContainerFQDN, req.ContainerPort); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if !s.peer.IsLeader() {
		writeError(w, http.StatusServiceUnavailable, "not the leader")
		return
	}
	state := s.peer.State()
	domain, ok := state.Domains[req.DomainID]
	if !ok {
		writeError(w, http.StatusBadRequest, "domain not found")
		return
	}
	rule := types.IngressRule{
		ID:                     newIngressID(),
		Name:                   req.Name,
		DomainID:               domain.ID,
		Host:                   domain.Name,
		PathPrefix:             req.PathPrefix,
		StripPrefix:            req.StripPrefix,
		ContainerFQDN:          req.ContainerFQDN,
		ContainerPort:          req.ContainerPort,
		ResponseTimeoutSeconds: req.ResponseTimeoutSeconds,
		CreatedAt:              time.Now(),
	}
	if refused(w, s.ctrl.CheckIngressChange(rule)) {
		return
	}
	if err := s.peer.ApplyIngress(rule); err != nil {
		writeError(w, raftHTTPStatus(err), "apply ingress: "+err.Error())
		return
	}
	committed := s.peer.State().IngressRules[rule.ID]
	writeJSON(w, map[string]any{"rule_id": rule.ID, "system_port": committed.SystemPort, "accepted": true})
}

func newIngressID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

func (s *Server) handleDeleteIngress(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	resp, err := s.ctrl.DeleteIngress(r.Context(), &gen.DeleteIngressRequest{RuleId: id})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleUpdateIngress(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name                   string `json:"name"`
		DomainID               string `json:"domain_id"`
		PathPrefix             string `json:"path_prefix"`
		StripPrefix            bool   `json:"strip_prefix"`
		ContainerFQDN          string `json:"container_fqdn"`
		ContainerPort          uint32 `json:"container_port"`
		ResponseTimeoutSeconds uint32 `json:"response_timeout_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.DomainID == "" || req.ContainerFQDN == "" || req.ContainerPort == 0 {
		writeError(w, http.StatusBadRequest, "domain_id, container_fqdn, and container_port are required")
		return
	}
	if req.ResponseTimeoutSeconds > 86400 {
		writeError(w, http.StatusBadRequest, "response_timeout_seconds must be at most 86400")
		return
	}
	if !s.peer.IsLeader() {
		writeError(w, http.StatusServiceUnavailable, "not the leader")
		return
	}
	state := s.peer.State()
	existing, ok := state.IngressRules[id]
	if !ok {
		writeError(w, http.StatusNotFound, "ingress rule not found")
		return
	}
	domain, ok := state.Domains[req.DomainID]
	if !ok {
		writeError(w, http.StatusBadRequest, "domain not found")
		return
	}
	if msg := s.checkContainerPort(req.ContainerFQDN, req.ContainerPort); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	updated := types.IngressRule{
		ID:                     existing.ID,
		Name:                   req.Name,
		DomainID:               domain.ID,
		Host:                   domain.Name,
		PathPrefix:             req.PathPrefix,
		StripPrefix:            req.StripPrefix,
		ContainerFQDN:          req.ContainerFQDN,
		ContainerPort:          req.ContainerPort,
		ResponseTimeoutSeconds: req.ResponseTimeoutSeconds,
		SystemPort:             existing.SystemPort,
		CreatedAt:              existing.CreatedAt,
	}
	if refused(w, s.ctrl.CheckIngressChange(updated)) {
		return
	}
	if err := s.peer.ApplyIngress(updated); err != nil {
		writeError(w, raftHTTPStatus(err), "apply ingress: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"id":                       updated.ID,
		"name":                     updated.Name,
		"domain_id":                updated.DomainID,
		"host":                     updated.Host,
		"path_prefix":              updated.PathPrefix,
		"strip_prefix":             updated.StripPrefix,
		"container_fqdn":           updated.ContainerFQDN,
		"container_port":           updated.ContainerPort,
		"response_timeout_seconds": updated.ResponseTimeoutSeconds,
		"system_port":              updated.SystemPort,
		"created_at":               updated.CreatedAt.Unix(),
	})
}

// ── Services API handlers ─────────────────────────────────────────────────────

func (s *Server) handleListServices(w http.ResponseWriter, r *http.Request) {
	resp, err := s.ctrl.ListService(r.Context(), &gen.ListServiceRequest{})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	type svcJSON struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		ContainerFQDN string `json:"container_fqdn"`
		ContainerPort uint32 `json:"container_port"`
		SystemPort    uint32 `json:"system_port"`
		CreatedAt     int64  `json:"created_at"`
	}
	svcs := make([]svcJSON, 0, len(resp.Services))
	for _, s := range resp.Services {
		svcs = append(svcs, svcJSON{
			ID:            s.Id,
			Name:          s.Name,
			ContainerFQDN: s.ContainerFqdn,
			ContainerPort: s.ContainerPort,
			SystemPort:    s.SystemPort,
			CreatedAt:     s.CreatedAt,
		})
	}
	sort.Slice(svcs, func(i, j int) bool {
		if svcs[i].Name != svcs[j].Name {
			return svcs[i].Name < svcs[j].Name
		}
		return svcs[i].ID < svcs[j].ID
	})
	writeJSON(w, svcs)
}

// checkContainerPort returns a non-empty error string when no host port has
// been allocated for containerPort on the workload identified by containerFQDN.
// Returns "" when a valid allocation is found. Callers must reject the request
// on a non-empty return — without an AllocatedPort, proxyd has nothing to route to.
func (s *Server) checkContainerPort(containerFQDN string, containerPort uint32) string {
	workloadName := containerFQDN
	if i := strings.LastIndex(containerFQDN, "."); i >= 0 {
		workloadName = containerFQDN[i+1:]
	}
	state := s.peer.State()
	for _, wl := range state.Workloads {
		if wl.Name() != workloadName {
			continue
		}
		for _, pa := range wl.PortAllocations {
			if pa.ContainerPort == containerPort && pa.AllocatedPort != 0 {
				return ""
			}
		}
		return fmt.Sprintf(
			"no host port allocated for container port %d on workload %q — "+
				"add a ports entry (e.g. ports: [\"%d\"]) to the workload definition and redeploy",
			containerPort, workloadName, containerPort)
	}
	return fmt.Sprintf("workload %q not found — deploy the workload before creating a service", workloadName)
}

func (s *Server) handleCreateService(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string `json:"name"`
		ContainerFQDN string `json:"container_fqdn"`
		ContainerPort uint32 `json:"container_port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if msg := s.checkContainerPort(req.ContainerFQDN, req.ContainerPort); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	resp, err := s.ctrl.CreateService(r.Context(), &gen.CreateServiceRequest{
		Name:          req.Name,
		ContainerFqdn: req.ContainerFQDN,
		ContainerPort: req.ContainerPort,
	})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, map[string]any{
		"service_id":  resp.ServiceId,
		"system_port": resp.SystemPort,
		"accepted":    resp.Accepted,
		"reason":      resp.Reason,
	})
}

func (s *Server) handleUpdateService(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name          string `json:"name"`
		ContainerFQDN string `json:"container_fqdn"`
		ContainerPort uint32 `json:"container_port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" || req.ContainerFQDN == "" || req.ContainerPort == 0 {
		writeError(w, http.StatusBadRequest, "name, container_fqdn, and container_port are required")
		return
	}
	state := s.peer.State()
	existing, ok := state.Services[id]
	if !ok {
		writeError(w, http.StatusNotFound, "service not found")
		return
	}
	updated := types.Service{
		ID:            existing.ID,
		Name:          req.Name,
		ContainerFQDN: req.ContainerFQDN,
		ContainerPort: req.ContainerPort,
		SystemPort:    existing.SystemPort,
		CreatedAt:     existing.CreatedAt,
	}
	if msg := s.checkContainerPort(req.ContainerFQDN, req.ContainerPort); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if err := s.peer.ApplyService(updated); err != nil {
		writeError(w, raftHTTPStatus(err), "apply service: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"id":             updated.ID,
		"name":           updated.Name,
		"container_fqdn": updated.ContainerFQDN,
		"container_port": updated.ContainerPort,
		"system_port":    updated.SystemPort,
		"created_at":     updated.CreatedAt.Unix(),
	})
}

func (s *Server) handleDeleteService(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	resp, err := s.ctrl.DeleteService(r.Context(), &gen.DeleteServiceRequest{ServiceId: id})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

// ── Docs handler ─────────────────────────────────────────────────────────────

var allowedDocs = map[string]string{
	"deploy":                   "deploy.md",
	"apps":                     "apps.md",
	"production":               "production.md",
	"changelog":                "CHANGELOG.md",
	"openbao-setup":            "openbao-setup.md",
	"templates-secrets-config": "templates-secrets-config.md",
}

func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	filename, ok := allowedDocs[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data, err := docs.FS.ReadFile(filename)
	if err != nil {
		http.Error(w, "doc not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	_, _ = w.Write(data)
}

// ── SPA handler ───────────────────────────────────────────────────────────────

// spaHandler serves static files from an http.FileSystem, falling back to
// index.html for any path that doesn't resolve to an existing file.
// When serving index.html it injects <meta name="base-path"> so the frontend
// knows the URL prefix it was mounted under.
type spaHandler struct {
	fs     http.FileSystem
	prefix string // e.g. "/console" or ""
}

func (h spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	serveIndex := path == "/" || path == "/index.html"
	if !serveIndex {
		f, err := h.fs.Open(path)
		if err != nil {
			serveIndex = true
		} else {
			f.Close()
		}
	}
	if serveIndex {
		h.serveIndex(w)
		return
	}
	http.FileServer(h.fs).ServeHTTP(w, r)
}

func (h spaHandler) serveIndex(w http.ResponseWriter) {
	f, err := h.fs.Open("/index.html")
	if err != nil {
		http.Error(w, "index.html not found", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	// Replace the placeholder meta tag with the actual prefix value so the
	// frontend JavaScript can construct absolute API URLs at runtime.
	data = bytes.ReplaceAll(data,
		[]byte(`<meta name="base-path" content="" />`),
		[]byte(`<meta name="base-path" content="`+h.prefix+`" />`),
	)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

// ── Networks ──────────────────────────────────────────────────────────────────

func (s *Server) handleListNetworks(w http.ResponseWriter, r *http.Request) {
	networks, err := s.agent.ListNetworks(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "list networks: "+err.Error())
		return
	}
	type networkJSON struct {
		NetworkID string `json:"network_id"`
		Name      string `json:"name"`
		Driver    string `json:"driver"`
		IPv4      string `json:"ipv4"`
		Labels    string `json:"labels"`
	}
	out := make([]networkJSON, 0, len(networks))
	for _, n := range networks {
		out = append(out, networkJSON{
			NetworkID: n.NetworkID,
			Name:      n.Name,
			Driver:    n.Driver,
			IPv4:      n.IPv4,
			Labels:    n.Labels,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, out)
}

func (s *Server) handleInspectNetwork(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	detail, err := s.agent.InspectNetwork(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusBadGateway, "inspect network: "+err.Error())
		return
	}
	type containerOnNet struct {
		Name        string `json:"name"`
		IPv4Address string `json:"ipv4_address"`
	}
	type networkDetailJSON struct {
		Name       string            `json:"name"`
		ID         string            `json:"id"`
		Driver     string            `json:"driver"`
		Subnet     string            `json:"subnet"`
		Gateway    string            `json:"gateway"`
		Containers []containerOnNet  `json:"containers"`
		Labels     map[string]string `json:"labels"`
	}
	out := networkDetailJSON{
		Name:       detail.Name,
		ID:         detail.ID,
		Driver:     detail.Driver,
		Containers: []containerOnNet{},
		Labels:     detail.Labels,
	}
	if len(detail.IPAM.Config) > 0 {
		out.Subnet = detail.IPAM.Config[0].Subnet
		out.Gateway = detail.IPAM.Config[0].Gateway
	}
	for _, c := range detail.Containers {
		out.Containers = append(out.Containers, containerOnNet{
			Name:        c.Name,
			IPv4Address: c.IPv4Address,
		})
	}
	sort.Slice(out.Containers, func(i, j int) bool { return out.Containers[i].Name < out.Containers[j].Name })
	writeJSON(w, out)
}

// ── Volumes ───────────────────────────────────────────────────────────────────

func (s *Server) handleListVolumes(w http.ResponseWriter, r *http.Request) {
	volumes, err := s.agent.ListVolumes(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "list volumes: "+err.Error())
		return
	}
	type volumeJSON struct {
		Name       string `json:"name"`
		Driver     string `json:"driver"`
		Mountpoint string `json:"mountpoint"`
		Labels     string `json:"labels"`
	}
	out := make([]volumeJSON, 0, len(volumes))
	for _, v := range volumes {
		out = append(out, volumeJSON{
			Name:       v.Name,
			Driver:     v.Driver,
			Mountpoint: v.Mountpoint,
			Labels:     v.Labels,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, out)
}

func (s *Server) handleInspectVolume(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	detail, err := s.agent.InspectVolume(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusBadGateway, "inspect volume: "+err.Error())
		return
	}
	type volumeDetailJSON struct {
		Name       string            `json:"name"`
		Driver     string            `json:"driver"`
		Mountpoint string            `json:"mountpoint"`
		Labels     map[string]string `json:"labels"`
		Scope      string            `json:"scope"`
	}
	writeJSON(w, volumeDetailJSON{
		Name:       detail.Name,
		Driver:     detail.Driver,
		Mountpoint: detail.Mountpoint,
		Labels:     detail.Labels,
		Scope:      detail.Scope,
	})
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// raftHTTPStatus maps an error from a Peer mutation to an HTTP status: FSM
// rejections (name taken, pool exhausted) are 409 Conflict, anything else 500.
func raftHTTPStatus(err error) int {
	if internraft.IsRejected(err) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// refused writes err, a control-plane status, and reports whether there was one.
func refused(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	st, _ := status.FromError(err)
	writeError(w, grpcHTTPStatus(st.Code()), st.Message())
	return true
}

func grpcHTTPStatus(c codes.Code) int {
	switch c {
	case codes.InvalidArgument:
		return http.StatusBadRequest
	case codes.NotFound:
		return http.StatusNotFound
	case codes.FailedPrecondition, codes.AlreadyExists:
		return http.StatusConflict
	case codes.Unauthenticated:
		return http.StatusUnauthorized
	case codes.PermissionDenied:
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}

func parsePort(s string) (*gen.PortMapping, error) {
	proto := "tcp"
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		proto = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.SplitN(s, ":", 2)
	// Accept both CONTAINER and HOST:CONTAINER; host port is always ignored.
	ctrStr := parts[len(parts)-1]
	cont, err := strconv.ParseUint(ctrStr, 10, 32)
	if err != nil {
		return nil, &portError{s}
	}
	return &gen.PortMapping{
		ContainerPort: uint32(cont),
		Protocol:      proto,
	}, nil
}

type portError struct{ raw string }

func (e *portError) Error() string {
	return "invalid port mapping " + strconv.Quote(e.raw) + ": expected HOST:CONTAINER[/proto]"
}

func nodeStatusString(s types.NodeStatus) string {
	switch s {
	case types.NodeHealthy:
		return "healthy"
	case types.NodeDraining:
		return "draining"
	case types.NodeUnreachable:
		return "unreachable"
	default:
		return "unknown"
	}
}

func kindString(k types.WorkloadKind) string {
	if k == types.KindStack {
		return "stack"
	}
	return "container"
}

// ── Domains API handlers ──────────────────────────────────────────────────────

func (s *Server) handleGetIngressTLSPolicy(w http.ResponseWriter, _ *http.Request) {
	policy := types.DefaultIngressTLSPolicy()
	if stored := s.peer.State().IngressTLSPolicy; stored != nil {
		policy = *stored
	}
	writeJSON(w, policy)
}

func (s *Server) handleSetIngressTLSPolicy(w http.ResponseWriter, r *http.Request) {
	var policy types.IngressTLSPolicy
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		writeError(w, http.StatusBadRequest, "invalid HTTPS policy: "+err.Error())
		return
	}
	if err := policy.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.peer.SetIngressTLSPolicy(policy); err != nil {
		writeError(w, raftHTTPStatus(err), "save HTTPS policy: "+err.Error())
		return
	}
	writeJSON(w, policy)
}

// domainJSON is the public representation of a Domain — the private key is
// intentionally omitted and never returned after the initial create response.
type domainJSON struct {
	ID                string          `json:"id"`
	Name              string          `json:"name"`
	TLSCert           string          `json:"tls_cert"`
	CSR               string          `json:"csr"`
	Enabled           bool            `json:"enabled"`
	CreatedAt         int64           `json:"created_at"`
	CertificateSource string          `json:"certificate_source"`
	PKIMount          string          `json:"pki_mount,omitempty"`
	PKIRole           string          `json:"pki_role,omitempty"`
	CertTTLSeconds    uint32          `json:"cert_ttl_seconds,omitempty"`
	CertExpiresAt     int64           `json:"cert_expires_at,omitempty"`
	ACME              *acmeStatusJSON `json:"acme,omitempty"`
}

// domainWithKeyJSON is returned only once, at creation or key regeneration,
// so the operator can copy the private key. Subsequent list reads never include it.
type domainWithKeyJSON struct {
	domainJSON
	TLSKey string `json:"tls_key"`
}

func domainToJSON(d types.Domain) domainJSON {
	out := domainJSON{
		ID:                d.ID,
		Name:              d.Name,
		TLSCert:           d.TLSCert,
		CSR:               d.CSR,
		Enabled:           d.Enabled,
		CreatedAt:         d.CreatedAt.Unix(),
		CertificateSource: d.CertificateSource,
		PKIMount:          d.PKIMount,
		PKIRole:           d.PKIRole,
		CertTTLSeconds:    d.CertTTLSeconds,
		ACME:              acmeStatus(d),
	}
	if block, _ := pem.Decode([]byte(d.TLSCert)); block != nil {
		if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
			out.CertExpiresAt = cert.NotAfter.Unix()
		}
	}
	return out
}

func (s *Server) handleListDomains(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	out := make([]domainJSON, 0, len(state.Domains))
	for _, d := range state.Domains {
		out = append(out, domainToJSON(d))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, out)
}

func (s *Server) handleCreateDomain(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name              string      `json:"name"`
		TLSCert           string      `json:"tls_cert"`
		TLSKey            string      `json:"tls_key"`
		CertificateSource string      `json:"certificate_source"`
		PKIMount          string      `json:"pki_mount"`
		PKIRole           string      `json:"pki_role"`
		CertTTLSeconds    uint32      `json:"cert_ttl_seconds"`
		ACME              acmeRequest `json:"acme"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}

	// Pre-flight uniqueness check.
	for _, d := range s.peer.State().Domains {
		if d.Name == req.Name {
			writeError(w, http.StatusConflict, "domain name already exists")
			return
		}
	}
	if req.CertificateSource == "acme" {
		// No certificate yet: the domain serves plain HTTP (which the CA needs
		// for the challenge) until the leader's next pass issues one.
		d := types.Domain{ID: newDomainID(), Name: req.Name, Enabled: true, CreatedAt: time.Now()}
		if err := applyACMEConfig(&d, req.ACME); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.peer.ApplyDomain(d); err != nil {
			writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
			return
		}
		writeJSON(w, domainToJSON(d))
		return
	}
	if req.CertificateSource == "openbao" {
		if !s.peer.IsLeader() {
			writeError(w, http.StatusServiceUnavailable, "not the leader")
			return
		}
		d := types.Domain{ID: newDomainID(), Name: req.Name, CertificateSource: "openbao",
			PKIMount: req.PKIMount, PKIRole: req.PKIRole, CertTTLSeconds: req.CertTTLSeconds,
			Enabled: true, CreatedAt: time.Now()}
		if err := domaincert.ValidateConfig(d); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		bao, err := s.ctrl.BaoClient(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, "OpenBao connection: "+err.Error())
			return
		}
		d, err = domaincert.Issue(r.Context(), bao, d)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if err := s.peer.ApplyDomain(d); err != nil {
			writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
			return
		}
		writeJSON(w, domainToJSON(d))
		return
	}
	if req.CertificateSource != "" && req.CertificateSource != "manual" {
		writeError(w, http.StatusBadRequest, "unknown certificate source")
		return
	}

	// Auto-generate self-signed cert when either field is missing.
	if req.TLSCert == "" || req.TLSKey == "" {
		cert, key, err := generateSelfSignedCert(req.Name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "generate cert: "+err.Error())
			return
		}
		req.TLSCert = cert
		req.TLSKey = key
	}
	if err := validateDomainCertificate(req.Name, req.TLSCert, req.TLSKey); err != nil {
		writeError(w, http.StatusBadRequest, "invalid domain certificate: "+err.Error())
		return
	}

	csr, err := generateCSR(req.Name, req.TLSKey, csrSubject{})
	if err != nil {
		slog.Warn("domain CSR generation failed", "name", req.Name, "err", err)
	}

	d := types.Domain{
		ID:        newDomainID(),
		Name:      req.Name,
		TLSCert:   req.TLSCert,
		TLSKey:    req.TLSKey,
		CSR:       csr,
		Enabled:   true,
		CreatedAt: time.Now(),
	}
	if err := s.peer.ApplyDomain(d); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainWithKeyJSON{
		domainJSON: domainToJSON(d),
		TLSKey:     d.TLSKey,
	})
}

func (s *Server) handleUpdateDomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name    string `json:"name"`
		TLSCert string `json:"tls_cert"`
		TLSKey  string `json:"tls_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	state := s.peer.State()
	existing, ok := state.Domains[id]
	if !ok {
		writeError(w, http.StatusNotFound, "domain not found")
		return
	}

	// If name changed, enforce uniqueness.
	newName := existing.Name
	if req.Name != "" {
		newName = req.Name
	}
	if newName != existing.Name {
		if refused(w, s.ctrl.CheckDomainInUse(id)) {
			return
		}
		for _, d := range state.Domains {
			if d.Name == newName && d.ID != id {
				writeError(w, http.StatusConflict, "domain name already exists")
				return
			}
		}
	}
	if existing.CertificateSource == "acme" {
		if (req.TLSCert != "" && req.TLSCert != existing.TLSCert) || req.TLSKey != "" {
			writeError(w, http.StatusBadRequest, "turn off ACME management before uploading a certificate")
			return
		}
		if newName != existing.Name {
			if err := acmecert.ValidateName(newName); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			// The old certificate does not cover the new name; serve none until
			// the leader issues one.
			existing.Name = newName
			existing.TLSCert, existing.TLSKey, existing.CSR = "", "", ""
			existing.ACMEForceRenew, existing.ACMEFailures, existing.ACMERetryAfter = true, 0, time.Time{}
			if err := s.peer.ApplyDomain(existing); err != nil {
				writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
				return
			}
		}
		writeJSON(w, domainToJSON(existing))
		return
	}
	if existing.CertificateSource == "openbao" {
		if (req.TLSCert != "" && req.TLSCert != existing.TLSCert) || req.TLSKey != "" {
			writeError(w, http.StatusBadRequest, "disable OpenBao management before uploading a certificate")
			return
		}
		if newName == existing.Name {
			writeJSON(w, domainToJSON(existing))
			return
		}
		if !s.peer.IsLeader() {
			writeError(w, http.StatusServiceUnavailable, "not the leader")
			return
		}
		bao, err := s.ctrl.BaoClient(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, "OpenBao connection: "+err.Error())
			return
		}
		existing.Name = newName
		updated, err := domaincert.Issue(r.Context(), bao, existing)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if err := s.peer.ApplyDomain(updated); err != nil {
			writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
			return
		}
		writeJSON(w, domainToJSON(updated))
		return
	}

	newCert := req.TLSCert
	newKey := req.TLSKey
	newCSR := existing.CSR

	// If both cert and key are left empty, regenerate all three.
	if newCert == "" && newKey == "" {
		cert, key, err := generateSelfSignedCert(newName)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "generate cert: "+err.Error())
			return
		}
		newCert = cert
		newKey = key
		if csr, err := generateCSR(newName, newKey, csrSubject{}); err == nil {
			newCSR = csr
		} else {
			slog.Warn("domain CSR generation failed", "name", newName, "err", err)
		}
	} else if newCert == "" {
		newCert = existing.TLSCert
	} else if newKey == "" {
		newKey = existing.TLSKey
	} else {
		// Both provided — regenerate CSR from the new key.
		if csr, err := generateCSR(newName, newKey, csrSubject{}); err == nil {
			newCSR = csr
		} else {
			slog.Warn("domain CSR generation failed", "name", newName, "err", err)
		}
	}
	if err := validateDomainCertificate(newName, newCert, newKey); err != nil {
		writeError(w, http.StatusBadRequest, "invalid domain certificate: "+err.Error())
		return
	}

	updated := types.Domain{
		ID:        existing.ID,
		Name:      newName,
		TLSCert:   newCert,
		TLSKey:    newKey,
		CSR:       newCSR,
		Enabled:   existing.Enabled,
		CreatedAt: existing.CreatedAt,
	}
	if err := s.peer.ApplyDomain(updated); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainToJSON(updated))
}

func (s *Server) handleToggleDomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	existing, ok := state.Domains[id]
	if !ok {
		writeError(w, http.StatusNotFound, "domain not found")
		return
	}
	if existing.Enabled && refused(w, s.ctrl.CheckDomainInUse(id)) {
		return
	}
	existing.Enabled = !existing.Enabled
	if err := s.peer.ApplyDomain(existing); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainToJSON(existing))
}

func (s *Server) handleDeleteDomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if refused(w, s.ctrl.CheckDomainInUse(id)) {
		return
	}
	if err := s.peer.RemoveDomain(id); err != nil {
		writeError(w, raftHTTPStatus(err), "remove domain: "+err.Error())
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

func (s *Server) handleRegenerateDomainKeys(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	existing, ok := state.Domains[id]
	if !ok {
		writeError(w, http.StatusNotFound, "domain not found")
		return
	}
	if existing.CertificateSource == "openbao" || existing.CertificateSource == "acme" {
		writeError(w, http.StatusBadRequest, "turn off automatic certificate management before regenerating keys")
		return
	}
	var csrDetails csrSubject
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&csrDetails); err != nil {
			writeError(w, http.StatusBadRequest, "decode body: "+err.Error())
			return
		}
	}
	cert, key, err := generateSelfSignedCert(existing.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "generate cert: "+err.Error())
		return
	}
	csr, err := generateCSR(existing.Name, key, csrDetails)
	if err != nil {
		slog.Warn("domain CSR generation failed", "name", existing.Name, "err", err)
	}
	updated := types.Domain{
		ID:        existing.ID,
		Name:      existing.Name,
		TLSCert:   cert,
		TLSKey:    key,
		CSR:       csr,
		Enabled:   existing.Enabled,
		CreatedAt: existing.CreatedAt,
	}
	if err := s.peer.ApplyDomain(updated); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainWithKeyJSON{
		domainJSON: domainToJSON(updated),
		TLSKey:     updated.TLSKey,
	})
}

func (s *Server) handleImportDomainCert(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		TLSCert string `json:"tls_cert"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.TLSCert == "" {
		writeError(w, http.StatusBadRequest, "tls_cert is required")
		return
	}
	state := s.peer.State()
	existing, ok := state.Domains[id]
	if !ok {
		writeError(w, http.StatusNotFound, "domain not found")
		return
	}
	if existing.CertificateSource == "openbao" || existing.CertificateSource == "acme" {
		writeError(w, http.StatusBadRequest, "turn off automatic certificate management before importing a certificate")
		return
	}
	if err := validateDomainCertificate(existing.Name, req.TLSCert, existing.TLSKey); err != nil {
		writeError(w, http.StatusBadRequest, "invalid domain certificate: "+err.Error())
		return
	}
	updated := existing
	updated.TLSCert = req.TLSCert
	updated.CertificateSource = "manual"
	updated.PKIMount, updated.PKIRole, updated.CertTTLSeconds = "", "", 0
	if err := s.peer.ApplyDomain(updated); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainToJSON(updated))
}

func (s *Server) handleSetDomainOpenBao(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Enabled        bool   `json:"enabled"`
		PKIMount       string `json:"pki_mount"`
		PKIRole        string `json:"pki_role"`
		CertTTLSeconds uint32 `json:"cert_ttl_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !s.peer.IsLeader() {
		writeError(w, http.StatusServiceUnavailable, "not the leader")
		return
	}
	d, ok := s.peer.State().Domains[id]
	if !ok {
		writeError(w, http.StatusNotFound, "domain not found")
		return
	}
	if !req.Enabled {
		d.CertificateSource = "manual"
		d.PKIMount, d.PKIRole, d.CertTTLSeconds = "", "", 0
	} else {
		clearACME(&d)
		d.CertificateSource = "openbao"
		d.PKIMount, d.PKIRole, d.CertTTLSeconds = req.PKIMount, req.PKIRole, req.CertTTLSeconds
		if err := domaincert.ValidateConfig(d); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		bao, err := s.ctrl.BaoClient(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, "OpenBao connection: "+err.Error())
			return
		}
		d, err = domaincert.Issue(r.Context(), bao, d)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	if err := s.peer.ApplyDomain(d); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainToJSON(d))
}

func (s *Server) handleRenewDomainOpenBao(w http.ResponseWriter, r *http.Request) {
	d, ok := s.peer.State().Domains[r.PathValue("id")]
	if !ok {
		writeError(w, http.StatusNotFound, "domain not found")
		return
	}
	if d.CertificateSource == "acme" {
		s.requestACMERenewal(w, d) // the leader issues it on its next pass
		return
	}
	if !s.peer.IsLeader() {
		writeError(w, http.StatusServiceUnavailable, "not the leader")
		return
	}
	if d.CertificateSource != "openbao" {
		writeError(w, http.StatusBadRequest, "domain is not managed by OpenBao or ACME")
		return
	}
	bao, err := s.ctrl.BaoClient(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "OpenBao connection: "+err.Error())
		return
	}
	d, err = domaincert.Issue(r.Context(), bao, d)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if err := s.peer.ApplyDomain(d); err != nil {
		writeError(w, raftHTTPStatus(err), "apply domain: "+err.Error())
		return
	}
	writeJSON(w, domainToJSON(d))
}

// ── Users API handlers ────────────────────────────────────────────────────────

type userJSON struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	Enabled    bool   `json:"enabled"`
	MFAEnabled bool   `json:"mfa_enabled"`
	CreatedAt  int64  `json:"created_at"`
}

func (s *Server) handleListUsers(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	out := make([]userJSON, 0, len(state.Users))
	for _, u := range state.Users {
		out = append(out, userJSON{
			ID:         u.ID,
			Username:   u.Username,
			Enabled:    u.Enabled,
			MFAEnabled: u.MFAEnabled,
			CreatedAt:  u.CreatedAt.Unix(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Username != out[j].Username {
			return out[i].Username < out[j].Username
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, out)
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Username == "" {
		writeError(w, http.StatusBadRequest, "username is required")
		return
	}
	if !s.peer.IsLeader() {
		writeError(w, http.StatusServiceUnavailable, "not the leader")
		return
	}
	if _, found := findUserByUsername(s.peer.State().Users, req.Username); found {
		writeError(w, http.StatusConflict, "username already exists")
		return
	}
	u := types.User{
		ID:        newUserID(),
		Username:  req.Username,
		Enabled:   true,
		CreatedAt: time.Now(),
	}
	if err := s.peer.ApplyUser(u); err != nil {
		writeError(w, raftHTTPStatus(err), "apply user: "+err.Error())
		return
	}
	writeJSON(w, userJSON{
		ID:         u.ID,
		Username:   u.Username,
		Enabled:    u.Enabled,
		MFAEnabled: u.MFAEnabled,
		CreatedAt:  u.CreatedAt.Unix(),
	})
}

func (s *Server) handleToggleUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	existing, ok := state.Users[id]
	if !ok {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	existing.Enabled = !existing.Enabled
	if err := s.peer.ApplyUser(existing); err != nil {
		writeError(w, raftHTTPStatus(err), "apply user: "+err.Error())
		return
	}
	if !existing.Enabled {
		s.revokeUserSessions(existing.ID) // so re-enabling does not revive them
	}
	writeJSON(w, userJSON{
		ID:         existing.ID,
		Username:   existing.Username,
		Enabled:    existing.Enabled,
		MFAEnabled: existing.MFAEnabled,
		CreatedAt:  existing.CreatedAt.Unix(),
	})
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.peer.RemoveUser(id); err != nil {
		writeError(w, raftHTTPStatus(err), "remove user: "+err.Error())
		return
	}
	s.revokeUserSessions(id)
	writeJSON(w, map[string]bool{"accepted": true})
}

func (s *Server) handleResetUserMFA(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	u, ok := state.Users[id]
	if !ok {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	if !s.peer.IsLeader() {
		writeError(w, http.StatusServiceUnavailable, "not the leader")
		return
	}
	u.MFASecret = ""
	u.MFAEnabled = false
	if err := s.peer.ApplyUser(u); err != nil {
		writeError(w, raftHTTPStatus(err), "reset mfa: "+err.Error())
		return
	}
	s.revokeUserSessions(id)
	writeJSON(w, map[string]bool{"ok": true})
}

// ── Registry API handlers ─────────────────────────────────────────────────────

type registryJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Username  string `json:"username"`
	CreatedAt int64  `json:"created_at"`
	// PasswordIn says where the password is kept: "openbao", "cluster" (in the
	// cluster state, because OpenBao is not configured) or "none".
	PasswordIn string `json:"password_in"`
}

func registryJSONOf(r types.Registry) registryJSON {
	return registryJSON{
		ID: r.ID, Name: r.Name, URL: r.URL, Username: r.Username, CreatedAt: r.CreatedAt.Unix(),
		PasswordIn: passwordLocation(r),
	}
}

func passwordLocation(r types.Registry) string {
	switch {
	case r.PasswordPath != "":
		return "openbao"
	case r.Password != "":
		return "cluster"
	}
	return "none"
}

// setRegistryPassword stores pw for reg: in OpenBao when it is configured,
// otherwise in the cluster state. An empty pw leaves reg as it is.
func (s *Server) setRegistryPassword(ctx context.Context, reg *types.Registry, pw string) error {
	if pw == "" {
		return nil
	}
	path, err := s.ctrl.StoreRegistryPassword(ctx, reg.ID, pw)
	if err != nil {
		return err
	}
	if path != "" {
		reg.PasswordPath, reg.Password = path, ""
	} else {
		reg.PasswordPath, reg.Password = "", pw
	}
	return nil
}

func (s *Server) handleListRegistries(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	out := make([]registryJSON, 0, len(state.Registries))
	for _, r := range state.Registries {
		out = append(out, registryJSONOf(r))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, out)
}

func (s *Server) handleCreateRegistry(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" || req.URL == "" {
		writeError(w, http.StatusBadRequest, "name and url are required")
		return
	}
	reg := types.Registry{
		ID:        newRegistryID(),
		Name:      req.Name,
		URL:       strings.TrimRight(req.URL, "/"),
		Username:  req.Username,
		CreatedAt: time.Now().UTC(),
	}
	if err := s.setRegistryPassword(r.Context(), &reg, req.Password); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err := s.peer.ApplyRegistry(reg); err != nil {
		s.ctrl.DeleteRegistryPassword(r.Context(), reg)
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, registryJSONOf(reg))
}

func (s *Server) handleUpdateRegistry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	state := s.peer.State()
	existing, ok := state.Registries[id]
	if !ok {
		writeError(w, http.StatusNotFound, "registry not found")
		return
	}

	updated := types.Registry{
		ID:        existing.ID,
		Name:      existing.Name,
		URL:       existing.URL,
		Username:  existing.Username,
		Password:  existing.Password,
		CreatedAt: existing.CreatedAt,
	}
	if req.Name != "" {
		updated.Name = req.Name
	}
	if req.URL != "" {
		updated.URL = strings.TrimRight(req.URL, "/")
	}
	updated.Username = req.Username
	updated.PasswordPath = existing.PasswordPath
	// Only replace password if a new one is provided; empty string keeps existing.
	if err := s.setRegistryPassword(r.Context(), &updated, req.Password); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	if err := s.peer.ApplyRegistry(updated); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, registryJSONOf(updated))
}

func (s *Server) handleDeleteRegistry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing := s.peer.State().Registries[id]
	if err := s.peer.RemoveRegistry(id); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	s.ctrl.DeleteRegistryPassword(r.Context(), existing)
	writeJSON(w, map[string]bool{"accepted": true})
}

func (s *Server) registryClient(ctx context.Context, id string) (*registry.Client, error) {
	state := s.peer.State()
	reg, ok := state.Registries[id]
	if !ok {
		return nil, fmt.Errorf("registry not found")
	}
	pw, err := s.ctrl.RegistryPassword(ctx, reg)
	if err != nil {
		return nil, fmt.Errorf("read the registry password: %w", err)
	}
	return registry.New(reg.URL, reg.Username, pw), nil
}

func (s *Server) handleRegistryCatalog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	search := r.URL.Query().Get("search")

	client, err := s.registryClient(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	repos, err := client.ListRepos(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "list repos: "+err.Error())
		return
	}
	if search != "" {
		filtered := repos[:0]
		lower := strings.ToLower(search)
		for _, repo := range repos {
			if strings.Contains(strings.ToLower(repo), lower) {
				filtered = append(filtered, repo)
			}
		}
		repos = filtered
	}
	if repos == nil {
		repos = []string{}
	}
	writeJSON(w, map[string][]string{"repos": repos})
}

func (s *Server) handleRegistryTags(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	repo := r.URL.Query().Get("repo")
	if repo == "" {
		writeError(w, http.StatusBadRequest, "repo query param is required")
		return
	}
	client, err := s.registryClient(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	tags, err := client.ListTags(r.Context(), repo)
	if err != nil {
		writeError(w, http.StatusBadGateway, "list tags: "+err.Error())
		return
	}
	if tags == nil {
		tags = []string{}
	}
	writeJSON(w, map[string][]string{"tags": tags})
}

func (s *Server) handleRegistryEnv(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	repo := r.URL.Query().Get("repo")
	tag := r.URL.Query().Get("tag")
	if repo == "" || tag == "" {
		writeError(w, http.StatusBadRequest, "repo and tag query params are required")
		return
	}
	client, err := s.registryClient(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	env, err := client.GetImageEnv(r.Context(), repo, tag)
	if err != nil {
		writeError(w, http.StatusBadGateway, "get env: "+err.Error())
		return
	}
	if env == nil {
		env = []string{}
	}
	writeJSON(w, map[string][]string{"env": env})
}

func (s *Server) handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeError(w, http.StatusBadRequest, "container name is required")
		return
	}
	tail := 200
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			if n > 2000 {
				n = 2000
			}
			tail = n
		}
	}
	logs, err := s.agent.ContainerLogs(r.Context(), name, tail)
	if err != nil {
		writeError(w, http.StatusBadGateway, "get logs: "+err.Error())
		return
	}
	writeJSON(w, map[string]string{"logs": logs})
}

func (s *Server) handleInspectContainer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	detail, err := s.agent.InspectContainer(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusBadGateway, "inspect container: "+err.Error())
		return
	}

	type portBinding struct {
		HostIP   string `json:"host_ip"`
		HostPort string `json:"host_port"`
	}
	type networkEntry struct {
		Name       string `json:"name"`
		Interface  string `json:"interface,omitempty"` // container interface, e.g. eth1, when nerdctl reports one
		IPAddress  string `json:"ip_address"`
		Gateway    string `json:"gateway"`
		MacAddress string `json:"mac_address"`
	}
	type mountEntry struct {
		Type        string `json:"type"`
		Name        string `json:"name"`
		Source      string `json:"source"`
		Destination string `json:"destination"`
		Mode        string `json:"mode"`
		RW          bool   `json:"rw"`
	}
	type resp struct {
		ID             string                   `json:"id"`
		Name           string                   `json:"name"`
		Status         string                   `json:"status"`
		Running        bool                     `json:"running"`
		Pid            int                      `json:"pid"`
		StartedAt      string                   `json:"started_at"`
		Image          string                   `json:"image"`
		Env            []string                 `json:"env"`
		PortBindings   map[string][]portBinding `json:"port_bindings"`
		Networks       []networkEntry           `json:"networks"`
		Mounts         []mountEntry             `json:"mounts"`
		LastCommand    string                   `json:"last_command"`
		ComposeProject string                   `json:"compose_project"`
	}

	out := resp{
		ID:             detail.ID,
		Name:           strings.TrimPrefix(detail.Name, "/"),
		Status:         detail.State.Status,
		Running:        detail.State.Running,
		Pid:            detail.State.Pid,
		StartedAt:      detail.State.StartedAt,
		Image:          detail.Config.Image,
		Env:            detail.Config.Env,
		Mounts:         []mountEntry{},
		Networks:       []networkEntry{},
		LastCommand:    detail.LastCommand,
		ComposeProject: detail.Config.Labels[nerdctl.ComposeProjectLabel],
	}

	out.PortBindings = make(map[string][]portBinding, len(detail.HostConfig.PortBindings))
	for proto, bindings := range detail.HostConfig.PortBindings {
		for _, b := range bindings {
			out.PortBindings[proto] = append(out.PortBindings[proto], portBinding{b.HostIP, b.HostPort})
		}
	}

	for key, n := range detail.NetworkSettings.Networks {
		name, iface := detail.NetworkName(key)
		out.Networks = append(out.Networks, networkEntry{
			Name:       name,
			Interface:  iface,
			IPAddress:  n.IPAddress,
			Gateway:    n.Gateway,
			MacAddress: n.MacAddress,
		})
	}

	for _, m := range detail.Mounts {
		out.Mounts = append(out.Mounts, mountEntry{
			Type:        m.Type,
			Name:        m.Name,
			Source:      m.Source,
			Destination: m.Destination,
			Mode:        m.Mode,
			RW:          m.RW,
		})
	}

	writeJSON(w, out)
}

// handleComposeFile returns the materialized docker-compose.yml for a stack
// exactly as nerdctl compose loaded it — ports rewritten, mesh network and
// secret-volume mounts injected, last-command label set. Deliberately never
// touches the stack's .env file (see Client.ComposeFileContents): that's
// where resolved secret plaintext lives, and it's not served by any handler.
func (s *Server) handleComposeFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	content, err := s.agent.ComposeFileContents(name)
	if err != nil {
		writeError(w, http.StatusNotFound, "read compose file: "+err.Error())
		return
	}
	writeJSON(w, map[string]string{"content": content})
}

func (s *Server) handleRestartContainer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.agent.RestartContainer(r.Context(), name); err != nil {
		writeError(w, http.StatusBadGateway, "restart container: "+err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func newServiceID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

func newRegistryID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

// ── Templates ─────────────────────────────────────────────────────────────────

type templateRequestJSON struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Kind        string   `json:"kind"` // "container" | "stack"
	Replicas    int      `json:"replicas,omitempty"`
	ComposeYAML string   `json:"compose_yaml,omitempty"`
	Image       string   `json:"image,omitempty"`
	Command     []string `json:"command,omitempty"`
	Env         []string `json:"env,omitempty"`
	Ports       []struct {
		ContainerPort uint32 `json:"container_port"`
		Protocol      string `json:"protocol"`
	} `json:"ports,omitempty"`
	Volumes          []volumeJSON      `json:"volumes,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	Namespace        string            `json:"namespace,omitempty"`
	InsecureRegistry bool              `json:"insecure_registry,omitempty"`
	RestartPolicy    string            `json:"restart_policy,omitempty"` // containers only: always|on-failure|never
	Relocatable      bool              `json:"relocatable,omitempty"`
	SecretRefs       map[string]string `json:"secret_refs,omitempty"` // env_var_name → secret_name; resolved at placement
	ConfigRefs       map[string]string `json:"config_refs,omitempty"` // env_var_name → config_name; resolved at placement
	SecretMounts     []secretMountJSON `json:"secret_mounts,omitempty"`
	ConfigMounts     []configMountJSON `json:"config_mounts,omitempty"`
	limitsJSON
	secretDeclJSON
}

// volumeJSON mirrors types.VolumeMount. Type "secret" mounts a secret as a
// file at Target (default "/run/secrets/<Source>") on a container-kind
// workload; Source is the secret name in that case, resolved from OpenBao at
// placement time. The stack equivalent is secretMountJSON/ComposeSecretMount.
type volumeJSON struct {
	Source   string `json:"source"`
	Target   string `json:"target,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"`
	Type     string `json:"type,omitempty"`
	Mode     uint32 `json:"mode,omitempty"`
}

type secretMountJSON struct {
	Service    string `json:"service"`
	SecretName string `json:"secret_name"`
	Target     string `json:"target,omitempty"`
	Mode       uint32 `json:"mode,omitempty"`
}

type configMountJSON struct {
	Service    string `json:"service"`
	ConfigName string `json:"config_name"`
	Target     string `json:"target,omitempty"`
	Mode       uint32 `json:"mode,omitempty"`
}

// limitsJSON is a container's CPU and memory limit, as typed.
type limitsJSON struct {
	CPUs   string `json:"cpus,omitempty"`
	Memory string `json:"memory,omitempty"`
}

func (l limitsJSON) parse() (cpuMillis uint32, memoryBytes uint64, err error) {
	if cpuMillis, err = types.ParseCPUs(l.CPUs); err != nil {
		return 0, 0, err
	}
	memoryBytes, err = types.ParseMemory(l.Memory)
	return cpuMillis, memoryBytes, err
}

func limitsOf(c types.ContainerSpec) (l limitsJSON) {
	if c.CPUMillis != 0 {
		l.CPUs = types.FormatCPUs(uint64(c.CPUMillis))
	}
	if c.MemoryBytes != 0 {
		// Exact, so that saving a definition unchanged keeps the same limit.
		l.Memory = strconv.FormatUint(c.MemoryBytes, 10)
		if short := types.FormatMemory(c.MemoryBytes); func() bool {
			n, err := types.ParseMemory(short)
			return err == nil && n == c.MemoryBytes
		}() {
			l.Memory = short
		}
	}
	return l
}

type templateJSON struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Description      string            `json:"description"`
	Kind             string            `json:"kind"`
	Replicas         int               `json:"replicas"`
	ComposeYAML      string            `json:"compose_yaml,omitempty"`
	Image            string            `json:"image,omitempty"`
	InsecureRegistry bool              `json:"insecure_registry,omitempty"`
	RestartPolicy    string            `json:"restart_policy,omitempty"`
	Relocatable      bool              `json:"relocatable,omitempty"`
	Volumes          []volumeJSON      `json:"volumes,omitempty"`
	SecretRefs       map[string]string `json:"secret_refs,omitempty"`
	ConfigRefs       map[string]string `json:"config_refs,omitempty"`
	SecretMounts     []secretMountJSON `json:"secret_mounts,omitempty"`
	ConfigMounts     []configMountJSON `json:"config_mounts,omitempty"`
	CreatedAt        int64             `json:"created_at"`
	limitsJSON
	secretDeclJSON
}

func templateToJSON(t types.WorkloadTemplate) templateJSON {
	out := templateJSON{
		ID:          t.ID,
		Name:        t.Name,
		Description: t.Description,
		Kind:        kindString(t.Kind),
		CreatedAt:   t.CreatedAt.Unix(),
	}
	if t.Stack != nil {
		out.Replicas = max(1, t.Stack.Replicas)
		out.ComposeYAML = t.Stack.ComposeYAML
		out.InsecureRegistry = t.Stack.InsecureRegistry
		out.Relocatable = t.Stack.Relocatable
		out.SecretRefs = t.Stack.SecretRefs
		out.ConfigRefs = t.Stack.ConfigRefs
		out.secretDeclJSON = secretDecls(t.Stack.Secrets, t.Stack.SecretOwners)
		for _, m := range t.Stack.SecretMounts {
			out.SecretMounts = append(out.SecretMounts, secretMountJSON{
				Service:    m.Service,
				SecretName: m.SecretName,
				Target:     m.Target,
				Mode:       m.Mode,
			})
		}
		for _, m := range t.Stack.ConfigMounts {
			out.ConfigMounts = append(out.ConfigMounts, configMountJSON{Service: m.Service, ConfigName: m.ConfigName, Target: m.Target, Mode: m.Mode})
		}
	}
	if t.Container != nil {
		out.Replicas = max(1, t.Container.Replicas)
		out.Image = t.Container.Image
		out.InsecureRegistry = t.Container.InsecureRegistry
		out.RestartPolicy = string(t.Container.RestartPolicy)
		out.limitsJSON = limitsOf(*t.Container)
		out.Relocatable = t.Container.Relocatable
		out.SecretRefs = t.Container.SecretRefs
		out.ConfigRefs = t.Container.ConfigRefs
		out.secretDeclJSON = secretDecls(t.Container.Secrets, t.Container.SecretOwners)
		for _, v := range t.Container.Volumes {
			out.Volumes = append(out.Volumes, volumeJSON{
				Source:   v.Source,
				Target:   v.Target,
				ReadOnly: v.ReadOnly,
				Type:     string(v.Type),
				Mode:     v.Mode,
			})
		}
	}
	return out
}

func templateFromRequest(req templateRequestJSON) (types.WorkloadTemplate, error) {
	if req.Replicas < 0 {
		return types.WorkloadTemplate{}, fmt.Errorf("replicas must be at least 1")
	}
	if req.Replicas == 0 {
		req.Replicas = 1
	}
	t := types.WorkloadTemplate{
		Name:        req.Name,
		Description: req.Description,
	}
	switch req.Kind {
	case "stack":
		t.Kind = types.KindStack
		stack := &types.ComposeStackSpec{
			Replicas:         req.Replicas,
			ComposeYAML:      req.ComposeYAML,
			InsecureRegistry: req.InsecureRegistry,
			Relocatable:      req.Relocatable,
			SecretRefs:       req.SecretRefs,
			ConfigRefs:       req.ConfigRefs,
			Secrets:          req.secrets(),
			SecretOwners:     req.SecretOwners,
		}
		for _, m := range req.SecretMounts {
			stack.SecretMounts = append(stack.SecretMounts, types.ComposeSecretMount{
				Service:    m.Service,
				SecretName: m.SecretName,
				Target:     m.Target,
				Mode:       m.Mode,
			})
		}
		for _, m := range req.ConfigMounts {
			stack.ConfigMounts = append(stack.ConfigMounts, types.ComposeConfigMount{Service: m.Service, ConfigName: m.ConfigName, Target: m.Target, Mode: m.Mode})
		}
		t.Stack = stack
	case "container":
		t.Kind = types.KindContainer
		spec := types.ContainerSpec{
			Replicas:         req.Replicas,
			Image:            req.Image,
			Command:          req.Command,
			Env:              req.Env,
			Labels:           req.Labels,
			Namespace:        req.Namespace,
			InsecureRegistry: req.InsecureRegistry,
			RestartPolicy:    types.RestartPolicy(req.RestartPolicy),
			Relocatable:      req.Relocatable,
			SecretRefs:       req.SecretRefs,
			ConfigRefs:       req.ConfigRefs,
			Secrets:          req.secrets(),
			SecretOwners:     req.SecretOwners,
		}
		var err error
		if spec.CPUMillis, spec.MemoryBytes, err = req.parse(); err != nil {
			return t, err
		}
		if err := spec.RestartPolicy.Validate(); err != nil {
			return t, err
		}
		for _, p := range req.Ports {
			spec.Ports = append(spec.Ports, types.PortMapping{ContainerPort: p.ContainerPort, Protocol: p.Protocol})
		}
		for _, v := range req.Volumes {
			spec.Volumes = append(spec.Volumes, types.VolumeMount{
				Source:   v.Source,
				Target:   v.Target,
				ReadOnly: v.ReadOnly,
				Type:     types.VolumeType(v.Type),
				Mode:     v.Mode,
			})
		}
		t.Container = &spec
	default:
		return t, fmt.Errorf("kind must be \"container\" or \"stack\"")
	}
	return t, checkTemplateSecrets(t)
}

func (s *Server) handleListTemplates(w http.ResponseWriter, _ *http.Request) {
	templates := s.peer.State().Templates
	out := make([]templateJSON, 0, len(templates))
	for _, t := range templates {
		out = append(out, templateToJSON(t))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, out)
}

func (s *Server) handleCreateTemplate(w http.ResponseWriter, r *http.Request) {
	var req templateRequestJSON
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	t, err := templateFromRequest(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	t.ID = newTemplateID()
	t.CreatedAt = time.Now()
	if err := s.peer.ApplyTemplate(t); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, templateToJSON(t))
}

func (s *Server) handleUpdateTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	if _, ok := state.Templates[id]; !ok {
		writeError(w, http.StatusNotFound, "template not found")
		return
	}
	var req templateRequestJSON
	var sent map[string]json.RawMessage // which settings the client mentioned
	body, err := io.ReadAll(r.Body)
	if err != nil || json.Unmarshal(body, &req) != nil || json.Unmarshal(body, &sent) != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	t, err := templateFromRequest(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	keepUnsentSettings(&t, state.Templates[id], sent)
	t.ID = id
	t.CreatedAt = state.Templates[id].CreatedAt
	if err := s.peer.ApplyTemplate(t); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, templateToJSON(t))
}

func (s *Server) handleDeleteTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Moves to Deleted items; see handleDeleteDeleted for removing it for good.
	if err := s.peer.DeleteTemplate(id, time.Now()); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

func (s *Server) handleDeployTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	t, ok := state.Templates[id]
	if !ok {
		writeError(w, http.StatusNotFound, "template not found")
		return
	}
	if (t.Kind == types.KindContainer && t.Container == nil) ||
		(t.Kind == types.KindStack && t.Stack == nil) ||
		(t.Kind != types.KindContainer && t.Kind != types.KindStack) {
		writeError(w, http.StatusBadRequest, "template has no valid workload spec")
		return
	}

	next := types.Workload{Kind: t.Kind}
	if t.Kind == types.KindContainer {
		spec := *t.Container
		spec.Name = t.Name
		next.Container = &spec
	} else {
		spec := *t.Stack
		spec.Name = t.Name
		next.Stack = &spec
	}
	if refused(w, s.ctrl.CheckNameNotOwned(t.Name)) {
		return
	}
	if resp, handled, err := s.ctrl.RedeployKeepingData(r.Context(), next); handled {
		if err != nil {
			st, _ := status.FromError(err)
			writeError(w, grpcHTTPStatus(st.Code()), st.Message())
			return
		}
		writeJSON(w, resp)
		return
	}

	// A replicated workload keeps its parent identity. The reconciler replaces
	// children one by one when their spec differs from the updated parent.
	for _, wl := range state.Workloads {
		if workloadName(wl) != t.Name {
			continue
		}
		if wl.Kind == t.Kind && wl.GroupName == "" && wl.ReplicaCount() > 1 {
			updated := wl
			rolling := false
			switch t.Kind {
			case types.KindContainer:
				if t.Container != nil && t.Container.Replicas > 1 {
					spec := *t.Container
					spec.Name = t.Name
					updated.Container = &spec
					rolling = true
				}
			case types.KindStack:
				if t.Stack != nil && t.Stack.Replicas > 1 {
					spec := *t.Stack
					spec.Name = t.Name
					updated.Stack = &spec
					rolling = true
				}
			}
			if rolling {
				updated.Phase = types.PhasePending
				updated.Rollout++ // replace every replica, changed or not
				if _, err := s.peer.UpdateWorkload(updated); err != nil {
					code := raftHTTPStatus(err)
					if errors.Is(err, internraft.ErrStaleWorkload) {
						code = http.StatusConflict // try again
					}
					writeError(w, code, "start rolling redeploy: "+err.Error())
					return
				}
				writeJSON(w, &gen.SubmitResponse{WorkloadId: wl.ID, Accepted: true})
				return
			}
		}
		if refused(w, s.ctrl.CheckCapacity(next)) {
			return
		}
		removed, err := s.ctrl.RemoveWorkload(r.Context(), &gen.RemoveWorkloadRequest{WorkloadId: wl.ID})
		if err != nil {
			st, _ := status.FromError(err)
			writeError(w, grpcHTTPStatus(st.Code()), "stop previous workload: "+st.Message())
			return
		}
		if removed == nil || !removed.Accepted {
			reason := "unknown removal error"
			if removed != nil {
				reason = removed.Reason
			}
			writeError(w, http.StatusConflict, "stop previous workload: "+reason)
			return
		}
	}

	var resp *gen.SubmitResponse
	var err error
	switch t.Kind {
	case types.KindStack:
		if t.Stack == nil {
			writeError(w, http.StatusBadRequest, "template has no stack spec")
			return
		}
		stackSpec := types.ComposeStackSpecToProto(*t.Stack)
		stackSpec.Name = t.Name
		resp, err = s.ctrl.SubmitStack(r.Context(), &gen.SubmitStackRequest{Spec: stackSpec})
	case types.KindContainer:
		if t.Container == nil {
			writeError(w, http.StatusBadRequest, "template has no container spec")
			return
		}
		containerSpec := types.ContainerSpecToProto(*t.Container)
		containerSpec.Name = t.Name
		resp, err = s.ctrl.SubmitContainer(r.Context(), &gen.SubmitContainerRequest{
			Spec: containerSpec,
		})
	default:
		writeError(w, http.StatusBadRequest, "unknown template kind")
		return
	}
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

// handleExportTemplate downloads a single template as a portable YAML file,
// independent of the full-cluster export bundle.
func (s *Server) handleExportTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	t, ok := state.Templates[id]
	if !ok {
		writeError(w, http.StatusNotFound, "template not found")
		return
	}
	bundle := export.TemplateFromWorkload(t)
	data, err := bundle.Marshal()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "marshal: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="template-%s.yaml"`, sanitizeFilename(t.Name)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// handleImportTemplate creates (or, with ?overwrite=true, replaces) a single
// template from a previously exported single-template YAML file.
func (s *Server) handleImportTemplate(w http.ResponseWriter, r *http.Request) {
	overwrite := r.URL.Query().Get("overwrite") == "true"
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	bundle, err := export.UnmarshalTemplate(data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	state := s.peer.State()
	id := newTemplateID()
	createdAt := time.Now()
	for _, existing := range state.Templates {
		if existing.Name != bundle.Template.Name {
			continue
		}
		if !overwrite {
			writeError(w, http.StatusConflict, fmt.Sprintf("template %q already exists", bundle.Template.Name))
			return
		}
		id = existing.ID
		createdAt = existing.CreatedAt
		break
	}

	t := templateFromEntry(bundle.Template, id, createdAt)
	if err := checkTemplateSecrets(t); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.peer.ApplyTemplate(t); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, templateToJSON(t))
}

// sanitizeFilename strips characters that would break a Content-Disposition
// header or be unwelcome in a downloaded filename, keeping alphanumerics,
// dots, dashes, and underscores.
func sanitizeFilename(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, name)
}

func newTemplateID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

func newUserID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

func hasActiveUsers(users map[string]types.User) bool {
	for _, u := range users {
		if u.Enabled {
			return true
		}
	}
	return false
}

func findUserByUsername(users map[string]types.User, username string) (types.User, bool) {
	for _, u := range users {
		if u.Username == username {
			return u, true
		}
	}
	return types.User{}, false
}

// validateDomainCertificate checks that the presented leaf can serve this domain.
// Trust is intentionally left to clients: locally generated domain certificates
// are self-signed, while public domains should use a trusted CA chain.
func validateDomainCertificate(name, certPEM, keyPEM string) error {
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return fmt.Errorf("certificate and private key: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("parse leaf certificate: %w", err)
	}
	if err := leaf.VerifyHostname(name); err != nil {
		return fmt.Errorf("certificate does not cover %q: %w", name, err)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return fmt.Errorf("certificate is outside its validity period")
	}
	return nil
}

// generateSelfSignedCert creates an ECDSA P-256 self-signed certificate for
// the given DNS name, valid for one year. Returns PEM-encoded cert and key.
func generateSelfSignedCert(name string) (certPEM, keyPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, err := crand.Int(crand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(crand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	certBuf := &bytes.Buffer{}
	if err := pem.Encode(certBuf, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		return "", "", err
	}
	keyDer, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", err
	}
	keyBuf := &bytes.Buffer{}
	if err := pem.Encode(keyBuf, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer}); err != nil {
		return "", "", err
	}
	return certBuf.String(), keyBuf.String(), nil
}

// csrSubject holds the optional X.509 subject fields a user can supply when
// generating a CSR. The Common Name is always taken from the domain name.
type csrSubject struct {
	Organization       string `json:"organization"`
	OrganizationalUnit string `json:"organizational_unit"`
	Country            string `json:"country"`
	State              string `json:"state"`
	Locality           string `json:"locality"`
	EmailAddress       string `json:"email_address"`
}

// generateCSR creates a PEM-encoded certificate signing request from the
// given PEM private key. Handles EC PRIVATE KEY, RSA PRIVATE KEY, and PKCS8.
func generateCSR(name, keyPEM string, subj csrSubject) (string, error) {
	block, _ := pem.Decode([]byte(keyPEM))
	if block == nil {
		return "", fmt.Errorf("failed to decode PEM block")
	}
	var privKey crypto.Signer
	var err error
	switch block.Type {
	case "EC PRIVATE KEY":
		privKey, err = x509.ParseECPrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		privKey, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		k, e := x509.ParsePKCS8PrivateKey(block.Bytes)
		if e != nil {
			return "", fmt.Errorf("parse PKCS8 key: %w", e)
		}
		var ok bool
		privKey, ok = k.(crypto.Signer)
		if !ok {
			return "", fmt.Errorf("unsupported key type in PKCS8 block")
		}
	default:
		return "", fmt.Errorf("unsupported PEM block type: %s", block.Type)
	}
	if err != nil {
		return "", fmt.Errorf("parse key: %w", err)
	}
	subject := pkix.Name{CommonName: name}
	if subj.Organization != "" {
		subject.Organization = []string{subj.Organization}
	}
	if subj.OrganizationalUnit != "" {
		subject.OrganizationalUnit = []string{subj.OrganizationalUnit}
	}
	if subj.Country != "" {
		subject.Country = []string{subj.Country}
	}
	if subj.State != "" {
		subject.Province = []string{subj.State}
	}
	if subj.Locality != "" {
		subject.Locality = []string{subj.Locality}
	}
	template := &x509.CertificateRequest{
		Subject:        subject,
		DNSNames:       []string{name},
		EmailAddresses: nil,
	}
	if subj.EmailAddress != "" {
		template.EmailAddresses = []string{subj.EmailAddress}
	}
	csrDER, err := x509.CreateCertificateRequest(crand.Reader, template, privKey)
	if err != nil {
		return "", fmt.Errorf("create CSR: %w", err)
	}
	buf := &bytes.Buffer{}
	if err := pem.Encode(buf, &pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// newDomainID generates a short random hex ID for domains.
func newDomainID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

func workloadName(wl types.Workload) string {
	if wl.Container != nil {
		return wl.Container.Name
	}
	if wl.Stack != nil {
		return wl.Stack.Name
	}
	return ""
}

// ── Secret API handlers ────────────────────────────────────────────────────────

type secretJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt int64  `json:"created_at"`
}

func newSecretID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

func (s *Server) handleListSecrets(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	out := make([]secretJSON, 0, len(state.Secrets))
	for _, sec := range state.Secrets {
		out = append(out, secretJSON{ID: sec.ID, Name: sec.Name, CreatedAt: sec.CreatedAt.Unix()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, out)
}

func (s *Server) handleCreateSecret(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" || req.Value == "" {
		writeError(w, http.StatusBadRequest, "name and value are required")
		return
	}
	if err := types.ValidateStoredName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The OpenBao path is derived from the name, so writing first for a name
	// that already exists would overwrite that secret's value.
	for _, existing := range s.peer.State().Secrets {
		if existing.Name == req.Name {
			writeError(w, http.StatusConflict, fmt.Sprintf("secret name %q already exists", req.Name))
			return
		}
	}
	bao, err := s.ctrl.BaoClient(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err := bao.Health(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "openbao unreachable: "+err.Error())
		return
	}
	sec := types.Secret{
		ID:        newSecretID(),
		Name:      req.Name,
		BaoPath:   "orchestrator/" + req.Name,
		CreatedAt: time.Now().UTC(),
	}
	if err := bao.Write(r.Context(), sec.BaoPath, req.Value); err != nil {
		writeError(w, http.StatusInternalServerError, "write to openbao: "+err.Error())
		return
	}
	if err := s.peer.ApplySecret(sec); err != nil {
		// See CreateSecret in internal/control: a rejected name means the path
		// belongs to a secret that won a concurrent create.
		if !internraft.IsRejected(err) {
			_ = bao.Delete(r.Context(), sec.BaoPath)
		}
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, secretJSON{ID: sec.ID, Name: sec.Name, CreatedAt: sec.CreatedAt.Unix()})
}

func (s *Server) handleDeleteSecret(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	sec, ok := state.Secrets[id]
	if !ok {
		writeError(w, http.StatusNotFound, "secret not found")
		return
	}
	if bao, err := s.ctrl.BaoClient(r.Context()); err == nil {
		_ = bao.Delete(r.Context(), sec.BaoPath)
	}
	if err := s.peer.RemoveSecret(id); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

func (s *Server) handleUpdateSecret(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	sec, ok := state.Secrets[id]
	if !ok {
		writeError(w, http.StatusNotFound, "secret not found")
		return
	}
	var req struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Value == "" {
		writeError(w, http.StatusBadRequest, "value is required")
		return
	}
	bao, err := s.ctrl.BaoClient(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err := bao.Health(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "openbao unreachable: "+err.Error())
		return
	}
	// Overwrites the value at the existing KV v2 path; ID/Name/BaoPath are
	// unchanged so no Raft log entry is needed — only OpenBao state moves.
	if err := bao.Write(r.Context(), sec.BaoPath, req.Value); err != nil {
		writeError(w, http.StatusInternalServerError, "write to openbao: "+err.Error())
		return
	}
	writeJSON(w, secretJSON{ID: sec.ID, Name: sec.Name, CreatedAt: sec.CreatedAt.Unix()})
}

type configValueJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Value     string `json:"value"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

func newConfigValueID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

func configValueToJSON(cv types.ConfigValue) configValueJSON {
	return configValueJSON{ID: cv.ID, Name: cv.Name, Value: cv.Value, CreatedAt: cv.CreatedAt.Unix(), UpdatedAt: cv.UpdatedAt.Unix()}
}

func (s *Server) handleListConfigValues(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	out := make([]configValueJSON, 0, len(state.ConfigValues))
	for _, cv := range state.ConfigValues {
		out = append(out, configValueToJSON(cv))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, out)
}

func (s *Server) handleCreateConfigValue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" || req.Value == "" {
		writeError(w, http.StatusBadRequest, "name and value are required")
		return
	}
	if err := types.ValidateStoredName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now().UTC()
	cv := types.ConfigValue{
		ID:        newConfigValueID(),
		Name:      req.Name,
		Value:     req.Value,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.peer.ApplyConfigValue(cv); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, configValueToJSON(cv))
}

func (s *Server) handleUpdateConfigValue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	cv, ok := state.ConfigValues[id]
	if !ok {
		writeError(w, http.StatusNotFound, "config value not found")
		return
	}
	var req struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Value == "" {
		writeError(w, http.StatusBadRequest, "value is required")
		return
	}
	cv.Value = req.Value
	cv.UpdatedAt = time.Now().UTC()
	if err := s.peer.ApplyConfigValue(cv); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, configValueToJSON(cv))
}

func (s *Server) handleDeleteConfigValue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := s.peer.State()
	if _, ok := state.ConfigValues[id]; !ok {
		writeError(w, http.StatusNotFound, "config value not found")
		return
	}
	if err := s.peer.RemoveConfigValue(id); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

// ── Cron job API handlers ────────────────────────────────────────────────────
// Thin wrappers over the ControlService methods on s.ctrl — those hold all
// the business logic (validation, leader gating, the RunCronJobNow
// claim/execute sequence), so it's implemented once and serves both ctl
// (real gRPC) and these REST handlers (in-process calls to the same Server).

// cronJobJSON mirrors gen.CronJobSpec but with human-readable string enums
// (raw proto enums serialize as bare integers via encoding/json, which is
// what every other enum in this API deliberately avoids — see
// nodeStatusString) plus a server-computed NextRunAt, so the web UI doesn't
// need to duplicate cron-parsing logic in TypeScript.
type cronJobJSON struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Schedule         string   `json:"schedule"`
	Image            string   `json:"image"`
	Command          []string `json:"command"`
	Env              []string `json:"env"`
	Networks         []string `json:"networks"`
	InsecureRegistry bool     `json:"insecure_registry"`
	TimeoutSeconds   int64    `json:"timeout_seconds"`
	DeliveryTag      string   `json:"delivery_tag"` // "at_least_once" | "at_most_once"
	Paused           bool     `json:"paused"`
	CreatedAt        int64    `json:"created_at"`
	UpdatedAt        int64    `json:"updated_at"`
	NextRunAt        int64    `json:"next_run_at,omitempty"` // 0 if paused or unparseable
}

func cronDeliveryTagString(d gen.DeliveryTag) string {
	if d == gen.DeliveryTag_AT_MOST_ONCE {
		return "at_most_once"
	}
	return "at_least_once"
}

func cronFiringStatusString(s gen.FiringStatus) string {
	switch s {
	case gen.FiringStatus_FIRING_CLAIMED:
		return "claimed"
	case gen.FiringStatus_FIRING_RUNNING:
		return "running"
	case gen.FiringStatus_FIRING_SUCCEEDED:
		return "succeeded"
	case gen.FiringStatus_FIRING_FAILED:
		return "failed"
	case gen.FiringStatus_FIRING_LOST:
		return "lost"
	default:
		return "unknown"
	}
}

func cronJobToJSON(job *gen.CronJobSpec) cronJobJSON {
	out := cronJobJSON{
		ID: job.Id, Name: job.Name, Schedule: job.Schedule, Image: job.Image,
		Command: job.Command, Env: job.Env, Networks: job.Networks,
		InsecureRegistry: job.InsecureRegistry, TimeoutSeconds: job.TimeoutSeconds,
		DeliveryTag: cronDeliveryTagString(job.DeliveryTag), Paused: job.Paused,
		CreatedAt: job.CreatedAt, UpdatedAt: job.UpdatedAt,
	}
	if !job.Paused {
		if sched, err := cron.ParseStandard(job.Schedule); err == nil {
			out.NextRunAt = sched.Next(time.Now()).Unix()
		}
	}
	return out
}

func cronFiringToJSON(fr *gen.CronFiring) cronFiringJSON {
	return cronFiringJSON{
		ID: fr.Id, JobID: fr.JobId, NodeID: fr.NodeId, ScheduledAt: fr.ScheduledAt,
		Status: cronFiringStatusString(fr.Status), Attempt: fr.Attempt,
		ClaimedAt: fr.ClaimedAt, StartedAt: fr.StartedAt, FinishedAt: fr.FinishedAt,
		ExitCode: fr.ExitCode, DurationMS: fr.DurationMs,
		OutputTail: fr.OutputTail, Error: fr.Error,
	}
}

type cronFiringJSON struct {
	ID          string `json:"id"`
	JobID       string `json:"job_id"`
	NodeID      string `json:"node_id"`
	ScheduledAt int64  `json:"scheduled_at"`
	Status      string `json:"status"` // "claimed" | "running" | "succeeded" | "failed" | "lost"
	Attempt     int32  `json:"attempt"`
	ClaimedAt   int64  `json:"claimed_at"`
	StartedAt   int64  `json:"started_at"`
	FinishedAt  int64  `json:"finished_at"`
	ExitCode    int32  `json:"exit_code"`
	DurationMS  int64  `json:"duration_ms"`
	OutputTail  string `json:"output_tail"`
	Error       string `json:"error"`
}

func (s *Server) handleListCronJobs(w http.ResponseWriter, r *http.Request) {
	resp, err := s.ctrl.ListCronJobs(r.Context(), &gen.ListCronJobsRequest{})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	out := make([]cronJobJSON, 0, len(resp.Jobs))
	for _, job := range resp.Jobs {
		out = append(out, cronJobToJSON(job))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, out)
}

func (s *Server) handleCreateCronJob(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name             string   `json:"name"`
		Schedule         string   `json:"schedule"`
		Image            string   `json:"image"`
		Command          []string `json:"command"`
		Env              []string `json:"env"`
		Networks         []string `json:"networks"`
		InsecureRegistry bool     `json:"insecure_registry"`
		TimeoutSeconds   int64    `json:"timeout_seconds"`
		DeliveryTag      string   `json:"delivery_tag"` // "at_least_once" | "at_most_once"
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	deliveryTag := gen.DeliveryTag_AT_LEAST_ONCE
	if req.DeliveryTag == "at_most_once" {
		deliveryTag = gen.DeliveryTag_AT_MOST_ONCE
	}
	resp, err := s.ctrl.CreateCronJob(r.Context(), &gen.CreateCronJobRequest{
		Name:             req.Name,
		Schedule:         req.Schedule,
		Image:            req.Image,
		Command:          req.Command,
		Env:              req.Env,
		Networks:         req.Networks,
		InsecureRegistry: req.InsecureRegistry,
		TimeoutSeconds:   req.TimeoutSeconds,
		DeliveryTag:      deliveryTag,
	})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleDeleteCronJob(w http.ResponseWriter, r *http.Request) {
	resp, err := s.ctrl.DeleteCronJob(r.Context(), &gen.DeleteCronJobRequest{JobId: r.PathValue("id")})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleSetCronJobPaused(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paused bool `json:"paused"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	resp, err := s.ctrl.SetCronJobPaused(r.Context(), &gen.SetCronJobPausedRequest{JobId: r.PathValue("id"), Paused: req.Paused})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleRunCronJobNow(w http.ResponseWriter, r *http.Request) {
	resp, err := s.ctrl.RunCronJobNow(r.Context(), &gen.RunCronJobNowRequest{JobId: r.PathValue("id")})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, resp)
}

func (s *Server) handleListCronFirings(w http.ResponseWriter, r *http.Request) {
	resp, err := s.ctrl.ListCronFirings(r.Context(), &gen.ListCronFiringsRequest{JobId: r.PathValue("id")})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	out := make([]cronFiringJSON, 0, len(resp.Firings))
	for _, fr := range resp.Firings {
		out = append(out, cronFiringToJSON(fr))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ScheduledAt > out[j].ScheduledAt }) // most recent first
	writeJSON(w, out)
}

// ── OpenBao API handlers ───────────────────────────────────────────────────────

type openBaoStatusJSON struct {
	Configured         bool   `json:"configured"`
	Address            string `json:"address,omitempty"`
	Mount              string `json:"mount,omitempty"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
	RoleID             string `json:"roleId,omitempty"`
	AuthMount          string `json:"authMount,omitempty"`
	Connected          bool   `json:"connected"`
	Error              string `json:"error,omitempty"`

	WorkloadSecretsReady bool   `json:"workloadSecretsReady"`
	WorkloadSecretsError string `json:"workloadSecretsError,omitempty"`
}

func (s *Server) handleOpenBaoStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		writeJSON(w, openBaoStatusJSON{Configured: false})
		return
	}
	out := openBaoStatusJSON{
		Configured:         true,
		Address:            cfg.Address,
		Mount:              cfg.Mount,
		InsecureSkipVerify: cfg.InsecureSkipVerify,
		RoleID:             cfg.RoleID,
		AuthMount:          cfg.AuthMount,
	}
	bao, err := s.ctrl.BaoClient(r.Context())
	if err != nil {
		out.Error = err.Error()
		writeJSON(w, out)
		return
	}
	if err := bao.Health(r.Context()); err != nil {
		out.Error = err.Error()
	} else {
		out.Connected = true
		if err := s.ctrl.CheckWorkloadSecrets(r.Context()); err != nil {
			out.WorkloadSecretsError = err.Error()
		} else {
			out.WorkloadSecretsReady = true
		}
	}
	writeJSON(w, out)
}

func (s *Server) handleSetOpenBaoConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Address            string `json:"address"`
		Token              string `json:"token"`
		Mount              string `json:"mount"`
		InsecureSkipVerify bool   `json:"insecureSkipVerify"`
		RoleID             string `json:"roleId"`
		SecretID           string `json:"secretId"`
		AuthMount          string `json:"authMount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Address == "" {
		writeError(w, http.StatusBadRequest, "address is required")
		return
	}
	cfg := types.OpenBaoConfig{
		Address:            req.Address,
		Token:              req.Token,
		Mount:              req.Mount,
		InsecureSkipVerify: req.InsecureSkipVerify,
		RoleID:             req.RoleID,
		SecretID:           req.SecretID,
		AuthMount:          req.AuthMount,
	}
	// Validate the connection (and, for AppRole, the login itself) before persisting.
	caBundle := types.OpenBaoTrustBundle(s.peer.State().TrustedCAs)
	bao, err := s.ctrl.BaoSession().Client(r.Context(), cfg, caBundle)
	if err != nil {
		writeError(w, http.StatusBadGateway, "login failed: "+err.Error())
		return
	}
	if err := bao.Health(r.Context()); err != nil {
		writeError(w, http.StatusBadGateway, "health check failed: "+err.Error())
		return
	}
	if err := bao.CheckSecretAccess(r.Context(), types.SecretPathPrefix); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := s.peer.SetOpenBaoConfig(cfg); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

type baoSealStatusJSON struct {
	Configured  bool   `json:"configured"`
	Reachable   bool   `json:"reachable"`
	Error       string `json:"error,omitempty"`
	Initialized bool   `json:"initialized"`
	Sealed      bool   `json:"sealed"`
	Progress    int    `json:"progress"`
	Threshold   int    `json:"threshold"`
	Shares      int    `json:"shares"`
}

// handleBaoSealStatus reports OpenBao's initialization/seal state. It builds
// its own client directly (not via openBaoClient's Health gate) since
// /v1/sys/seal-status — unlike most endpoints — must be readable while sealed.
func (s *Server) handleBaoSealStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		writeJSON(w, baoSealStatusJSON{Configured: false})
		return
	}
	caBundle := types.OpenBaoTrustBundle(s.peer.State().TrustedCAs)
	bao := baoclient.New(cfg.Address, cfg.Token, cfg.Mount, caBundle, cfg.InsecureSkipVerify)
	st, err := bao.SealStatus(r.Context())
	if err != nil {
		writeJSON(w, baoSealStatusJSON{Configured: true, Error: err.Error()})
		return
	}
	writeJSON(w, baoSealStatusJSON{
		Configured:  true,
		Reachable:   true,
		Initialized: st.Initialized,
		Sealed:      st.Sealed,
		Progress:    st.Progress,
		Threshold:   st.Threshold,
		Shares:      st.Shares,
	})
}

// handleUnsealBao submits one Shamir unseal key share to OpenBao.
func (s *Server) handleUnsealBao(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Key == "" {
		writeError(w, http.StatusBadRequest, "key is required")
		return
	}
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		writeError(w, http.StatusBadRequest, "OpenBao is not configured — add connection details on the Secrets page")
		return
	}
	// Built directly, not via the AppRole session: /v1/sys/unseal needs no
	// token at all, and while sealed an AppRole login would fail anyway.
	caBundle := types.OpenBaoTrustBundle(s.peer.State().TrustedCAs)
	bao := baoclient.New(cfg.Address, cfg.Token, cfg.Mount, caBundle, cfg.InsecureSkipVerify)
	st, err := bao.Unseal(r.Context(), req.Key)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, baoSealStatusJSON{
		Configured: true,
		Reachable:  true,
		Sealed:     st.Sealed,
		Progress:   st.Progress,
		Threshold:  st.Threshold,
		Shares:     st.Shares,
	})
}

// ── Trusted CA API handlers ────────────────────────────────────────────────────

type trustedCAJSON struct {
	ID                  string `json:"id"`
	Label               string `json:"label"`
	PEM                 string `json:"pem"`
	AppliesToOpenBao    bool   `json:"appliesToOpenBao"`
	AppliesToRegistries bool   `json:"appliesToRegistries"`
	NotAfter            int64  `json:"notAfter,omitempty"`
	Expired             bool   `json:"expired"`
	CreatedAt           int64  `json:"createdAt"`
}

func trustedCAToJSON(ca types.TrustedCA) trustedCAJSON {
	out := trustedCAJSON{
		ID:                  ca.ID,
		Label:               ca.Label,
		PEM:                 ca.PEM,
		AppliesToOpenBao:    ca.AppliesToOpenBao,
		AppliesToRegistries: ca.AppliesToRegistries,
		Expired:             ca.Expired(),
		CreatedAt:           ca.CreatedAt.Unix(),
	}
	if cert, err := ca.ParseCert(); err == nil {
		out.NotAfter = cert.NotAfter.Unix()
	}
	return out
}

func newTrustedCAID() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}

func (s *Server) handleListTrustedCAs(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	out := make([]trustedCAJSON, 0, len(state.TrustedCAs))
	for _, ca := range state.TrustedCAs {
		out = append(out, trustedCAToJSON(ca))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Label != out[j].Label {
			return out[i].Label < out[j].Label
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, out)
}

func (s *Server) handleCreateTrustedCA(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label               string `json:"label"`
		PEM                 string `json:"pem"`
		AppliesToOpenBao    bool   `json:"appliesToOpenBao"`
		AppliesToRegistries bool   `json:"appliesToRegistries"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Label == "" || req.PEM == "" {
		writeError(w, http.StatusBadRequest, "label and pem are required")
		return
	}
	ca := types.TrustedCA{
		ID:                  newTrustedCAID(),
		Label:               req.Label,
		PEM:                 req.PEM,
		AppliesToOpenBao:    req.AppliesToOpenBao,
		AppliesToRegistries: req.AppliesToRegistries,
		CreatedAt:           time.Now().UTC(),
	}
	if _, err := ca.ParseCert(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid PEM certificate: "+err.Error())
		return
	}
	if err := s.peer.ApplyTrustedCA(ca); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, trustedCAToJSON(ca))
}

func (s *Server) handleUpdateTrustedCA(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Label               string `json:"label"`
		PEM                 string `json:"pem"`
		AppliesToOpenBao    bool   `json:"appliesToOpenBao"`
		AppliesToRegistries bool   `json:"appliesToRegistries"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	state := s.peer.State()
	existing, ok := state.TrustedCAs[id]
	if !ok {
		writeError(w, http.StatusNotFound, "trusted CA not found")
		return
	}

	updated := types.TrustedCA{
		ID:                  existing.ID,
		Label:               existing.Label,
		PEM:                 existing.PEM,
		AppliesToOpenBao:    req.AppliesToOpenBao,
		AppliesToRegistries: req.AppliesToRegistries,
		CreatedAt:           existing.CreatedAt,
	}
	if req.Label != "" {
		updated.Label = req.Label
	}
	// Only replace the certificate if a new one is provided; blank keeps the existing one.
	if req.PEM != "" {
		updated.PEM = req.PEM
	}
	if _, err := updated.ParseCert(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid PEM certificate: "+err.Error())
		return
	}

	if err := s.peer.ApplyTrustedCA(updated); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, trustedCAToJSON(updated))
}

func (s *Server) handleDeleteTrustedCA(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.peer.RemoveTrustedCA(id); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

func (s *Server) handleAdminCompact(w http.ResponseWriter, _ *http.Request) {
	if err := s.peer.ForceSnapshot(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

// ── System services ───────────────────────────────────────────────────────────

// systemServiceNames lists the containers the orchestrator manages internally.
var systemServiceNames = []string{"ingressd", "meshrouterd"}

type systemServiceInfo struct {
	Name         string `json:"name"`
	Role         string `json:"role"`
	Kind         string `json:"kind"`         // "container" | "process"
	Status       string `json:"status"`       // "running" | "stopped" | "not found" | "unknown"
	Controllable bool   `json:"controllable"` // false for host processes
}

func (s *Server) handleSystemServices(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	out := make([]systemServiceInfo, 0, 3)

	roles := map[string]string{
		"ingressd":    "HTTP/TCP ingress (HAProxy wrapper)",
		"meshrouterd": "WireGuard mesh router",
	}
	for _, name := range systemServiceNames {
		info := systemServiceInfo{
			Name:         name,
			Role:         roles[name],
			Kind:         "container",
			Status:       "unknown",
			Controllable: s.systemServices != nil && s.systemServices.Has(name),
		}
		detail, err := s.agent.InspectContainer(ctx, name)
		if err != nil {
			if nerdctl.IsContainerNotFound(err) {
				info.Status = "not found"
				if s.systemServices != nil && s.systemServices.Has(name) && !s.systemServices.Enabled(name) {
					info.Status = "stopped"
				}
			}
		} else {
			if strings.EqualFold(detail.State.Status, "running") {
				info.Status = "running"
			} else {
				info.Status = "stopped"
			}
		}
		out = append(out, info)
	}

	// proxyd runs as a host process; detect via /proc/*/comm.
	proxydInfo := systemServiceInfo{
		Name:         "proxyd",
		Role:         "TCP proxy + DNS (svc.local / mesh zones)",
		Kind:         "process",
		Controllable: false,
	}
	if isHostProcessRunning("proxyd") {
		proxydInfo.Status = "running"
	} else {
		proxydInfo.Status = "stopped"
	}
	out = append(out, proxydInfo)

	writeJSON(w, out)
}

func (s *Server) handleSystemServiceStart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !isSystemService(name) {
		writeError(w, http.StatusBadRequest, "unknown system service")
		return
	}
	if s.systemServices == nil {
		writeError(w, http.StatusServiceUnavailable, "system service controller unavailable")
		return
	}
	if err := s.systemServices.Start(r.Context(), name); err != nil {
		writeError(w, http.StatusBadGateway, "start "+name+": "+err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleSystemServiceStop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !isSystemService(name) {
		writeError(w, http.StatusBadRequest, "unknown system service")
		return
	}
	if s.systemServices == nil {
		writeError(w, http.StatusServiceUnavailable, "system service controller unavailable")
		return
	}
	if err := s.systemServices.Stop(r.Context(), name); err != nil {
		writeError(w, http.StatusBadGateway, "stop "+name+": "+err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func isSystemService(name string) bool {
	for _, n := range systemServiceNames {
		if n == name {
			return true
		}
	}
	return false
}

func isHostProcessRunning(name string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile("/proc/" + e.Name() + "/comm")
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(data)) == name {
			return true
		}
	}
	return false
}

// ── Version ───────────────────────────────────────────────────────────────────

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"version": s.version})
}

// ── Export / Import ───────────────────────────────────────────────────────────

func (s *Server) handleExport(w http.ResponseWriter, _ *http.Request) {
	bundle := export.FromState(s.peer.State())
	data, err := bundle.Marshal()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "marshal: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="cluster-export.yaml"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type importReport struct {
	Imported map[string]int `json:"imported"`
	Skipped  []string       `json:"skipped,omitempty"`
	Errors   []string       `json:"errors,omitempty"`
	Notes    []string       `json:"notes,omitempty"` // what is left for the user to do
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	overwrite := r.URL.Query().Get("overwrite") == "true"
	data, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	bundle, err := export.Unmarshal(data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.peer.IsLeader() {
		writeError(w, http.StatusServiceUnavailable, "not the leader")
		return
	}
	report := s.applyBundle(r.Context(), bundle, overwrite)
	writeJSON(w, report)
}

func (s *Server) applyBundle(ctx context.Context, b *export.Bundle, overwrite bool) importReport {
	report := importReport{Imported: map[string]int{
		"workloads": 0, "domains": 0, "ingress_rules": 0,
		"services": 0, "headless_services": 0, "secrets": 0, "config_values": 0, "registries": 0, "templates": 0, "ingress_tls_policy": 0,
	}}
	state := s.peer.State()
	if b.IngressTLSPolicy != nil {
		if state.IngressTLSPolicy != nil && !overwrite {
			report.Skipped = append(report.Skipped, "ingress TLS policy already exists")
		} else if err := s.peer.SetIngressTLSPolicy(*b.IngressTLSPolicy); err != nil {
			report.Errors = append(report.Errors, "ingress TLS policy: "+err.Error())
		} else {
			report.Imported["ingress_tls_policy"]++
		}
	}

	// ── 1. Domains ────────────────────────────────────────────────────────────
	importedDomainIDs := make(map[string]string) // domain name → ID on this cluster
	for _, existing := range state.Domains {
		importedDomainIDs[existing.Name] = existing.ID // pre-seed with existing
	}
	for _, de := range b.Domains {
		if existingID, ok := importedDomainIDs[de.Name]; ok && !overwrite {
			report.Skipped = append(report.Skipped, "domain "+de.Name+" already exists")
			importedDomainIDs[de.Name] = existingID
			continue
		}
		id := newDomainID()
		if existingID, ok := importedDomainIDs[de.Name]; ok && overwrite {
			id = existingID // keep stable ID on overwrite
		}
		d := types.Domain{
			ID:                id,
			Name:              de.Name,
			TLSCert:           de.TLSCert,
			TLSKey:            de.TLSKey,
			CSR:               de.CSR,
			Enabled:           de.Enabled,
			CertificateSource: de.CertificateSource,
			PKIMount:          de.PKIMount,
			PKIRole:           de.PKIRole,
			CertTTLSeconds:    de.CertTTLSeconds,
			CreatedAt:         time.Now(),
		}
		if d.CertificateSource == "acme" {
			// Issued by this cluster's leader on its next pass; the terms were
			// accepted when the bundle's source cluster was set up.
			d.ACMEEmail, d.ACMEDirectory = de.ACMEEmail, de.ACMEDirectory
			d.ACMEForceRenew = d.TLSCert == ""
			if err := acmecert.ValidateName(d.Name); err != nil {
				report.Errors = append(report.Errors, "domain "+de.Name+": "+err.Error())
				continue
			}
		}
		if d.CertificateSource == "openbao" {
			if err := domaincert.ValidateConfig(d); err != nil {
				report.Errors = append(report.Errors, "domain "+de.Name+": "+err.Error())
				continue
			}
		}
		if err := s.peer.ApplyDomain(d); err != nil {
			report.Errors = append(report.Errors, "domain "+de.Name+": "+err.Error())
			continue
		}
		importedDomainIDs[de.Name] = id
		report.Imported["domains"]++
	}

	// ── 2. Secrets (ref only — values live in OpenBao) ────────────────────────
	// Imported before Workloads: SubmitContainer/SubmitStack resolves
	// SecretRefs/ConfigRefs synchronously, so the referenced names must
	// already exist in Raft state or placement fails.
	for _, se := range b.Secrets {
		var existing *types.Secret
		for _, candidate := range state.Secrets {
			if candidate.Name == se.Name {
				c := candidate
				existing = &c
				break
			}
		}
		if existing != nil && !overwrite {
			report.Skipped = append(report.Skipped, "secret "+se.Name+" already exists")
			continue
		}
		// A bundle is outside input: check what it asks us to create. Names that
		// already exist keep working.
		var invalid error
		if existing == nil {
			invalid = types.ValidateStoredName(se.Name)
		}
		if invalid == nil {
			invalid = types.ValidateSecretPath(se.BaoPath)
		}
		if invalid != nil {
			report.Errors = append(report.Errors, "secret "+se.Name+": "+invalid.Error())
			continue
		}
		sec := types.Secret{
			ID:        newSecretID(),
			Name:      se.Name,
			BaoPath:   se.BaoPath,
			CreatedAt: time.Now(),
		}
		if existing != nil {
			sec.ID = existing.ID
			sec.CreatedAt = existing.CreatedAt
		}
		if err := s.peer.ApplySecret(sec); err != nil {
			report.Errors = append(report.Errors, "secret "+se.Name+": "+err.Error())
			continue
		}
		report.Imported["secrets"]++
	}

	// ── 3. Config values (real values — plaintext, not sensitive) ─────────────
	existingConfigByName := make(map[string]types.ConfigValue)
	for _, cv := range state.ConfigValues {
		existingConfigByName[cv.Name] = cv
	}
	for _, ce := range b.ConfigValues {
		existing, exists := existingConfigByName[ce.Name]
		if exists && !overwrite {
			report.Skipped = append(report.Skipped, "config value "+ce.Name+" already exists")
			continue
		}
		if !exists {
			if err := types.ValidateStoredName(ce.Name); err != nil {
				report.Errors = append(report.Errors, "config value "+ce.Name+": "+err.Error())
				continue
			}
		}
		cv := types.ConfigValue{
			ID:        newConfigValueID(),
			Name:      ce.Name,
			Value:     ce.Value,
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}
		if exists {
			// Reuse the existing ID so this is an update, not a name collision
			// (the FSM rejects two different IDs sharing the same name).
			cv.ID = existing.ID
			cv.CreatedAt = existing.CreatedAt
		}
		if err := s.peer.ApplyConfigValue(cv); err != nil {
			report.Errors = append(report.Errors, "config value "+ce.Name+": "+err.Error())
			continue
		}
		existingConfigByName[ce.Name] = cv
		report.Imported["config_values"]++
	}

	// ── 4. Workloads ──────────────────────────────────────────────────────────
	for _, we := range b.Workloads {
		name := ""
		if we.Container != nil {
			name = we.Container.Name
		} else if we.Stack != nil {
			name = we.Stack.Name
		}
		var existingIDs []string
		for id, existing := range state.Workloads {
			if existing.Name() == name {
				existingIDs = append(existingIDs, id)
			}
		}
		if len(existingIDs) > 0 && !overwrite {
			report.Skipped = append(report.Skipped, "workload "+name+" already exists")
			continue
		}
		_, wasHeld := s.peer.State().DeletedItems[name]
		if overwrite && len(existingIDs) > 0 {
			next := types.Workload{Kind: types.KindContainer, Container: we.Container}
			if we.Kind == "stack" {
				next = types.Workload{Kind: types.KindStack, Stack: we.Stack}
			}
			if resp, handled, err := s.ctrl.RedeployKeepingData(ctx, next); handled {
				switch {
				case err != nil:
					report.Errors = append(report.Errors, "workload "+name+": "+status.Convert(err).Message())
				case !resp.Accepted:
					report.Errors = append(report.Errors, "workload "+name+": "+resp.Reason)
				default:
					report.Imported["workloads"]++
				}
				continue
			}
		}
		if overwrite && len(existingIDs) > 0 {
			next := types.Workload{Kind: types.KindContainer, Container: we.Container}
			if we.Kind == "stack" {
				next = types.Workload{Kind: types.KindStack, Stack: we.Stack}
			}
			// Asked before the existing one is removed.
			if err := s.ctrl.CheckCapacity(next); err != nil {
				report.Errors = append(report.Errors, "workload "+name+": "+status.Convert(err).Message())
				continue
			}
		}
		if overwrite {
			failed := false
			for _, id := range existingIDs {
				resp, err := s.ctrl.RemoveWorkload(ctx, &gen.RemoveWorkloadRequest{WorkloadId: id})
				if err != nil || resp == nil || !resp.Accepted {
					reason := "unknown removal error"
					if err != nil {
						reason = err.Error()
					} else if resp != nil {
						reason = resp.Reason
					}
					report.Errors = append(report.Errors, "workload "+name+": cannot overwrite existing workload: "+reason)
					failed = true
					break
				}
			}
			if failed {
				continue
			}
			// Removing a workload with no definition moves its secrets to
			// Deleted items. This is a replacement, so they stay with it.
			if _, held := s.peer.State().DeletedItems[name]; held && !wasHeld {
				if _, err := s.ctrl.RestoreDeletedItem(ctx, &gen.RestoreDeletedItemRequest{Name: name}); err != nil {
					report.Errors = append(report.Errors, "workload "+name+": its secrets are in Deleted items: "+err.Error())
					continue
				}
			}
		}
		var resp *gen.SubmitResponse
		var submitErr error
		if we.Kind == "container" && we.Container != nil {
			resp, submitErr = s.ctrl.SubmitContainer(ctx, &gen.SubmitContainerRequest{
				Spec: types.ContainerSpecToProto(*we.Container),
			})
		} else if we.Kind == "stack" && we.Stack != nil {
			resp, submitErr = s.ctrl.SubmitStack(ctx, &gen.SubmitStackRequest{
				Spec: types.ComposeStackSpecToProto(*we.Stack),
			})
		}
		if submitErr != nil {
			report.Errors = append(report.Errors, "workload "+name+": "+submitErr.Error())
			continue
		}
		if resp != nil && !resp.Accepted {
			report.Errors = append(report.Errors, "workload "+name+": "+resp.Reason)
			continue
		}
		report.Imported["workloads"]++
	}

	// ── 5. Services ───────────────────────────────────────────────────────────
	existingSvcNames := make(map[string]bool)
	for _, svc := range state.Services {
		existingSvcNames[svc.Name] = true
	}
	for _, se := range b.Services {
		var existing *types.Service
		for _, candidate := range state.Services {
			if candidate.Name == se.Name {
				c := candidate
				existing = &c
				break
			}
		}
		if existing != nil && !overwrite {
			report.Skipped = append(report.Skipped, "service "+se.Name+" already exists")
			continue
		}
		svc := types.Service{ID: newServiceID(), Name: se.Name, ContainerFQDN: se.ContainerFQDN, ContainerPort: se.ContainerPort, CreatedAt: time.Now()}
		if existing != nil {
			svc.ID = existing.ID
			svc.SystemPort = existing.SystemPort
			svc.CreatedAt = existing.CreatedAt
		}
		err := s.peer.ApplyService(svc)
		if err != nil {
			report.Errors = append(report.Errors, "service "+se.Name+": "+err.Error())
			continue
		}
		report.Imported["services"]++
	}

	// ── 5b. Headless services (after workloads, which they target) ────────────
	s.importHeadless(b.HeadlessServices, overwrite, &report)

	// ── 6. Ingress rules ──────────────────────────────────────────────────────
	existingIngressNames := make(map[string]bool)
	for _, rule := range state.IngressRules {
		if rule.Name != "" {
			existingIngressNames[rule.Name] = true
		}
	}
	for _, ie := range b.IngressRules {
		if ie.Name != "" && (existingIngressNames[ie.Name] || existingSvcNames[ie.Name]) && !overwrite {
			report.Skipped = append(report.Skipped, "web service "+ie.Name+" already exists")
			continue
		}
		domainID, ok := importedDomainIDs[ie.DomainName]
		if !ok {
			report.Errors = append(report.Errors, "ingress for "+ie.DomainName+": domain not found")
			continue
		}
		host := ie.Host
		if host == "" {
			host = ie.DomainName
		}
		rule := types.IngressRule{
			ID:                     newIngressID(),
			Name:                   ie.Name,
			DomainID:               domainID,
			Host:                   host,
			PathPrefix:             ie.PathPrefix,
			StripPrefix:            ie.StripPrefix,
			ContainerFQDN:          ie.ContainerFQDN,
			ContainerPort:          ie.ContainerPort,
			ResponseTimeoutSeconds: ie.ResponseTimeoutSeconds,
			CreatedAt:              time.Now(),
		}
		if overwrite && ie.Name != "" {
			for _, existing := range state.IngressRules {
				if existing.Name == ie.Name {
					rule.ID = existing.ID
					rule.SystemPort = existing.SystemPort
					rule.CreatedAt = existing.CreatedAt
					break
				}
			}
		}
		if err := s.ctrl.CheckIngressChange(rule); err != nil {
			report.Errors = append(report.Errors, "ingress "+ie.DomainName+ie.PathPrefix+": "+status.Convert(err).Message())
			continue
		}
		if err := s.peer.ApplyIngress(rule); err != nil {
			report.Errors = append(report.Errors, "ingress "+ie.DomainName+ie.PathPrefix+": "+err.Error())
			continue
		}
		if ie.Name != "" {
			existingIngressNames[ie.Name] = true
		}
		report.Imported["ingress_rules"]++
	}

	// Apps are deployed afresh, after the domains they are served on. Their
	// image is already a digest, so it is taken as it is.
	for _, ae := range b.Apps {
		app, exists := s.peer.State().Apps[ae.Manifest.Name]
		if exists && !app.Detached && !overwrite {
			report.Skipped = append(report.Skipped, "app "+ae.Manifest.Name+" already exists")
			continue
		}
		manifest := ae.Manifest
		manifest.Image = ae.Image
		if _, err := s.ctrl.CreateRelease(ctx, manifest, ""); err != nil {
			report.Errors = append(report.Errors, "app "+ae.Manifest.Name+": "+status.Convert(err).Message())
			continue
		}
		report.Imported["apps"]++
	}

	// ── 7. Registries ─────────────────────────────────────────────────────────
	for _, re := range b.Registries {
		var existing *types.Registry
		for _, candidate := range state.Registries {
			if candidate.Name == re.Name {
				c := candidate
				existing = &c
				break
			}
		}
		if existing != nil && !overwrite {
			report.Skipped = append(report.Skipped, "registry "+re.Name+" already exists")
			continue
		}
		reg := types.Registry{
			ID:        newRegistryID(),
			Name:      re.Name,
			URL:       re.URL,
			Username:  re.Username,
			CreatedAt: time.Now(),
		}
		if existing != nil {
			reg.ID = existing.ID
			reg.CreatedAt = existing.CreatedAt
			reg.PasswordPath, reg.Password = existing.PasswordPath, existing.Password
		}
		if err := s.setRegistryPassword(ctx, &reg, re.Password); err != nil {
			report.Errors = append(report.Errors, "registry "+re.Name+": "+err.Error())
			continue
		}
		if err := s.peer.ApplyRegistry(reg); err != nil {
			report.Errors = append(report.Errors, "registry "+re.Name+": "+err.Error())
			continue
		}
		report.Imported["registries"]++
		// A password kept in OpenBao is not exported, so a registry with a
		// username and no password would otherwise fail on its first pull.
		if reg.Username != "" && reg.Password == "" && reg.PasswordPath == "" {
			report.Notes = append(report.Notes, "registry "+re.Name+" has no password: run ctl registry update "+re.Name+" --password-stdin")
		}
	}

	// ── 8. Templates ──────────────────────────────────────────────────────────
	for _, te := range b.Templates {
		var existing *types.WorkloadTemplate
		for _, candidate := range state.Templates {
			if candidate.Name == te.Name {
				c := candidate
				existing = &c
				break
			}
		}
		if existing != nil && !overwrite {
			report.Skipped = append(report.Skipped, "template "+te.Name+" already exists")
			continue
		}
		id, createdAt := newTemplateID(), time.Now()
		if existing != nil {
			id, createdAt = existing.ID, existing.CreatedAt
		}
		t := templateFromEntry(te, id, createdAt)
		if err := checkTemplateSecrets(t); err != nil {
			report.Errors = append(report.Errors, "template "+te.Name+": "+err.Error())
			continue
		}
		if err := s.peer.ApplyTemplate(t); err != nil {
			report.Errors = append(report.Errors, "template "+te.Name+": "+err.Error())
			continue
		}
		report.Imported["templates"]++
	}

	report.Notes = append(report.Notes, s.missingSecretValues(b)...)
	return report
}

// templateFromEntry builds a types.WorkloadTemplate from a portable export
// entry, assigning the given ID and CreatedAt (a fresh ID/timestamp for new
// templates, or the existing ones to preserve identity on overwrite).
func templateFromEntry(te export.TemplateEntry, id string, createdAt time.Time) types.WorkloadTemplate {
	t := types.WorkloadTemplate{
		ID:          id,
		Name:        te.Name,
		Description: te.Description,
		CreatedAt:   createdAt,
	}
	if te.Kind == "container" && te.Container != nil {
		t.Kind = types.KindContainer
		t.Container = te.Container
	} else if te.Kind == "stack" && te.Stack != nil {
		t.Kind = types.KindStack
		t.Stack = te.Stack
	}
	return t
}
