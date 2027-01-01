package nerdctl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"github.com/eghansah/orchestrator/pkg/types"
)

const maxComposeYAMLSize = 1 << 20 // 1 MiB

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.+-]*$`)

// validateName rejects names that would cause path traversal (e.g. "../foo")
// or argument injection (e.g. "--flag") when passed to nerdctl.
func validateName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid name %q: must start with [a-zA-Z0-9] and contain only [a-zA-Z0-9_.+-]", name)
	}
	return nil
}

// isSpecDescriptor returns true when the YAML looks like the workload spec
// descriptor format produced by the UI's Definition panel (top-level "kind:"
// and "compose_yaml:" keys) rather than a raw Docker Compose file.
func isSpecDescriptor(yaml string) bool {
	hasKind := strings.Contains(yaml, "\nkind:") || strings.HasPrefix(yaml, "kind:")
	hasWrapper := strings.Contains(yaml, "\ncompose_yaml:") || strings.HasPrefix(yaml, "compose_yaml:")
	return hasKind && hasWrapper
}

const (
	workloadIDLabel  = "orchestrator.workload-id"
	lastCommandLabel = "orchestrator.last-command"
	// specHashLabel records types.SpecHash of the placement that created a
	// container, so placing the same spec again reuses it (see RunContainer).
	specHashLabel    = "orchestrator.spec-hash"
	defaultNamespace = "orchestrator"

	// ComposeProjectLabel is the standard label nerdctl compose sets on every
	// container it creates, holding the --project-name (stack name) it was
	// started with. Exported so callers can tell whether a given container
	// belongs to a compose stack and, if so, which one.
	ComposeProjectLabel = "com.docker.compose.project"
	// composeServiceLabel and composeNumberLabel are the other standard
	// labels nerdctl compose sets: the service name and the 1-based instance
	// ordinal within that service.
	composeServiceLabel = "com.docker.compose.service"
	composeNumberLabel  = "com.docker.compose.container-number"
)

// composeIdentity extracts the standard Compose identity labels. number is 0
// when the label is absent or malformed.
func composeIdentity(labels map[string]string) (project, service string, number int) {
	project, service = labels[ComposeProjectLabel], labels[composeServiceLabel]
	if n, err := strconv.Atoi(labels[composeNumberLabel]); err == nil && n > 0 {
		number = n
	}
	return project, service, number
}

type Client struct {
	binary    string
	namespace string
	address   string // containerd socket path, passed as --address to nerdctl
	dataDir   string // root for compose file storage
	dnsIP     string // injected into containers for svc.local resolution
	dnsPort   uint32 // DNS port; if != 53, adds resolv.conf "options port:N"

	// opMu serializes mesh network migration (exclusive) against container
	// lifecycle operations (shared), so no placement or removal interleaves
	// with tearing down and rebuilding the network it attaches to.
	opMu sync.RWMutex
	// pendingMu guards the persisted pending-compose recovery file.
	pendingMu sync.Mutex

	mu           sync.Mutex
	meshNetwork  string // when set, managed containers attach to this nerdctl network for a mesh IP
	meshDNSIP    string // mesh gateway serves standard DNS port 53 inside the rootless netns
	meshRequired bool   // placements must wait until mesh attachment and DNS are configured
	fetcherImage string // runs secret-fetcher; empty if this node has none
	protector    Protector
	proxies      []Proxy
}

// SetMeshNetwork enables (or, with "", disables) attaching managed containers to
// the named mesh network. Called once the leader has assigned this node a mesh
// subnet and the network has been created. Safe for concurrent use.
func (c *Client) SetMeshNetwork(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.meshNetwork = name
}

// SetMeshDNS selects the local mesh gateway's standard-port resolver. An empty
// address restores the host resolver configured at startup.
func (c *Client) SetMeshDNS(ip string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.meshDNSIP = ip
}

// RequireMeshNetwork prevents early placements from permanently missing mesh
// attachment and DNS while this node waits for its assigned subnet.
func (c *Client) RequireMeshNetwork() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.meshRequired = true
}

// Attachment is how to run an application behind its proxy.
type Attachment struct {
	MAC     string // fixed, so the proxy's neighbour entry survives a restart
	Network string
	IP      string
	DNS     string
}

// Protector gives a replica its workload mTLS proxy.
type Protector interface {
	// Prepare makes the proxy ready and says how to attach the application, or
	// returns nil to run it without one. An error refuses the placement.
	Prepare(ctx context.Context, workloadID string, spec types.ContainerSpec, ports []types.PortAllocation) (*Attachment, error)
	// Release removes the proxy of an application container that is gone.
	Release(ctx context.Context, app string) error
	// CheckStack refuses a compose stack the cluster may not run unprotected.
	CheckStack(name string) error
}

// SetProtector installs workload mTLS. Call before serving placements.
func (c *Client) SetProtector(p Protector) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.protector = p
}

func (c *Client) protect() Protector {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.protector
}

func (c *Client) containerNetwork() (string, string, uint32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.meshRequired && c.meshNetwork == "" {
		return "", "", 0, fmt.Errorf("mesh network is not ready; retry placement")
	}
	if c.meshDNSIP != "" {
		return c.meshNetwork, c.meshDNSIP, 53, nil
	}
	return c.meshNetwork, c.dnsIP, c.dnsPort, nil
}

// meshNet returns the currently configured mesh network name (or "").
func (c *Client) meshNet() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.meshNetwork
}

// redactSecretEnv returns a copy of argv with the value half of any `-e
// KEY=...` entry redacted when KEY was resolved from a secret (per
// secretRefs, spec.SecretRefs's env_var_name -> secret_name map). Only
// affects the returned copy — the original argv (used for the real exec
// call) is untouched, so nerdctl still receives the real plaintext value.
func redactSecretEnv(argv []string, secretRefs map[string]string) []string {
	if len(secretRefs) == 0 {
		return argv
	}
	sensitive := make(map[string]bool, len(secretRefs))
	for envVar := range secretRefs {
		sensitive[envVar] = true
	}
	out := make([]string, len(argv))
	copy(out, argv)
	for i := 0; i+1 < len(out); i++ {
		if out[i] != "-e" {
			continue
		}
		if k, _, ok := strings.Cut(out[i+1], "="); ok && sensitive[k] {
			out[i+1] = k + "=***"
		}
	}
	return out
}

// shellQuoteJoin joins argv into a display string, single-quoting any
// argument that contains a character a shell would otherwise treat specially.
func shellQuoteJoin(argv []string) string {
	var b strings.Builder
	for i, a := range argv {
		if i > 0 {
			b.WriteByte(' ')
		}
		if a == "" || strings.ContainsAny(a, " \t\n\"'\\$`") {
			b.WriteByte('\'')
			b.WriteString(strings.ReplaceAll(a, "'", `'\''`))
			b.WriteByte('\'')
		} else {
			b.WriteString(a)
		}
	}
	return b.String()
}

// containerdLabelMaxSize mirrors containerd's own label validation
// (github.com/containerd/containerd/labels: len(key)+len(value) <= 4096);
// container creation fails outright if a label exceeds it, so the recorded
// command must be truncated to fit rather than risk breaking container starts
// on workloads with enough env/volume/port flags to run past the limit.
const containerdLabelMaxSize = 4096

// truncateForLabel shortens value, if needed, so that len(key)+len(value)
// stays within containerd's per-label size limit, appending a marker so a
// truncated command is visibly incomplete rather than silently cut off.
func truncateForLabel(key, value string) string {
	const marker = "...[truncated]"
	limit := containerdLabelMaxSize - len(key)
	if len(value) <= limit || limit <= len(marker) {
		return value
	}
	return value[:limit-len(marker)] + marker
}

// detectContainerdSocket returns the first containerd socket that exists,
// trying both common rootless layouts under XDG_RUNTIME_DIR and the
// /run/user/<uid> fallback for environments where XDG_RUNTIME_DIR is unset.
func detectContainerdSocket() string {
	dirs := []string{os.Getenv("XDG_RUNTIME_DIR")}
	if dirs[0] == "" {
		dirs[0] = fmt.Sprintf("/run/user/%d", os.Getuid())
	} else {
		dirs = append(dirs, fmt.Sprintf("/run/user/%d", os.Getuid()))
	}
	suffixes := []string{
		filepath.Join("containerd-rootless", "containerd.sock"),
		filepath.Join("containerd", "containerd.sock"),
	}
	for _, d := range dirs {
		for _, s := range suffixes {
			p := filepath.Join(d, s)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return ""
}

// secretsRuntimeRoot returns the tmpfs-backed root for staged secret files,
// under XDG_RUNTIME_DIR (falling back to /run/user/<uid>) — deliberately not
// the persistent dataDir. verifyTmpfs enforces that this is actually tmpfs
// before anything is written there.
func secretsRuntimeRoot() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return filepath.Join(dir, "orchestrator", "secrets")
}

// verifyTmpfs creates dir if needed and confirms it is backed by tmpfs.
// $XDG_RUNTIME_DIR is conventionally tmpfs (systemd guarantees this on
// systems that set it), but that's a convention, not a contract — a
// misconfigured or non-systemd host could point it at regular disk. Secret
// plaintext must never be written to persistent storage, so this checks
// rather than assumes.
func verifyTmpfs(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create secret staging dir %s: %w", dir, err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", dir, err)
	}
	if int64(st.Type) != int64(unix.TMPFS_MAGIC) {
		return fmt.Errorf("secret staging directory %s is not tmpfs; refusing to write secret plaintext to persistent disk", dir)
	}
	return nil
}

// stageSecretFiles writes each file's plaintext to root/<subdir(file)>/<name>,
// after verifying root is tmpfs-backed. subdir scopes each file under its
// owning container (single containers) or compose service (stacks) so
// multiple secrets/services don't collide. mode defaults to 0400.
//
// root is wiped before staging so redeploys start from a clean slate: staged
// files are written read-only (0400 by default), so without this, rewriting
// a file staged by a previous deploy would fail to open for write with
// EACCES even for the owning user, since owner write permission isn't root-
// exempt. This also drops any secret files a previous deploy staged that the
// new spec no longer references.
func stageSecretFiles(root string, files []types.ResolvedSecretFile, subdir func(types.ResolvedSecretFile) string) error {
	if len(files) == 0 {
		return nil
	}
	// Names created before they were validated must still not leave root.
	for _, f := range files {
		if f.Name == "." || f.Name != filepath.Base(f.Name) || !filepath.IsLocal(f.Name) {
			return fmt.Errorf("secret file name %q is not a plain file name", f.Name)
		}
		if sub := subdir(f); sub != "" && !filepath.IsLocal(sub) {
			return fmt.Errorf("secret file %q: invalid service name %q", f.Name, sub)
		}
	}
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("clear secret staging dir %s: %w", root, err)
	}
	if err := verifyTmpfs(root); err != nil {
		return err
	}
	for _, f := range files {
		dir := filepath.Join(root, subdir(f))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create secret dir %s: %w", dir, err)
		}
		mode := os.FileMode(f.Mode)
		if mode == 0 {
			mode = 0o400
		}
		if err := os.WriteFile(filepath.Join(dir, f.Name), []byte(f.Plaintext), mode); err != nil {
			return fmt.Errorf("write secret file %s: %w", f.Name, err)
		}
	}
	return nil
}

// NewClient creates a nerdctl client. address is the containerd socket path;
// pass an empty string to auto-detect from XDG_RUNTIME_DIR.
func NewClient(binary, namespace, address, dataDir, dnsIP string, dnsPort uint32) (*Client, error) {
	if binary == "" {
		binary = "nerdctl"
	}
	if namespace == "" {
		namespace = defaultNamespace
	}
	if address == "" {
		address = detectContainerdSocket()
	}
	address = stableAddress(address)
	return &Client{binary: binary, namespace: namespace, address: address, dataDir: dataDir, dnsIP: dnsIP, dnsPort: dnsPort}, nil
}

// Address returns the containerd socket path being used (empty = nerdctl default).
func (c *Client) Address() string { return c.address }

// DataDir returns the root directory used for compose file storage.
func (c *Client) DataDir() string { return c.dataDir }

// statsLine matches the per-line JSON from `nerdctl stats --no-stream --format '{{json .}}'`.
type statsLine struct {
	ID       string `json:"ID"`
	Name     string `json:"Name"`
	CPUPerc  string `json:"CPUPerc"`  // e.g. "0.50%"
	MemUsage string `json:"MemUsage"` // e.g. "10.5MiB / 7.7GiB"
}

// parseHumanBytes converts nerdctl human-readable byte strings to uint64.
// Supports B, KiB, MiB, GiB, TiB, kB, MB, GB, TB (case-insensitive).
func parseHumanBytes(s string) uint64 {
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		factor uint64
	}{
		{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1_000_000_000_000}, {"GB", 1_000_000_000}, {"MB", 1_000_000}, {"kB", 1_000},
		{"B", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			num := strings.TrimSuffix(s, u.suffix)
			if f, err := strconv.ParseFloat(strings.TrimSpace(num), 64); err == nil {
				return uint64(f * float64(u.factor))
			}
		}
	}
	return 0
}

// Stats returns per-container resource usage for all running containers in the namespace.
// Best-effort: returns an empty slice rather than an error when nerdctl stats fails or
// there are no running containers.
func (c *Client) Stats(ctx context.Context) ([]types.ContainerStats, error) {
	out, err := c.run(ctx, "stats", "--no-stream", "--format", "{{json .}}")
	if err != nil {
		return nil, nil // no containers running or nerdctl stats not supported
	}
	var result []types.ContainerStats
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var sl statsLine
		if err := json.Unmarshal([]byte(line), &sl); err != nil {
			continue
		}
		cpuStr := strings.TrimSuffix(strings.TrimSpace(sl.CPUPerc), "%")
		cpu, _ := strconv.ParseFloat(cpuStr, 64)

		var memUsed, memLimit uint64
		if parts := strings.SplitN(sl.MemUsage, "/", 2); len(parts) == 2 {
			memUsed = parseHumanBytes(parts[0])
			memLimit = parseHumanBytes(parts[1])
		}
		result = append(result, types.ContainerStats{
			ContainerID:   sl.ID,
			Name:          sl.Name,
			CPUPercent:    cpu,
			MemUsedBytes:  memUsed,
			MemLimitBytes: memLimit,
		})
	}
	return result, scanner.Err()
}

// CollectNodeMetrics reads node-level memory from /proc/meminfo and disk usage
// from syscall.Statfs on the given directory. Best-effort; returns zero values on error.
func CollectNodeMetrics(dataDir string) types.NodeMetrics {
	var m types.NodeMetrics

	// Memory from /proc/meminfo
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		var total, available uint64
		scanner := bufio.NewScanner(bytes.NewReader(raw))
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 2 {
				continue
			}
			val, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[0] {
			case "MemTotal:":
				total = val * 1024
			case "MemAvailable:":
				available = val * 1024
			}
		}
		if total > 0 {
			m.MemTotalBytes = total
			m.MemUsedBytes = total - available
		}
	}

	// Disk from syscall.Statfs on data directory
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dataDir, &stat); err == nil {
		m.DiskTotalBytes = stat.Blocks * uint64(stat.Bsize)
		m.DiskUsedBytes = (stat.Blocks - stat.Bfree) * uint64(stat.Bsize)
	}

	return m
}

// Probe verifies that nerdctl can reach the containerd daemon.
func (c *Client) Probe(ctx context.Context) error {
	out, err := c.run(ctx, "info")
	if err != nil {
		return fmt.Errorf("nerdctl not available: %w", err)
	}
	if !bytes.Contains(out, []byte("Server")) {
		return fmt.Errorf("unexpected nerdctl info output: %s", out)
	}
	return nil
}

// run executes nerdctl with --namespace (and --address when set) as global flags.
// CONTAINERD_ADDRESS is also injected as an env var so that nerdctl's rootless
// pre-flight check uses the right socket instead of the hardcoded containerd-rootless path.
// stderr is merged into the error message verbatim.
func (c *Client) run(ctx context.Context, args ...string) ([]byte, error) {
	return c.exec(ctx, false, "", args...)
}

// runInsecure is like run but, when insecure is true, passes --insecure-registry
// ahead of the subcommand so nerdctl will pull from plain-HTTP or self-signed
// registries. That flag is global to nerdctl and must precede the subcommand.
func (c *Client) runInsecure(ctx context.Context, insecure bool, args ...string) ([]byte, error) {
	return c.exec(ctx, insecure, "", args...)
}

// exec is the shared nerdctl invocation path. insecure passes --insecure-registry.
// hostsDir, when non-empty, passes --hosts-dir so nerdctl verifies registry TLS
// certs against the CA files materialized there (see materializeRegistryCA),
// instead of skipping verification entirely. nerdctl replaces its own default
// hosts-dir search path once --hosts-dir is passed at all, so the defaults are
// re-supplied alongside ours to avoid regressing any operator-managed trust
// configured outside the orchestrator.
func (c *Client) exec(ctx context.Context, insecure bool, hostsDir string, args ...string) ([]byte, error) {
	global := []string{"--namespace", c.namespace}
	if c.address != "" {
		global = append(global, "--address", c.address)
	}
	if insecure {
		global = append(global, "--insecure-registry")
	}
	if hostsDir != "" {
		global = append(global, "--hosts-dir", hostsDir+","+defaultHostsDirs())
	}
	full := append(global, args...)
	cmd := exec.CommandContext(ctx, c.binary, full...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if c.address != "" {
		cmd.Env = append(os.Environ(), "CONTAINERD_ADDRESS="+c.address)
	}
	defer withRegistryAuth(ctx, cmd, args)()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// defaultHostsDirs mirrors nerdctl's own default --hosts-dir search path
// (~/.config/containerd/certs.d, ~/.config/docker/certs.d), so callers that
// explicitly pass --hosts-dir don't lose nerdctl's usual fallback locations.
func defaultHostsDirs() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "containerd", "certs.d") + "," +
		filepath.Join(home, ".config", "docker", "certs.d")
}

// runStdout is like run but captures stdout and stderr separately so that
// nerdctl log lines written to stderr do not corrupt parseable stdout output.
func (c *Client) runStdout(ctx context.Context, args ...string) ([]byte, error) {
	global := []string{"--namespace", c.namespace}
	if c.address != "" {
		global = append(global, "--address", c.address)
	}
	full := append(global, args...)
	cmd := exec.CommandContext(ctx, c.binary, full...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if c.address != "" {
		cmd.Env = append(os.Environ(), "CONTAINERD_ADDRESS="+c.address)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (c *Client) Pull(ctx context.Context, image string, insecure bool) error {
	_, err := c.runInsecure(ctx, insecure || isLocalhostImage(image), "pull", image)
	return err
}

// isLocalhostImage reports whether the image reference points at a loopback
// registry (127.0.0.1:* or localhost:*). Such registries require --insecure-registry
// because they are served over plain HTTP without TLS.
func isLocalhostImage(image string) bool {
	return isIPOrLocalhost(registryHost(image))
}

// registryHost extracts the "host[:port]" prefix of an image reference, or ""
// when the image has no explicit registry (e.g. "nginx:latest", pulled from
// the default registry, which needs no custom CA trust).
func registryHost(image string) string {
	// Strip tag or digest.
	ref := image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i >= 0 {
		// only strip the port/tag part if there's a '/' before it (i.e. it's a host:port, not name:tag)
		if strings.ContainsRune(ref[:i], '/') || strings.ContainsRune(ref[:i], ':') || isIPOrLocalhost(ref[:i]) {
			ref = ref[:i]
		}
	}
	// ref is now "host[:port]/repo..." or just "repo..." (no explicit registry).
	if i := strings.Index(ref, "/"); i >= 0 {
		host := ref[:i]
		// A bare repo path segment (no '.', ':', or "localhost") isn't a registry
		// host — e.g. "library/nginx" — so only treat it as one if it looks like
		// a hostname.
		if strings.ContainsAny(host, ".:") || host == "localhost" {
			return host
		}
		return ""
	}
	return ""
}

func isIPOrLocalhost(host string) bool {
	return host == "localhost" ||
		strings.HasPrefix(host, "127.") ||
		host == "::1"
}

// composeImageHosts parses a compose YAML's services for their image
// references and returns the distinct, non-empty registry hosts referenced.
func composeImageHosts(composeYAML string) []string {
	var doc struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var hosts []string
	for _, svc := range doc.Services {
		host := registryHost(svc.Image)
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		hosts = append(hosts, host)
	}
	return hosts
}

// materializeRegistryCA writes pemBundle as the docker-style CA trust file
// (<host>/ca.crt) nerdctl's --hosts-dir mechanism expects, for each host, so
// registries signed by an internal CA can be verified without touching any
// host-level containerd/docker config. Returns the hosts-dir root to pass to
// --hosts-dir, or "" if there's nothing to materialize.
//
// The file must be named "*.crt", not "*.cert" — containerd's docker-style
// hosts-dir loader treats "*.cert" as a client certificate (paired with a
// matching "*.key" for mTLS) and only "*.crt" as a CA certificate; confirmed
// against the installed nerdctl (v2.3.1), which contradicts its own --help text.
func (c *Client) materializeRegistryCA(hosts []string, pemBundle string) (string, error) {
	if pemBundle == "" || len(hosts) == 0 {
		return "", nil
	}
	root := filepath.Join(c.dataDir, "registry-certs")
	for _, host := range hosts {
		if host == "" {
			continue
		}
		hostDir := filepath.Join(root, host)
		if err := os.MkdirAll(hostDir, 0o700); err != nil {
			return "", fmt.Errorf("create registry cert dir for %s: %w", host, err)
		}
		if err := os.WriteFile(filepath.Join(hostDir, "ca.crt"), []byte(pemBundle), 0o600); err != nil {
			return "", fmt.Errorf("write registry CA for %s: %w", host, err)
		}
	}
	return root, nil
}

// RunContainer starts a detached container from the given spec, tagged with workloadID.
// portAllocations maps container ports to auto-assigned host ports, always bound on
// 127.0.0.1 so containers are only reachable via the ingress proxy.
//
// Placement is idempotent per specHash (types.SpecHash, computed by the
// leader): an existing container of the same workload created with the same
// hash is kept — left alone when running, started in place when stopped —
// and anything else under the name is replaced. An empty specHash (an older
// leader) always replaces.
func (c *Client) RunContainer(ctx context.Context, workloadID, specHash string, spec types.ContainerSpec, portAllocations []types.PortAllocation, registryCABundle string, resolvedSecretFiles []types.ResolvedSecretFile) error {
	return c.RunContainerWithSecrets(ctx, workloadID, specHash, spec, portAllocations, registryCABundle, resolvedSecretFiles, nil)
}

// RunContainerWithSecrets is RunContainer for a placement that may carry a
// one-time login. A spec declaring secrets is refused without one.
func (c *Client) RunContainerWithSecrets(ctx context.Context, workloadID, specHash string, spec types.ContainerSpec, portAllocations []types.PortAllocation, registryCABundle string, resolvedSecretFiles []types.ResolvedSecretFile, fetch *types.SecretFetch) error {
	c.opMu.RLock()
	defer c.opMu.RUnlock()
	if err := validateName(spec.Name); err != nil {
		return err
	}
	meshNet, dnsIP, dnsPort, err := c.containerNetwork()
	if err != nil {
		return err
	}

	// The proxy comes first, so the application never starts without it.
	var attach *Attachment
	if p := c.protect(); p != nil {
		if attach, err = p.Prepare(ctx, workloadID, spec, portAllocations); err != nil {
			return fmt.Errorf("workload mTLS: %w", err)
		}
	}
	var attachedIP string
	if attach != nil {
		attachedIP = attach.IP
	}

	if reused, err := c.reuseContainer(ctx, workloadID, specHash, attachedIP, spec, resolvedSecretFiles, fetch); reused || err != nil {
		return err
	}

	if err := c.checkVolumes(namedVolumes(spec)); err != nil {
		return err
	}

	// Replace any existing container so that port-binding changes (e.g. a loopback
	// port auto-allocated after initial deployment) take effect. Errors here are
	// expected when no prior container exists and are intentionally ignored.
	// An image pinned by digest is pulled before the old container is touched,
	// so that one that cannot be fetched leaves it running.
	if strings.Contains(spec.Image, "@sha256:") {
		if _, err := c.InspectContainer(ctx, spec.Name); err == nil {
			if err := c.pullImage(ctx, spec, registryCABundle); err != nil {
				return err
			}
		}
	}
	_, _ = c.run(ctx, "stop", "--", spec.Name)
	_, _ = c.run(ctx, "rm", "--", spec.Name)

	var secretMounts []string
	if len(resolvedSecretFiles) > 0 {
		root := filepath.Join(secretsRuntimeRoot(), spec.Name)
		if err := stageSecretFiles(root, resolvedSecretFiles, func(types.ResolvedSecretFile) string { return "" }); err != nil {
			return fmt.Errorf("stage secret files: %w", err)
		}
		for _, f := range resolvedSecretFiles {
			secretMounts = append(secretMounts, fmt.Sprintf("%s:%s:ro", filepath.Join(root, f.Name), f.Target))
		}
	}

	if len(spec.Secrets) > 0 {
		dir, err := c.fetchSecrets(ctx, workloadID, spec, fetch)
		if err != nil {
			return err
		}
		secretMounts = append(secretMounts, secretVolumes(dir, spec.Secrets)...)
	}

	args := buildRunArgs(workloadID, spec, portAllocations, dnsIP, dnsPort, meshNet, secretMounts)
	if attach != nil {
		args = attachedRunArgs(workloadID, spec, *attach, secretMounts)
	}
	// imageIdx is where the image is; flags go before it.
	imageIdx := len(args) - 1 - len(spec.Command)
	if types.EnvSecrets(spec.Secrets) {
		image, err := c.imageCommand(ctx, spec.Image)
		if err != nil {
			return err
		}
		helper := filepath.Join(fetchedRoot(spec.Name), helperSubdir, helperName)
		if args, err = wrapForEnvSecrets(args, imageIdx, helper, image, spec); err != nil {
			return err
		}
		imageIdx += envWrapFlags
	}
	insecure, hostsDir, global := c.registryAccess(spec, registryCABundle)
	full := append([]string{c.binary}, append(global, args...)...)
	redactedArgv := redactSecretEnv(full, spec.SecretRefs)
	slog.Info("nerdctl: running container", "cmd", redactedArgv)

	// Record the (redacted) command as a container label so it survives an
	// orchestrator restart: nerdctl inspect reads it straight back from
	// containerd's own persisted container metadata, with no separate state
	// file to keep in sync. The label's own --label flag is necessarily left
	// out of the recorded string, since it can't describe a value that
	// depends on itself; everything else about the invocation is exact.
	cmdLabel := truncateForLabel(lastCommandLabel, shellQuoteJoin(redactedArgv))
	labelArgs := []string{"--label", fmt.Sprintf("%s=%s", lastCommandLabel, cmdLabel)}
	if specHash != "" {
		labelArgs = append(labelArgs, "--label", specHashLabel+"="+specHash)
	}
	if len(spec.Secrets) > 0 {
		labelArgs = append(labelArgs, "--label", secretsLabel+"="+secretNames(spec.Secrets),
			"--label", secretsDirLabel+"="+filepath.Join(fetchedRoot(spec.Name), "out"))
	}
	args = append(args[:imageIdx:imageIdx], append(labelArgs, args[imageIdx:]...)...)

	_, err = c.execAwaitingPort(ctx, insecure, hostsDir, args...)
	if err != nil {
		slog.Error("nerdctl: run container failed", "name", spec.Name, "err", err)
		return err
	}
	c.pinContainers(ctx, []string{spec.Name})
	return nil
}

// registryAccess returns what nerdctl needs to reach spec's registry, including
// the global flags that carry it.
func (c *Client) registryAccess(spec types.ContainerSpec, registryCABundle string) (insecure bool, hostsDir string, global []string) {
	insecure = spec.InsecureRegistry || isLocalhostImage(spec.Image)
	if host := registryHost(spec.Image); host != "" {
		dir, err := c.materializeRegistryCA([]string{host}, registryCABundle)
		if err != nil {
			slog.Error("nerdctl: materialize registry CA failed", "host", host, "err", err)
		} else {
			hostsDir = dir
		}
	}
	global = []string{"--namespace", c.namespace}
	if c.address != "" {
		global = append(global, "--address", c.address)
	}
	if insecure {
		global = append(global, "--insecure-registry")
	}
	if hostsDir != "" {
		global = append(global, "--hosts-dir", hostsDir+","+defaultHostsDirs())
	}
	return insecure, hostsDir, global
}

func (c *Client) pullImage(ctx context.Context, spec types.ContainerSpec, registryCABundle string) error {
	insecure, hostsDir, _ := c.registryAccess(spec, registryCABundle)
	_, err := c.execAwaitingPort(ctx, insecure, hostsDir, "pull", "--quiet", spec.Image)
	return err
}

// buildRunArgs assembles the `nerdctl run` argument list for a managed container.
// It is pure (no exec) so the command line can be unit-tested. When meshNetwork
// is non-empty the container is attached to it in addition to (not instead of)
// the default bridge network: a bare `--network meshNetwork` would make the
// mesh network the container's only network, so its default route — and thus
// all non-mesh egress, e.g. reaching a plain host on the LAN — would depend on
// the mesh network's own NAT path rather than the bridge's. Keeping bridge as
// well means normal egress and the existing loopback port publishing used by
// the proxy are unaffected; the mesh network only adds a second address for
// cross-node reachability. See docs/mesh-network.md. secretMounts are staged
// host:target:ro bind mounts for secret-typed volumes; like all other flags
// they must be appended before spec.Image, since `nerdctl run [OPTIONS] IMAGE
// [COMMAND]` treats anything after IMAGE as the container's own command line
// rather than a run option.
func buildRunArgs(workloadID string, spec types.ContainerSpec, portAllocations []types.PortAllocation, dnsIP string, dnsPort uint32, meshNetwork string, secretMounts []string) []string {
	args := []string{"run", "-d", "--name", spec.Name}
	if meshNetwork != "" {
		args = append(args, "--network", "bridge", "--network", meshNetwork)
	}
	if spec.CPUMillis != 0 {
		args = append(args, "--cpus", types.FormatCPUs(uint64(spec.CPUMillis)))
	}
	if spec.MemoryBytes != 0 {
		args = append(args, "--memory", strconv.FormatUint(spec.MemoryBytes, 10))
	}
	for _, env := range spec.Env {
		args = append(args, "-e", env)
	}
	// Use portAllocations as the authoritative source for -p flags. This covers
	// both ports declared in spec.Ports (assigned by the FSM on workload submit)
	// and ports auto-allocated later by ensurePortAllocated when a Service or
	// IngressRule references a port not originally declared in the workload spec.
	for _, pa := range portAllocations {
		if pa.AllocatedPort == 0 {
			continue
		}
		proto := pa.Protocol
		if proto == "" {
			proto = "tcp"
		}
		args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d/%s", pa.AllocatedPort, pa.ContainerPort, proto))
	}
	for _, v := range spec.Volumes {
		if v.EffectiveType() == types.VolumeTypeSecret || v.EffectiveType() == types.VolumeTypeConfig {
			continue // materialized separately as a staged tmpfs bind mount; see RunContainer
		}
		mount := fmt.Sprintf("%s:%s", v.Source, v.Target)
		if v.ReadOnly {
			mount += ":ro"
		}
		args = append(args, "-v", mount)
	}
	for _, m := range secretMounts {
		args = append(args, "-v", m)
	}
	// A container inherits its image's labels, and an image built by Docker
	// Compose names a project and service. Blank them, or this container is taken
	// for part of a stack and its workload reported missing.
	args = append(args, "--label", ComposeProjectLabel+"=", "--label", composeServiceLabel+"=")
	for k, v := range spec.Labels {
		args = append(args, "--label", fmt.Sprintf("%s=%s", k, v))
	}
	args = append(args, "--label", fmt.Sprintf("%s=%s", workloadIDLabel, workloadID))
	if dnsIP != "" {
		args = append(args, "--dns", dnsIP, "--dns-search", "svc.local", "--dns-search", "mesh")
		if dnsPort != 0 && dnsPort != 53 {
			args = append(args, "--dns-opt", fmt.Sprintf("port:%d", dnsPort))
		}
	}
	args = append(args, spec.Image)
	args = append(args, spec.Command...)
	return args
}

// attachedRunArgs is buildRunArgs for an application behind a proxy: one
// private network, the proxy as resolver, and no published ports.
func attachedRunArgs(workloadID string, spec types.ContainerSpec, a Attachment, secretMounts []string) []string {
	args := buildRunArgs(workloadID, spec, nil, a.DNS, 53, "", secretMounts)
	at := len(args) - 1 - len(spec.Command) // the image
	flags := []string{"--network", a.Network, "--ip", a.IP, "--label", MTLSLabel + "=" + a.IP}
	if a.MAC != "" {
		flags = append(flags, "--mac-address", a.MAC)
	}
	return slices.Concat(args[:at], flags, args[at:])
}

func (c *Client) ContainerLogs(ctx context.Context, name string, tail int) (string, error) {
	if err := validateName(name); err != nil {
		return "", err
	}
	out, err := c.run(ctx, "logs", "--tail", strconv.Itoa(tail), "--", name)
	return string(out), err
}

func (c *Client) StopContainer(ctx context.Context, name string) error {
	if err := validateName(name); err != nil {
		return err
	}
	_, err := c.run(ctx, "stop", "--", name)
	return err
}

// reuseContainer reports whether name already holds workloadID's container
// created with specHash, starting it if it is stopped. Staged secret files
// are rewritten (and declared secrets fetched again) before a start, since
// tmpfs may have been cleared by a reboot, but never under a running container
// whose bind mounts use them.
// Any inspect failure (including "not found") means not reusable.
func (c *Client) reuseContainer(ctx context.Context, workloadID, specHash, attachedIP string, spec types.ContainerSpec, resolvedSecretFiles []types.ResolvedSecretFile, fetch *types.SecretFetch) (bool, error) {
	name := spec.Name
	if specHash == "" {
		return false, nil
	}
	existing, err := c.InspectContainer(ctx, name)
	if err != nil {
		return false, nil
	}
	labels := existing.Config.Labels
	if labels[workloadIDLabel] != workloadID || labels[specHashLabel] != specHash || labels[MTLSLabel] != attachedIP {
		return false, nil
	}
	// Created with its image's Compose labels, so never reported: replace it.
	if labels[ComposeProjectLabel] != "" && spec.Labels[ComposeProjectLabel] == "" {
		return false, nil
	}
	if existing.State.Running {
		return true, nil
	}
	root := filepath.Join(secretsRuntimeRoot(), name)
	if err := stageSecretFiles(root, resolvedSecretFiles, func(types.ResolvedSecretFile) string { return "" }); err != nil {
		return true, fmt.Errorf("stage secret files: %w", err)
	}
	if len(spec.Secrets) > 0 {
		if _, err := c.fetchSecrets(ctx, workloadID, spec, fetch); err != nil {
			return true, err
		}
	}
	slog.Info("nerdctl: starting existing container with unchanged spec", "name", name)
	_, err = c.run(ctx, "start", "--", name)
	if err != nil && staleContainer.MatchString(err.Error()) {
		// Not reusable after all: once it is gone the caller creates another.
		return false, c.removeStale(ctx, name, err)
	}
	return true, err
}

func (c *Client) StartContainer(ctx context.Context, name string) error {
	if err := validateName(name); err != nil {
		return err
	}
	if err := c.checkFetchedSecrets(ctx, name); err != nil {
		return err
	}
	_, err := c.run(ctx, "start", "--", name)
	return err
}

func (c *Client) RemoveContainer(ctx context.Context, name string) error {
	c.opMu.RLock()
	defer c.opMu.RUnlock()
	return c.removeContainerAndVolumes(ctx, name)
}

func (c *Client) removeContainer(ctx context.Context, name string) error {
	if err := validateName(name); err != nil {
		return err
	}
	// Stop first so rootlesskit tears down port-forwarding before the container
	// is deleted. rm -f would SIGKILL the container process and return before
	// the network namespace is fully released, leaving the host port held.
	_, _ = c.run(ctx, "stop", "--", name)
	_, err := c.run(ctx, "rm", "--", name)
	if p := c.protect(); p != nil && err == nil {
		if relErr := p.Release(ctx, name); relErr != nil {
			slog.Warn("nerdctl: failed to remove workload proxy", "container", name, "err", relErr)
		}
	}
	if rmErr := os.RemoveAll(filepath.Join(secretsRuntimeRoot(), name)); rmErr != nil {
		slog.Warn("nerdctl: failed to remove secret staging dir", "container", name, "err", rmErr)
	}
	if rmErr := os.RemoveAll(fetchedRoot(name)); rmErr != nil {
		slog.Warn("nerdctl: failed to remove fetched secrets", "container", name, "err", rmErr)
	}
	return err
}

// RemoveContainerByWorkloadID removes managed containers belonging to a
// workload. This is used after an agent restart, when the agent's in-memory
// workload map is empty but containerd still has the workload label.
func (c *Client) RemoveContainerByWorkloadID(ctx context.Context, workloadID, fallbackName string, opts ...RemoveOption) error {
	c.opMu.RLock()
	defer c.opMu.RUnlock()
	containers, err := c.ListContainers(ctx)
	if err != nil {
		return err
	}
	found := false
	for _, container := range containers {
		if container.WorkloadID != workloadID && !(fallbackName != "" && container.Name == fallbackName) {
			continue
		}
		if container.ComposeProject != "" {
			continue // a stack service carrying its stack's ID; removed by ComposeDown only
		}
		found = true
		if err := c.removeContainerAndVolumes(ctx, container.Name, opts...); err != nil {
			return err
		}
	}
	if !found {
		return nil // idempotent: it is already gone
	}
	return nil
}

// RunEphemeral runs image with args attached to networks (one --network flag
// per entry) as a foreground, self-removing (--rm) container, waits up to
// timeout, and returns its stdout. Used by the network troubleshooter to run
// short-lived connectivity-test containers without leaving anything behind.
// A probe attached to the mesh network gets the same resolver and search
// domains as managed workloads; probes on other networks are unchanged. On
// timeout or failure the named probe container is force-removed.
func (c *Client) RunEphemeral(ctx context.Context, image string, networks []string, args []string, timeout time.Duration) (string, error) {
	for _, n := range networks {
		if err := validateName(n); err != nil {
			return "", err
		}
	}
	var dns *ephemeralDNS
	if meshNet := c.meshNet(); meshNet != "" && slices.Contains(networks, meshNet) {
		if _, ip, port, err := c.containerNetwork(); err == nil && ip != "" {
			dns = &ephemeralDNS{ip: ip, port: port}
		}
	}
	name := fmt.Sprintf("nettest-%d", time.Now().UnixNano())
	runArgs := buildRunEphemeralArgs(name, image, networks, dns, args)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := c.runStdout(runCtx, runArgs...)
	if err != nil {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer rmCancel()
		_, _ = c.run(rmCtx, "rm", "-f", name) // already gone after a normal --rm exit
		return "", err
	}
	return string(out), nil
}

// ephemeralDNS is the resolver injected into a probe attached to mesh0.
type ephemeralDNS struct {
	ip   string
	port uint32
}

// buildRunEphemeralArgs assembles the `nerdctl run --rm` argument list for
// RunEphemeral. Pure (no exec) so it can be unit-tested.
func buildRunEphemeralArgs(name, image string, networks []string, dns *ephemeralDNS, args []string) []string {
	runArgs := []string{"run", "--rm"}
	if name != "" {
		runArgs = append(runArgs, "--name", name)
	}
	for _, n := range networks {
		runArgs = append(runArgs, "--network", n)
	}
	if dns != nil {
		runArgs = append(runArgs, "--dns", dns.ip, "--dns-search", "svc.local", "--dns-search", "mesh")
		if dns.port != 0 && dns.port != 53 {
			runArgs = append(runArgs, "--dns-opt", fmt.Sprintf("port:%d", dns.port))
		}
	}
	runArgs = append(runArgs, image)
	return append(runArgs, args...)
}

// maxCronOutputTailBytes bounds how much combined stdout+stderr a cron
// firing's output tail keeps — enough to see what went wrong without
// growing Raft state (the tail is stored in a CronFiring record) unbounded.
const maxCronOutputTailBytes = 4096

// RunCronJob runs `nerdctl run --rm` for one cron firing and captures the
// exit code plus a bounded combined stdout+stderr tail. Nothing else in
// this codebase captures exit codes today — run/runStdout/exec only ever
// return a wrapped error — so this manages its own exec.Cmd rather than
// going through those helpers, to get the exit code and output back as
// separate, structured values instead of parsing them out of an error
// string. Registry CA/insecure handling mirrors RunContainer rather than
// doing a separate explicit Pull step first: `nerdctl run` auto-pulls, the
// same way RunContainer already relies on.
func (c *Client) RunCronJob(ctx context.Context, firingID, image string, command, env, networks []string, insecureRegistry bool, registryCABundle string, timeout time.Duration) (exitCode int32, outputTail string, durationMS int64, timedOut bool, err error) {
	if verr := validateName(firingID); verr != nil {
		return -1, "", 0, false, verr
	}
	for _, n := range networks {
		if verr := validateName(n); verr != nil {
			return -1, "", 0, false, verr
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	insecure := insecureRegistry || isLocalhostImage(image)
	hostsDir := ""
	if host := registryHost(image); host != "" {
		if dir, cerr := c.materializeRegistryCA([]string{host}, registryCABundle); cerr == nil {
			hostsDir = dir
		} else {
			slog.Error("nerdctl: materialize registry CA failed", "host", host, "err", cerr)
		}
	}

	runArgs := buildCronRunArgs(firingID, image, command, env, networks)
	global := []string{"--namespace", c.namespace}
	if c.address != "" {
		global = append(global, "--address", c.address)
	}
	if insecure {
		global = append(global, "--insecure-registry")
	}
	if hostsDir != "" {
		global = append(global, "--hosts-dir", hostsDir+","+defaultHostsDirs())
	}
	full := append(global, runArgs...)

	cmd := exec.CommandContext(runCtx, c.binary, full...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// On timeout kill nerdctl's whole process group, and stop waiting for
	// its output pipes shortly after, in case a descendant still holds them.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if c.address != "" {
		cmd.Env = append(os.Environ(), "CONTAINERD_ADDRESS="+c.address)
	}
	defer withRegistryAuth(runCtx, cmd, runArgs)()
	// Keep only the tail while the job runs: a noisy job must not be able
	// to grow orchestrator memory beyond the bound.
	out := newTailBuffer(maxCronOutputTailBytes)
	cmd.Stdout = out
	cmd.Stderr = out

	start := time.Now()
	runErr := cmd.Run()
	durationMS = time.Since(start).Milliseconds()
	outputTail = out.String()

	if runCtx.Err() == context.DeadlineExceeded {
		// Killing the nerdctl client does not necessarily stop the
		// container it started, so remove it explicitly.
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer rmCancel()
		if _, rmErr := c.run(rmCtx, "rm", "-f", "cron-"+firingID); rmErr != nil {
			slog.Warn("nerdctl: remove timed-out cron container failed", "firing", firingID, "err", rmErr)
		}
		return -1, outputTail, durationMS, true, nil
	}
	if runErr == nil {
		return 0, outputTail, durationMS, false, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return int32(exitErr.ExitCode()), outputTail, durationMS, false, nil
	}
	return -1, outputTail, durationMS, false, fmt.Errorf("run cron job: %w: %s", runErr, strings.TrimSpace(outputTail))
}

// tailBuffer is an io.Writer that retains only the last max bytes written.
// Its storage never exceeds 2*max regardless of how much is written, and it
// is safe for concurrent writers (stdout and stderr share one).
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max, buf: make([]byte, 0, 2*max)}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return n, nil
	}
	if len(t.buf)+len(p) > cap(t.buf) {
		// Slide the retained tail to the front before appending, so the
		// backing array never grows past its initial 2*max capacity.
		keep := t.max - len(p)
		if keep > len(t.buf) {
			keep = len(t.buf)
		}
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-keep:]...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// String returns the retained output, at most max bytes.
func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return tailString(string(t.buf), t.max)
}

// buildCronRunArgs assembles the `nerdctl run --rm` argument list for
// RunCronJob. Pure (no exec) so it can be unit-tested, same shape as
// buildRunEphemeralArgs.
func buildCronRunArgs(firingID, image string, command, env, networks []string) []string {
	// -q suppresses nerdctl's own pull-progress output (progress bars,
	// escape codes) from the combined stdout+stderr capture — otherwise a
	// cold pull's progress noise can push a real error message out of the
	// bounded output tail. The image still auto-pulls; only the pull
	// *output* is silenced, confirmed live against a real nerdctl.
	args := []string{"run", "--rm", "-q", "--name", "cron-" + firingID}
	for _, n := range networks {
		args = append(args, "--network", n)
	}
	for _, e := range env {
		args = append(args, "--env", e)
	}
	args = append(args, image)
	return append(args, command...)
}

// tailString returns the last n bytes of s, unchanged if s is already
// within that bound.
func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// containerInfo matches the per-line JSON from `nerdctl ps --format '{{json .}}'`.
type containerInfo struct {
	ID        string `json:"ID"`
	Names     string `json:"Names"`
	Image     string `json:"Image"`
	Status    string `json:"Status"`
	Labels    string `json:"Labels"` // comma-separated key=value
	CreatedAt string `json:"CreatedAt"`
}

func (ci containerInfo) workloadID() string {
	return ci.labels()[workloadIDLabel]
}

// labels parses the comma-separated ps label summary. Values containing
// commas are not recoverable from it; inspect output is authoritative for
// running containers (see ListContainers).
func (ci containerInfo) labels() map[string]string {
	m := make(map[string]string)
	for _, kv := range strings.Split(ci.Labels, ",") {
		parts := strings.SplitN(strings.TrimSpace(kv), "=", 2)
		if len(parts) == 2 {
			m[parts[0]] = parts[1]
		}
	}
	return m
}

// ListContainers returns all containers in the orchestrator namespace.
// For running containers on a mesh-enabled node, a supplementary inspect call
// provides the mesh IP and the authoritative Compose identity labels; other
// containers take their identity from the ps label summary.
func (c *Client) ListContainers(ctx context.Context) ([]types.ActualContainer, error) {
	out, err := c.run(ctx, "ps", "-a", "--format", "{{json .}}")
	if err != nil {
		return nil, err
	}
	var result []types.ActualContainer
	var allLabels []map[string]string
	var proxied bool
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ci containerInfo
		if err := json.Unmarshal([]byte(line), &ci); err != nil {
			continue // skip malformed lines
		}
		labels := ci.labels()
		project, service, number := composeIdentity(labels)
		allLabels = append(allLabels, labels)
		proxied = proxied || labels[ProxyLabel] != "" || labels[MTLSLabel] != ""
		state, exitCode := parsePSStatus(ci.Status)
		result = append(result, types.ActualContainer{
			WorkloadID:     labels[workloadIDLabel],
			ContainerID:    ci.ID,
			Name:           ci.Names,
			Status:         ci.Status,
			ComposeProject: project,
			ComposeService: service,
			ComposeNumber:  number,
			State:          state,
			ExitCode:       exitCode,
			Release:        labels[types.LabelRelease],
			HealthPath:     labels[types.LabelHealth],
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	// Supplement running containers when the mesh network is active.
	meshNet := c.meshNet()
	var inspected map[string]ContainerInspectResult
	if (meshNet != "" || proxied) && len(result) > 0 {
		inspected, err = c.inspectRunning(ctx, result)
		if err != nil {
			return nil, err
		}
		for i := range result {
			if r, ok := inspected[result[i].Name]; ok {
				applyInspect(&result[i], r, meshNet)
			}
		}
		// Repair resolvers on every poll: covers containers placed before the
		// repair existed and any that were recreated outside a placement.
		c.pinResolvers(inspected)
	}
	return c.joinProxies(result, allLabels, inspected, meshNet), nil
}

// parsePSStatus derives the normalized state and exit code from the
// human-readable `nerdctl ps` Status column ("Up", "Up 5 minutes",
// "Exited (3) 2 seconds ago", "Created", ...), since ps JSON carries no
// separate state field. Unrecognized text yields "".
func parsePSStatus(status string) (state string, exitCode int) {
	s := strings.ToLower(strings.TrimSpace(status))
	switch {
	case s == "up" || strings.HasPrefix(s, "up "):
		if strings.Contains(s, "(paused)") {
			return "paused", 0
		}
		return types.StateRunning, 0
	case strings.HasPrefix(s, "exited"):
		if open, closing := strings.IndexByte(s, '('), strings.IndexByte(s, ')'); open >= 0 && closing > open {
			if code, err := strconv.Atoi(s[open+1 : closing]); err == nil {
				exitCode = code
			}
		}
		return types.StateExited, exitCode
	case strings.HasPrefix(s, "created"):
		return "created", 0
	case strings.HasPrefix(s, "restarting"):
		return "restarting", 0
	case strings.HasPrefix(s, "paused"):
		return "paused", 0
	}
	return "", 0
}

// applyInspect overwrites ac's identity with the inspected labels and sets
// its IP on meshNet. A container whose inspected ID differs (recreated
// between ps and inspect) is left untouched rather than mixing two instances.
func applyInspect(ac *types.ActualContainer, r ContainerInspectResult, meshNet string) {
	if r.ID != "" && ac.ContainerID != "" && !strings.HasPrefix(r.ID, ac.ContainerID) {
		return
	}
	ac.WorkloadID = r.Config.Labels[workloadIDLabel]
	ac.ComposeProject, ac.ComposeService, ac.ComposeNumber = composeIdentity(r.Config.Labels)
	ac.MeshIP = networkIP(r, meshNet)
}

// networkIP returns the container's address on netName (see NetworkName).
func networkIP(r ContainerInspectResult, netName string) string {
	for key, n := range r.NetworkSettings.Networks {
		if name, _ := r.NetworkName(key); name == netName {
			return n.IPAddress
		}
	}
	return ""
}

// NetworkName maps a NetworkSettings.Networks key to the network it belongs
// to, plus the container interface when the key names one. nerdctl's
// Docker-compatible inspect keys the map by interface ("unknown-eth0",
// "unknown-eth1", ... — verified with nerdctl v2.3.1), not by network name;
// the nerdctl/networks label lists the networks in interface order, so
// ethN is the label's Nth network. Any other key is already a network name
// (other runtimes/versions) and is returned unchanged.
func (r ContainerInspectResult) NetworkName(key string) (network, iface string) {
	iface, ok := strings.CutPrefix(key, "unknown-")
	if !ok {
		return key, ""
	}
	idx, err := strconv.Atoi(strings.TrimPrefix(iface, "eth"))
	if !strings.HasPrefix(iface, "eth") || err != nil {
		return key, iface
	}
	var nets []string
	if json.Unmarshal([]byte(r.Config.Labels[networksLabel]), &nets) != nil || idx < 0 || idx >= len(nets) {
		return key, iface
	}
	return nets[idx], iface
}

// inspectRunning calls nerdctl inspect for running containers and returns the
// results keyed by container name.
func (c *Client) inspectRunning(ctx context.Context, containers []types.ActualContainer) (map[string]ContainerInspectResult, error) {
	var names []string
	for _, ac := range containers {
		if strings.HasPrefix(strings.ToLower(ac.Status), "up") {
			names = append(names, ac.Name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}

	args := append([]string{"inspect", "--type=container", "--"}, names...)
	out, err := c.runStdout(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("inspect running containers: %w", err)
	}
	var results []ContainerInspectResult
	if err := json.Unmarshal(bytes.TrimSpace(out), &results); err != nil {
		return nil, fmt.Errorf("decode container inspect: %w", err)
	}
	m := make(map[string]ContainerInspectResult, len(results))
	for _, r := range results {
		m[strings.TrimPrefix(r.Name, "/")] = r
	}
	return m, nil
}

func (c *Client) composeDir(stackName string) (string, error) {
	if err := validateName(stackName); err != nil {
		return "", err
	}
	return filepath.Join(c.dataDir, "stacks", stackName), nil
}

// ComposeUp writes the compose YAML and runs nerdctl compose up -d.
// If spec.ResolvedEnv is non-empty (secrets resolved at placement time), a
// .env file is written alongside the compose file so nerdctl compose picks
// them up automatically.
func (c *Client) ComposeUp(ctx context.Context, workloadID string, spec types.ComposeStackSpec, portAllocations []types.PortAllocation, registryCABundle string, resolvedSecretFiles []types.ResolvedSecretFile) error {
	return c.ComposeUpWithSecrets(ctx, workloadID, "", spec, portAllocations, registryCABundle, resolvedSecretFiles, nil)
}

// ComposeUpWithSecrets is ComposeUp for a stack that may declare per-service
// secrets, which fetch carries the logins for.
func (c *Client) ComposeUpWithSecrets(ctx context.Context, workloadID, specHash string, spec types.ComposeStackSpec, portAllocations []types.PortAllocation, registryCABundle string, resolvedSecretFiles []types.ResolvedSecretFile, fetch *types.SecretFetch) error {
	c.opMu.RLock()
	defer c.opMu.RUnlock()
	if err := validateName(spec.Name); err != nil {
		return err
	}
	meshNet, dnsIP, dnsPort, err := c.containerNetwork()
	if err != nil {
		return err
	}
	if p := c.protect(); p != nil {
		if err := p.CheckStack(spec.Name); err != nil {
			return fmt.Errorf("workload mTLS: %w", err)
		}
	}
	if len(spec.ComposeYAML) > maxComposeYAMLSize {
		return fmt.Errorf("compose YAML exceeds maximum size of %d bytes", maxComposeYAMLSize)
	}
	if isSpecDescriptor(spec.ComposeYAML) {
		return fmt.Errorf("compose_yaml contains a workload spec descriptor (kind:/compose_yaml: wrapper), not a Docker Compose file — submit the raw compose YAML instead")
	}
	if err := c.checkVolumes(composeVolumes(spec.Name, spec.ComposeYAML)); err != nil {
		return err
	}
	dir, err := c.composeDir(spec.Name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create compose dir: %w", err)
	}
	composeYAML := rewriteComposePorts(spec.ComposeYAML, portAllocations)
	// The authoritative workload ID lets mesh discovery resolve each service
	// container against Raft state, exactly like a standalone container.
	if workloadID != "" {
		composeYAML = injectServiceLabel(composeYAML, workloadIDLabel, workloadID)
	}
	composeYAML = injectMeshNetwork(composeYAML, meshNet)
	composeYAML = injectComposeDNS(composeYAML, dnsIP, dnsPort)
	if len(resolvedSecretFiles) > 0 {
		stagingRoot := filepath.Join(secretsRuntimeRoot(), spec.Name)
		if err := stageSecretFiles(stagingRoot, resolvedSecretFiles, func(f types.ResolvedSecretFile) string { return f.Service }); err != nil {
			return fmt.Errorf("stage secret files: %w", err)
		}
		composeYAML = injectSecretVolumes(composeYAML, stagingRoot, resolvedSecretFiles)
	}
	// Fetched before anything is started: a service that cannot get its secrets
	// fails the whole stack.
	composeYAML, err = c.mountStackSecrets(ctx, workloadID, specHash, spec, composeYAML, fetch)
	if err != nil {
		return err
	}
	composeFile := filepath.Join(dir, "docker-compose.yml")
	// Passed explicitly to nerdctl below via --env-file: unlike Docker Compose,
	// nerdctl doesn't reliably auto-discover a .env file sitting next to the
	// compose file (containerd/nerdctl#1213), so ${VAR} interpolation for
	// secret/config refs would otherwise fail with "environment variable
	// needs to be set" even though the file is written right here.
	envFile := ""
	if len(spec.ResolvedEnv) > 0 {
		envContent := strings.Join(spec.ResolvedEnv, "\n") + "\n"
		envFile = filepath.Join(dir, ".env")
		if err := os.WriteFile(envFile, []byte(envContent), 0o600); err != nil {
			return fmt.Errorf("write env file: %w", err)
		}
	}
	hostsDir := ""
	if hosts := composeImageHosts(spec.ComposeYAML); len(hosts) > 0 {
		dir, err := c.materializeRegistryCA(hosts, registryCABundle)
		if err != nil {
			slog.Error("nerdctl: materialize registry CA failed", "hosts", hosts, "err", err)
		} else {
			hostsDir = dir
		}
	}
	composeArgs := []string{"compose", "-f", composeFile, "--project-name", spec.Name}
	if envFile != "" {
		composeArgs = append(composeArgs, "--env-file", envFile)
	}
	composeArgs = append(composeArgs, "up", "-d")

	// Record the nerdctl compose invocation as an orchestrator.last-command
	// label on every service — the compose analogue of the per-container
	// label RunContainer sets directly (see the comment there). nerdctl
	// compose starts every service with this one command, so unlike a plain
	// container there's no more specific "the command for just this
	// container" to record; secrets never appear in composeArgs itself (they
	// reach containers via --env-file/${VAR} interpolation, not command-line
	// flags), so no redaction is needed here.
	global := []string{"--namespace", c.namespace}
	if c.address != "" {
		global = append(global, "--address", c.address)
	}
	if spec.InsecureRegistry {
		global = append(global, "--insecure-registry")
	}
	if hostsDir != "" {
		global = append(global, "--hosts-dir", hostsDir+","+defaultHostsDirs())
	}
	full := append([]string{c.binary}, append(global, composeArgs...)...)
	cmdLabel := truncateForLabel(lastCommandLabel, shellQuoteJoin(full))
	composeYAML = injectLastCommandLabel(composeYAML, cmdLabel)

	if err := os.WriteFile(composeFile, []byte(composeYAML), 0o600); err != nil {
		return fmt.Errorf("write compose file: %w", err)
	}
	if _, err = c.execAwaitingPort(ctx, spec.InsecureRegistry, hostsDir, composeArgs...); err != nil {
		if retry, err := c.removeStaleServices(ctx, spec.Name, err); !retry {
			return err
		}
		if _, err := c.execAwaitingPort(ctx, spec.InsecureRegistry, hostsDir, composeArgs...); err != nil {
			return err
		}
	}
	pruneStackSecrets(spec)
	c.pinContainers(ctx, c.stackContainerNames(ctx, spec.Name))
	// A fresh placement restores the project, superseding any recovery a
	// mesh migration left pending for it.
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return c.updatePendingCompose(func(p map[string]string) { delete(p, spec.Name) })
}

// ComposeFileContents returns the materialized docker-compose.yml for
// stackName exactly as it was written by ComposeUp — ports rewritten to
// loopback bindings, mesh network and secret-volume mounts injected, and the
// orchestrator.last-command label set. Deliberately does not expose the
// adjacent .env file: that's the one place on disk where resolved secret
// plaintext lives for a stack (see ComposeUp), since the compose YAML itself
// only ever references secrets via ${VAR} substitution, never a literal
// value — so the compose file alone is safe to display as-is.
func (c *Client) ComposeFileContents(stackName string) (string, error) {
	dir, err := c.composeDir(stackName)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	if err != nil {
		return "", fmt.Errorf("read compose file for stack %q: %w", stackName, err)
	}
	return string(data), nil
}

// ComposeDown stops and removes a compose stack. The project directory (the
// compose file and .env) and the staged secret files are deleted only after
// `compose down` succeeds, so a failed teardown can be retried. With no
// compose file left, the stack counts as gone once no container carries its
// project label; leftovers (e.g. from a teardown that predates this rule) are
// force-removed.
func (c *Client) ComposeDown(ctx context.Context, stackName string, opts ...RemoveOption) error {
	c.opMu.RLock()
	defer c.opMu.RUnlock()
	dir, err := c.composeDir(stackName)
	if err != nil {
		return err
	}
	composeFile := filepath.Join(dir, "docker-compose.yml")
	// Note the services' anonymous volumes while their containers still exist;
	// compose down leaves them behind and nothing labels them afterwards.
	var anonymous []string
	if !removeOptionsOf(opts).keepVolumes {
		if ids, err := c.runStdout(ctx, "ps", "-a", "-q", "--filter", "label="+ComposeProjectLabel+"="+stackName); err == nil {
			anonymous = c.anonymousVolumesOf(ctx, strings.Fields(string(ids))...)
		}
	}
	if _, statErr := os.Stat(composeFile); statErr != nil {
		if !os.IsNotExist(statErr) {
			return fmt.Errorf("compose file for stack %q: %w", stackName, statErr)
		}
		if err := c.removeComposeLeftovers(ctx, stackName); err != nil {
			return err
		}
	} else {
		// Explicit stop before down for the same reason as RemoveContainer: rootlesskit
		// must release port-forwarding before containers are deleted. compose down issues
		// stops internally, but running stop first ensures the network teardown is fully
		// complete before removal begins.
		_, _ = c.run(ctx, "compose", "-f", composeFile, "--project-name", stackName, "stop")
		if _, err := c.run(ctx, "compose", "-f", composeFile, "--project-name", stackName, "down", "--remove-orphans"); err != nil {
			// A stack can become impossible to bring down through compose when
			// its saved YAML is invalid (for example, duplicate mapping keys).
			// The project label still identifies its containers, so force-remove
			// those and finish cleanup. Keep the original compose error for other
			// failures so a transient runtime problem remains retryable.
			msg := strings.ToLower(err.Error())
			if !strings.Contains(msg, "yaml:") && !strings.Contains(msg, "failed to parse") {
				return err
			}
			slog.Warn("nerdctl: compose down could not parse saved stack file; removing project containers by label",
				"stack", stackName, "err", err)
			if cleanupErr := c.removeComposeLeftovers(ctx, stackName); cleanupErr != nil {
				return errors.Join(err, fmt.Errorf("remove compose leftovers for stack %q: %w", stackName, cleanupErr))
			}
		}
	}
	// A project network can outlive both paths above: the label-based cleanup
	// removes only containers, and compose down skips networks it could not
	// delete or that the saved file no longer declares. A later compose up of
	// the same project can then fail, so keep the teardown record and files
	// until the networks are gone, leaving a removal retry possible.
	if err := c.removeComposeNetworks(ctx, stackName); err != nil {
		return err
	}
	c.settleVolumes(ctx, stackName, anonymous)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove compose dir for stack %q: %w", stackName, err)
	}
	if err := os.RemoveAll(filepath.Join(secretsRuntimeRoot(), stackName)); err != nil {
		return fmt.Errorf("remove secret staging dir for stack %q: %w", stackName, err)
	}
	if err := os.RemoveAll(fetchedStackRoot(stackName)); err != nil {
		return fmt.Errorf("remove fetched secrets for stack %q: %w", stackName, err)
	}
	return nil
}

// removeComposeNetworks removes the networks owned by this Compose project and
// returns once none is listed. Shared and external networks do not carry the
// project's Compose label.
func (c *Client) removeComposeNetworks(ctx context.Context, stackName string) error {
	const maxWait = 30 * time.Second
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var rmErr error
	for {
		networks, err := c.ListNetworks(ctx)
		if err != nil {
			return fmt.Errorf("list networks after removing stack %q: %w", stackName, err)
		}
		var remaining []string
		for _, network := range networks {
			// Listed by nerdctl but built in, so it cannot inspect them.
			if network.Name == "host" || network.Name == "none" {
				continue
			}
			detail, err := c.InspectNetwork(ctx, network.Name)
			if err != nil {
				// A network may disappear between list and inspect. Retry the
				// removal rather than treating an uninspected network as gone.
				return fmt.Errorf("inspect network %q after removing stack %q: %w", network.Name, stackName, err)
			}
			if detail.Labels[ComposeProjectLabel] == stackName {
				remaining = append(remaining, network.Name)
			}
		}
		if len(remaining) == 0 {
			return nil
		}
		// A failure (still in use, or already being deleted) is retried on the
		// next tick and reported only if the network never goes away.
		_, rmErr = c.run(ctx, append([]string{"network", "rm", "--"}, remaining...)...)
		select {
		case <-ctx.Done():
			return fmt.Errorf("remove stack %q networks %v: %w", stackName, remaining, errors.Join(ctx.Err(), rmErr))
		case <-deadline.C:
			return errors.Join(fmt.Errorf("timed out removing stack %q networks %v", stackName, remaining), rmErr)
		case <-ticker.C:
		}
	}
}

// removeComposeLeftovers force-removes containers labelled with stackName's
// compose project, for a stack whose compose file is already gone.
func (c *Client) removeComposeLeftovers(ctx context.Context, stackName string) error {
	out, err := c.runStdout(ctx, "ps", "-a", "-q", "--filter", "label="+ComposeProjectLabel+"="+stackName)
	if err != nil {
		return err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil
	}
	_, err = c.run(ctx, append([]string{"rm", "-f"}, ids...)...)
	return err
}

// parseComposePSOutput handles both JSON array and JSONL output from
// `nerdctl compose ps --format json`, which varies across nerdctl versions.
func parseComposePSOutput(out []byte) ([]serviceInfo, error) {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil, nil
	}
	if out[0] == '[' {
		var services []serviceInfo
		if err := json.Unmarshal(out, &services); err != nil {
			return nil, err
		}
		return services, nil
	}
	// Fall back to JSONL (one object per line).
	var services []serviceInfo
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var si serviceInfo
		if err := json.Unmarshal(line, &si); err != nil {
			continue
		}
		services = append(services, si)
	}
	return services, scanner.Err()
}

// serviceInfo matches the per-line JSON from `nerdctl compose ps --format '{{json .}}'`.
type serviceInfo struct {
	ID       string `json:"ID"`
	Name     string `json:"Name"`
	Service  string `json:"Service"`
	Status   string `json:"Status"`
	State    string `json:"State"`
	ExitCode int    `json:"ExitCode"`
}

// ContainerInspectResult holds the fields we surface from `nerdctl inspect`.
type ContainerInspectResult struct {
	ID   string `json:"Id"`
	Name string `json:"Name"`
	// ResolvConfPath is the host file the container mounts as /etc/resolv.conf.
	ResolvConfPath string `json:"ResolvConfPath"`
	State          struct {
		Status    string `json:"Status"`
		Running   bool   `json:"Running"`
		Pid       int    `json:"Pid"`
		StartedAt string `json:"StartedAt"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Env    []string          `json:"Env"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		PortBindings map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"PortBindings"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress  string `json:"IPAddress"`
			Gateway    string `json:"Gateway"`
			MacAddress string `json:"MacAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		Mode        string `json:"Mode"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`

	// LastCommand is the exact nerdctl command line used to (re)start this
	// container, with any secret-derived -e values redacted. Read back from
	// Config.Labels[lastCommandLabel] after unmarshalling, since it's an
	// orchestrator-set container label rather than something nerdctl inspect
	// reports under its own name. Persists across orchestrator restarts,
	// since it rides on containerd's own container metadata.
	LastCommand string `json:"-"`
}

// InspectContainer returns full runtime details for the named container.
func (c *Client) InspectContainer(ctx context.Context, name string) (*ContainerInspectResult, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	out, err := c.runStdout(ctx, "inspect", "--type=container", "--", name)
	if err != nil {
		return nil, err
	}
	var results []ContainerInspectResult
	if err := json.Unmarshal(bytes.TrimSpace(out), &results); err != nil {
		return nil, fmt.Errorf("parse container inspect: %w", err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("container %q not found", name)
	}
	results[0].LastCommand = results[0].Config.Labels[lastCommandLabel]
	return &results[0], nil
}

// RestartContainer restarts the named container.
func (c *Client) RestartContainer(ctx context.Context, name string) error {
	if err := validateName(name); err != nil {
		return err
	}
	if err := c.checkFetchedSecrets(ctx, name); err != nil {
		return err
	}
	_, err := c.run(ctx, "restart", "--", name)
	return err
}

// NetworkInfo is the per-entry data from `nerdctl network ls --format '{{json .}}'`.
type NetworkInfo struct {
	NetworkID string `json:"NetworkID"`
	Name      string `json:"Name"`
	Driver    string `json:"Driver"`
	IPv4      string `json:"IPv4"`
	Labels    string `json:"Labels"`
}

// NetworkContainer is a container attached to a network.
type NetworkContainer struct {
	Name        string `json:"Name"`
	IPv4Address string `json:"IPv4Address"`
}

// NetworkDetail is the full inspect result from `nerdctl network inspect`.
type NetworkDetail struct {
	Name   string `json:"Name"`
	ID     string `json:"Id"`
	Driver string `json:"Driver"`
	IPAM   struct {
		Config []struct {
			Subnet  string `json:"Subnet"`
			Gateway string `json:"Gateway"`
		} `json:"Config"`
	} `json:"IPAM"`
	Containers map[string]NetworkContainer `json:"Containers"`
	Labels     map[string]string           `json:"Labels"`
}

// VolumeInfo is the per-entry data from `nerdctl volume ls --format '{{json .}}'`.
type VolumeInfo struct {
	Name       string `json:"Name"`
	Driver     string `json:"Driver"`
	Mountpoint string `json:"Mountpoint"`
	Labels     string `json:"Labels"`
}

// VolumeDetail is the full inspect result from `nerdctl volume inspect`.
type VolumeDetail struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Mountpoint string            `json:"Mountpoint"`
	Labels     map[string]string `json:"Labels"`
	Scope      string            `json:"Scope"`
}

// patchMeshConflist injects the mesh-CIDR route into name's generated CNI
// conflist (see injectMeshRoute), writing via a same-directory temp file +
// rename so a concurrent container start never reads a half-written file.
func (c *Client) patchMeshConflist(ctx context.Context, name, meshCIDR, gw string) error {
	native, err := c.NetworkNative(ctx, name)
	if err != nil {
		return err
	}
	if native.File == "" {
		return fmt.Errorf("native inspect reported no conflist file")
	}
	raw, err := os.ReadFile(native.File)
	if err != nil {
		return err
	}
	patched, changed, err := injectMeshRoute(raw, meshCIDR, gw)
	if err != nil || !changed {
		return err
	}
	tmp := native.File + ".tmp"
	if err := os.WriteFile(tmp, patched, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, native.File)
}

// fileExists reports whether path exists (as any file type).
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// buildEnsureMeshNetworkArgs assembles the `nerdctl network create` argument
// list for the mesh network. Pure (no exec) so it can be unit-tested.
func buildEnsureMeshNetworkArgs(name, subnet, gateway string, mtu int) []string {
	args := []string{
		"network", "create",
		"--internal",
		"--subnet", subnet,
		"--gateway", gateway,
		"--label", meshNetworkLabel + "=" + subnet,
	}
	if mtu > 0 {
		args = append(args, "--opt", fmt.Sprintf("com.docker.network.driver.mtu=%d", mtu))
	}
	return append(args, name)
}

// networkMatches reports whether detail's IPAM already declares subnet.
func networkMatches(detail *NetworkDetail, subnet string) bool {
	for _, cfg := range detail.IPAM.Config {
		if cfg.Subnet == subnet {
			return true
		}
	}
	return false
}

// networkNativePlugin is the subset of a native-mode `nerdctl network
// inspect` bridge plugin entry this package cares about.
type networkNativePlugin struct {
	Type      string `json:"type"`
	Bridge    string `json:"bridge"`
	IsGateway bool   `json:"isGateway"`
	IPMasq    bool   `json:"ipMasq"`
	MTU       int    `json:"mtu"`
	IPAM      struct {
		Routes []IPAMRoute `json:"routes"`
	} `json:"ipam"`
}

type networkNativeDetail struct {
	CNI struct {
		Plugins []networkNativePlugin `json:"plugins"`
	} `json:"CNI"`
	File string `json:"File"`
}

// NativeNetworkInfo is the parsed fields this package needs from the native
// (CNI conflist) view of a network: the real host bridge device name
// (nerdctl does not name it after the network's logical name — see
// generateCNIConfig in nerdctl's netutil package), whether it was created
// --internal, the ipam routes the bridge plugin will install into containers,
// and the conflist file path (patched in place by patchMeshConflist).
type NativeNetworkInfo struct {
	BridgeDevice string
	Internal     bool
	Routes       []IPAMRoute
	File         string
	MTU          int // 0 when the conflist does not set one
}

// NetworkNative runs `nerdctl network inspect --mode native` on name and
// extracts the bridge device name and internal-ness from its CNI plugin
// chain. Works for any network, not just the mesh one — e.g. it's also how
// the network troubleshooter checks "bridge" itself.
func (c *Client) NetworkNative(ctx context.Context, name string) (*NativeNetworkInfo, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	out, err := c.runStdout(ctx, "network", "inspect", "--mode", "native", "--", name)
	if err != nil {
		return nil, err
	}
	return parseNetworkNative(out)
}

// parseNetworkNative parses the JSON output of `nerdctl network inspect
// --mode native` for a single network. Separated from the exec call so it can
// be unit-tested against a fixture.
func parseNetworkNative(raw []byte) (*NativeNetworkInfo, error) {
	var results []networkNativeDetail
	if err := json.Unmarshal(bytes.TrimSpace(raw), &results); err != nil {
		return nil, fmt.Errorf("parse native network inspect: %w", err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("network not found")
	}
	for _, p := range results[0].CNI.Plugins {
		if p.Type != "bridge" {
			continue
		}
		return &NativeNetworkInfo{
			BridgeDevice: p.Bridge,
			Internal:     !p.IsGateway && !p.IPMasq,
			Routes:       p.IPAM.Routes,
			File:         results[0].File,
			MTU:          p.MTU,
		}, nil
	}
	return nil, fmt.Errorf("no bridge plugin in network config")
}

// ListNetworks returns all networks in the orchestrator namespace.
func (c *Client) ListNetworks(ctx context.Context) ([]NetworkInfo, error) {
	out, err := c.runStdout(ctx, "network", "ls", "--format", "{{json .}}")
	if err != nil {
		return nil, err
	}
	var result []NetworkInfo
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ni NetworkInfo
		if err := json.Unmarshal([]byte(line), &ni); err != nil {
			continue
		}
		result = append(result, ni)
	}
	return result, scanner.Err()
}

// InspectNetwork returns full details for a single network by name.
func (c *Client) InspectNetwork(ctx context.Context, name string) (*NetworkDetail, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	out, err := c.runStdout(ctx, "network", "inspect", "--", name)
	if err != nil {
		return nil, err
	}
	var results []NetworkDetail
	if err := json.Unmarshal(bytes.TrimSpace(out), &results); err != nil {
		return nil, fmt.Errorf("parse network inspect: %w", err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("network %q not found", name)
	}
	return &results[0], nil
}

// ListVolumes returns all named volumes in the orchestrator namespace.
func (c *Client) ListVolumes(ctx context.Context) ([]VolumeInfo, error) {
	out, err := c.runStdout(ctx, "volume", "ls", "--format", "{{json .}}")
	if err != nil {
		return nil, err
	}
	var result []VolumeInfo
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var vi VolumeInfo
		if err := json.Unmarshal([]byte(line), &vi); err != nil {
			continue
		}
		result = append(result, vi)
	}
	return result, scanner.Err()
}

// InspectVolume returns full details for a single volume by name.
func (c *Client) InspectVolume(ctx context.Context, name string) (*VolumeDetail, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	out, err := c.runStdout(ctx, "volume", "inspect", "--", name)
	if err != nil {
		return nil, err
	}
	var results []VolumeDetail
	if err := json.Unmarshal(bytes.TrimSpace(out), &results); err != nil {
		return nil, fmt.Errorf("parse volume inspect: %w", err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("volume %q not found", name)
	}
	return &results[0], nil
}

// ComposePS returns every container of a compose stack, including exited
// ones, with their state. Returns nil, nil if the stack is not deployed on
// this node.
func (c *Client) ComposePS(ctx context.Context, stackName string) ([]types.ActualContainer, error) {
	dir, err := c.composeDir(stackName)
	if err != nil {
		return nil, err
	}
	composeFile := filepath.Join(dir, "docker-compose.yml")
	if _, err := os.Stat(composeFile); err != nil {
		return nil, nil
	}
	// nerdctl compose ps only accepts "table" or "json" as format values;
	// the Go template syntax {{json .}} used by plain "nerdctl ps" is not supported.
	// Use runStdout so that nerdctl log lines written to stderr do not corrupt
	// the JSON output we need to parse.
	out, err := c.runStdout(ctx, "compose", "-f", composeFile, "--project-name", stackName, "ps", "-a", "--format", "json")
	if err != nil {
		return nil, err
	}
	services, err := parseComposePSOutput(out)
	if err != nil {
		return nil, fmt.Errorf("parse compose ps output: %w", err)
	}
	result := make([]types.ActualContainer, 0, len(services))
	for _, si := range services {
		ac := types.ActualContainer{
			ContainerID:    si.ID,
			Name:           si.Name,
			Status:         si.Status,
			ComposeProject: stackName,
			ComposeService: si.Service,
			State:          strings.ToLower(si.State),
			ExitCode:       si.ExitCode,
		}
		// nerdctl 2.x compose ps JSON has State/ExitCode but no Status;
		// older versions have only Status.
		if ac.State == "" {
			ac.State, ac.ExitCode = parsePSStatus(si.Status)
		}
		if ac.Status == "" {
			ac.Status = ac.State
			if ac.State == types.StateExited {
				ac.Status = fmt.Sprintf("exited (%d)", ac.ExitCode)
			}
		}
		result = append(result, ac)
	}
	return result, nil
}
