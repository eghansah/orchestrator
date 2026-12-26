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
	"path/filepath"
	"sort"
	"strings"
)

// meshNetworkLabel marks the per-node mesh network so it is recognizable as
// orchestrator-managed (value is the subnet it was created for).
const meshNetworkLabel = "orchestrator.mesh"

// SystemServiceLabel marks containers run by the system-service controller
// (ingressd, meshrouterd). Its value is the service name. Mesh migration uses
// it, never the container name alone, to recognize a managed system service.
const SystemServiceLabel = "orchestrator.system-service"

// MeshNetworkSpec is the desired shape of the per-node mesh network.
type MeshNetworkSpec struct {
	Name     string // nerdctl network name, e.g. "mesh0"
	Subnet   string // this node's assigned /24
	Gateway  string // this node's mesh address (first host of Subnet)
	MeshCIDR string // whole-cluster mesh range, routed via Gateway
	MTU      int    // bridge MTU; 0 skips the check
}

// MeshDrift lists why an existing mesh network no longer matches its spec.
// An empty result from CheckMeshNetwork with exists=true means healthy.
type MeshDrift []string

// CheckMeshNetwork inspects the mesh network without changing anything.
// It is cheap enough to run on a periodic cadence: two inspect calls.
func (c *Client) CheckMeshNetwork(ctx context.Context, spec MeshNetworkSpec) (exists bool, drift MeshDrift, err error) {
	if err := validateName(spec.Name); err != nil {
		return false, nil, err
	}
	detail, err := c.InspectNetwork(ctx, spec.Name)
	if err != nil {
		if isNetworkNotFound(err) {
			return false, nil, nil
		}
		return false, nil, fmt.Errorf("inspect mesh network %q: %w", spec.Name, err)
	}
	native, err := c.NetworkNative(ctx, spec.Name)
	if err != nil {
		return true, nil, fmt.Errorf("inspect mesh network %q conflist: %w", spec.Name, err)
	}
	return true, meshDrift(detail, native, spec), nil
}

// meshDrift compares an inspected network with spec. Pure for unit tests.
func meshDrift(detail *NetworkDetail, native *NativeNetworkInfo, spec MeshNetworkSpec) MeshDrift {
	var drift MeshDrift
	if !networkMatches(detail, spec.Subnet) {
		drift = append(drift, fmt.Sprintf("subnet is not %s", spec.Subnet))
	}
	for _, cfg := range detail.IPAM.Config {
		if cfg.Subnet == spec.Subnet && cfg.Gateway != "" && cfg.Gateway != spec.Gateway {
			drift = append(drift, fmt.Sprintf("gateway is %s, want %s", cfg.Gateway, spec.Gateway))
		}
	}
	if !native.Internal {
		drift = append(drift, "network is not --internal")
	}
	if !hasMeshRoute(native.Routes, spec.MeshCIDR, spec.Gateway) {
		drift = append(drift, fmt.Sprintf("route %s via %s missing", spec.MeshCIDR, spec.Gateway))
	}
	if spec.MTU > 0 && native.MTU != 0 && native.MTU != spec.MTU {
		drift = append(drift, fmt.Sprintf("MTU is %d, want %d", native.MTU, spec.MTU))
	}
	return drift
}

// isNetworkNotFound reports whether err is nerdctl saying the network does not
// exist, as opposed to a real failure. nerdctl words this differently across
// versions: "network X not found" / "no such network", and newer ones
// "no network found matching: X" with "unable to find any network matching the
// provided request". Missing any of them stops the mesh network from ever
// being created.
func isNetworkNotFound(err error) bool {
	text := strings.ToLower(err.Error())
	for _, phrase := range []string{"not found", "no such network", "no network found", "unable to find any network"} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// MeshMigrationHooks lets the caller coordinate a mesh network rebuild with
// components the client does not own.
type MeshMigrationHooks struct {
	// SystemContainers maps container IDs (full or prefix) recorded by the
	// system-service controller to their service name, for system containers
	// started before SystemServiceLabel existed.
	SystemContainers map[string]string
	// SuspendSystem stops the named system services for the duration of fn
	// without changing their persisted desired state, then restores those
	// whose desired state is running. Nil means none may be attached.
	SuspendSystem func(ctx context.Context, names []string, fn func() error) error
	// WorkloadID resolves a compose project on this node to its stack's
	// workload ID, so a re-up can add the identity label. ok=false means the
	// project is no longer desired here and needs no recovery.
	WorkloadID func(project string) (id string, ok bool)
}

// MeshAttachments is the preflight classification of the containers attached
// to a mesh network that must be removed before `network rm` can succeed.
type MeshAttachments struct {
	Remove    []string // managed standalone and compose containers to stop+rm
	Projects  []string // compose projects to re-`compose up` after the rebuild
	System    []string // system services to suspend while the network is rebuilt
	Unmanaged []string // not ours: blocks the migration, never touched
}

// ErrMeshMigrationBlocked is returned (wrapped) when unmanaged containers pin
// the mesh network. Nothing has been removed when it is returned.
var ErrMeshMigrationBlocked = errors.New("mesh network migration blocked")

// EnsureMeshNetwork makes the per-node mesh network match spec: created
// --internal (so nerdctl bakes in no competing default route; see
// buildRunArgs), with the gateway address left to meshrouterd, the bridge MTU
// matching the tunnel, and the conflist patched with a route for the whole
// mesh CIDR via the gateway (see injectMeshRoute).
//
// A drifted network is migrated as a resumable operation. Attachments are
// classified first; unmanaged ones abort the migration before any workload
// is touched. Otherwise compose projects are recorded as pending recovery
// (persisted, so a daemon restart resumes them), managed system services are
// suspended through hooks, managed containers are removed (the leader's
// reconciler re-places standalone ones), and the network is rebuilt. The
// caller must keep mesh attachment disabled until this returns nil, and must
// call RecoverPendingCompose until no projects remain: a ready network alone
// does not mean the migration is complete.
func (c *Client) EnsureMeshNetwork(ctx context.Context, spec MeshNetworkSpec, hooks MeshMigrationHooks) error {
	exists, drift, err := c.CheckMeshNetwork(ctx, spec)
	if err != nil {
		return err
	}
	if exists && len(drift) == 0 {
		return nil
	}

	// Recheck under the exclusive lock: no placement or removal may
	// interleave with the rebuild.
	c.opMu.Lock()
	defer c.opMu.Unlock()
	exists, drift, err = c.CheckMeshNetwork(ctx, spec)
	if err != nil {
		return err
	}
	if exists && len(drift) == 0 {
		return nil
	}
	c.SetMeshNetwork("")
	if !exists {
		return c.createMeshNetwork(ctx, spec)
	}

	slog.Info("nerdctl: mesh network drifted, migrating", "name", spec.Name, "drift", strings.Join(drift, "; "))
	att, err := c.meshAttachments(ctx, spec.Name, hooks.SystemContainers)
	if err != nil {
		return fmt.Errorf("preflight mesh network %q: %w", spec.Name, err)
	}
	if len(att.Unmanaged) > 0 {
		return fmt.Errorf("%w: network %q (%s) is pinned by unmanaged containers %s; remove or disconnect them — no workloads were changed",
			ErrMeshMigrationBlocked, spec.Name, strings.Join(drift, "; "), strings.Join(att.Unmanaged, ", "))
	}
	if len(att.System) > 0 && hooks.SuspendSystem == nil {
		return fmt.Errorf("%w: system services %s are attached and cannot be suspended", ErrMeshMigrationBlocked, strings.Join(att.System, ", "))
	}

	// Record recovery before removing anything, so a crash resumes it.
	c.pendingMu.Lock()
	err = c.updatePendingCompose(func(p map[string]string) {
		for _, project := range att.Projects {
			id := p[project]
			if hooks.WorkloadID != nil {
				if wid, ok := hooks.WorkloadID(project); ok {
					id = wid
				}
			}
			p[project] = id
		}
	})
	c.pendingMu.Unlock()
	if err != nil {
		return fmt.Errorf("record pending compose recovery: %w", err)
	}

	rebuild := func() error {
		for _, name := range att.Remove {
			slog.Info("nerdctl: removing container from drifted mesh network", "container", name, "network", spec.Name)
			if err := c.removeContainer(ctx, name); err != nil {
				return fmt.Errorf("remove container %q: %w", name, err)
			}
		}
		if _, err := c.run(ctx, "network", "rm", "--", spec.Name); err != nil {
			return fmt.Errorf("remove drifted mesh network %q: %w", spec.Name, err)
		}
		return c.createMeshNetwork(ctx, spec)
	}
	if len(att.System) > 0 {
		return hooks.SuspendSystem(ctx, att.System, rebuild)
	}
	return rebuild()
}

func (c *Client) createMeshNetwork(ctx context.Context, spec MeshNetworkSpec) error {
	if _, err := c.run(ctx, buildEnsureMeshNetworkArgs(spec.Name, spec.Subnet, spec.Gateway, spec.MTU)...); err != nil {
		return fmt.Errorf("create mesh network %q (%s): %w", spec.Name, spec.Subnet, err)
	}
	if err := c.patchMeshConflist(ctx, spec.Name, spec.MeshCIDR, spec.Gateway); err != nil {
		// Leave the unpatched network in place: the next check sees the
		// missing route as drift and rebuilds it.
		return fmt.Errorf("patch mesh network %q conflist: %w", spec.Name, err)
	}
	slog.Info("nerdctl: mesh network ready", "name", spec.Name, "subnet", spec.Subnet,
		"gateway", spec.Gateway, "mesh_cidr", spec.MeshCIDR, "mtu", spec.MTU)
	return nil
}

// meshAttachments inspects every container in the namespace and classifies
// those attached to netName.
func (c *Client) meshAttachments(ctx context.Context, netName string, system map[string]string) (MeshAttachments, error) {
	out, err := c.run(ctx, "ps", "-a", "--format", "{{json .}}")
	if err != nil {
		return MeshAttachments{}, err
	}
	var names []string
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		var ci containerInfo
		if line := strings.TrimSpace(scanner.Text()); line == "" || json.Unmarshal([]byte(line), &ci) != nil {
			continue
		}
		if ci.Names != "" {
			names = append(names, ci.Names)
		}
	}
	if err := scanner.Err(); err != nil {
		return MeshAttachments{}, err
	}
	if len(names) == 0 {
		return MeshAttachments{}, nil
	}
	raw, err := c.runStdout(ctx, append([]string{"inspect", "--type=container", "--"}, names...)...)
	if err != nil {
		return MeshAttachments{}, fmt.Errorf("inspect containers: %w", err)
	}
	var results []ContainerInspectResult
	if err := json.Unmarshal(bytes.TrimSpace(raw), &results); err != nil {
		return MeshAttachments{}, fmt.Errorf("parse container inspect: %w", err)
	}
	return classifyMeshAttachments(results, netName, system), nil
}

// classifyMeshAttachments splits the containers attached to netName into
// managed workloads (safe to remove: standalone containers are re-placed by
// the leader's reconciler, compose services are re-upped locally), managed
// system services (suspended through the controller) and unmanaged ones we
// must not touch. Pure so it can be unit-tested.
func classifyMeshAttachments(results []ContainerInspectResult, netName string, system map[string]string) MeshAttachments {
	var att MeshAttachments
	projects, services := map[string]bool{}, map[string]bool{}
	for _, r := range results {
		if !attachedToNetwork(r, netName) {
			continue
		}
		name := strings.TrimPrefix(r.Name, "/")
		labels := r.Config.Labels
		svc := labels[SystemServiceLabel]
		if svc == "" {
			svc = systemServiceByID(system, r.ID)
		}
		// Compose is checked first: its services also carry the stack's
		// workload-id label, but must be re-upped rather than re-placed.
		switch {
		case labels[ProxyLabel] != "":
			// Recreated on the new network by the mTLS manager.
			att.Remove = append(att.Remove, name)
		case svc != "":
			services[svc] = true
		case labels[ComposeProjectLabel] != "":
			att.Remove = append(att.Remove, name)
			projects[labels[ComposeProjectLabel]] = true
		case labels[workloadIDLabel] != "":
			att.Remove = append(att.Remove, name)
		default:
			att.Unmanaged = append(att.Unmanaged, name)
		}
	}
	for p := range projects {
		att.Projects = append(att.Projects, p)
	}
	for s := range services {
		att.System = append(att.System, s)
	}
	sort.Strings(att.Projects)
	sort.Strings(att.System)
	sort.Strings(att.Unmanaged)
	return att
}

func systemServiceByID(system map[string]string, id string) string {
	if id == "" {
		return ""
	}
	for recorded, name := range system {
		if recorded != "" && (strings.HasPrefix(id, recorded) || strings.HasPrefix(recorded, id)) {
			return name
		}
	}
	return ""
}

// pendingComposePath records compose projects removed by a mesh migration
// that still need `compose up`, keyed by project with the stack's workload ID.
func (c *Client) pendingComposePath() string {
	return filepath.Join(c.dataDir, "mesh", "pending-compose.json")
}

// updatePendingCompose applies fn to the persisted pending set and writes it
// back atomically. Callers hold pendingMu.
func (c *Client) updatePendingCompose(fn func(map[string]string)) error {
	pending, err := c.readPendingCompose()
	if err != nil {
		return err
	}
	before := len(pending)
	fn(pending)
	if len(pending) == 0 && before == 0 {
		return nil
	}
	path := c.pendingComposePath()
	if len(pending) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	data, err := json.MarshalIndent(pending, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (c *Client) readPendingCompose() (map[string]string, error) {
	pending := map[string]string{}
	data, err := os.ReadFile(c.pendingComposePath())
	if os.IsNotExist(err) {
		return pending, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &pending); err != nil {
		return nil, fmt.Errorf("parse %s: %w", c.pendingComposePath(), err)
	}
	return pending, nil
}

// PendingCompose returns the compose projects still awaiting recovery.
func (c *Client) PendingCompose() ([]string, error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	pending, err := c.readPendingCompose()
	if err != nil {
		return nil, err
	}
	projects := make([]string, 0, len(pending))
	for p := range pending {
		projects = append(projects, p)
	}
	sort.Strings(projects)
	return projects, nil
}

// RecoverPendingCompose re-ups each compose project a mesh migration removed,
// from its materialized compose file plus the workload identity label.
// Projects no longer desired on this node are dropped. It returns the
// projects still pending and an error describing the failures; callers retry
// until none remain. The mesh network must be ready (attachment enabled).
func (c *Client) RecoverPendingCompose(ctx context.Context, workloadID func(project string) (string, bool)) ([]string, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.pendingMu.Lock()
	pending, err := c.readPendingCompose()
	c.pendingMu.Unlock()
	if err != nil {
		return nil, err
	}
	done := map[string]bool{}
	var errs []error
	for project, id := range pending {
		if wid, ok := workloadID(project); !ok {
			slog.Info("nerdctl: dropping compose recovery for a stack no longer placed here", "project", project)
			done[project] = true
			continue
		} else {
			id = wid
		}
		if err := c.composeUpExisting(ctx, project, id); err != nil {
			errs = append(errs, fmt.Errorf("compose project %q: %w", project, err))
			continue
		}
		slog.Info("nerdctl: compose project restored after mesh migration", "project", project)
		done[project] = true
	}
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	var remaining []string
	err = c.updatePendingCompose(func(p map[string]string) {
		for project := range p {
			if done[project] {
				delete(p, project)
			} else {
				remaining = append(remaining, project)
			}
		}
	})
	if err != nil {
		errs = append(errs, err)
	}
	sort.Strings(remaining)
	return remaining, errors.Join(errs...)
}

// composeUpExisting re-runs `compose up -d` for a stack from its materialized
// compose file exactly as ComposeUp last wrote it (ports rewritten, mesh
// network, DNS and secret volumes injected, .env alongside when secrets or
// configs were resolved), adding the workload identity label when known so
// stacks materialized by older versions gain mesh discovery. Callers hold opMu.
func (c *Client) composeUpExisting(ctx context.Context, stackName, workloadID string) error {
	dir, err := c.composeDir(stackName)
	if err != nil {
		return err
	}
	composeFile := filepath.Join(dir, "docker-compose.yml")
	data, err := os.ReadFile(composeFile)
	if err != nil {
		return fmt.Errorf("no materialized compose file for stack %q: %w", stackName, err)
	}
	// `compose up` would create a missing secret directory and start the
	// service without its secrets. Only a placement can fetch them again.
	if err := checkComposeSecretFiles(string(data)); err != nil {
		return err
	}
	if workloadID != "" {
		if labeled := injectServiceLabel(string(data), workloadIDLabel, workloadID); labeled != string(data) {
			if err := os.WriteFile(composeFile, []byte(labeled), 0o600); err != nil {
				return fmt.Errorf("write compose file: %w", err)
			}
		}
	}
	args := []string{"compose", "-f", composeFile, "--project-name", stackName}
	if envFile := filepath.Join(dir, ".env"); fileExists(envFile) {
		args = append(args, "--env-file", envFile)
	}
	args = append(args, "up", "-d")
	_, err = c.run(ctx, args...)
	return err
}
