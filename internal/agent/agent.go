package agent

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/meshd"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/internal/nettroubleshoot"
	"github.com/eghansah/orchestrator/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultPollInterval = 15 * time.Second

// Config holds construction parameters for Agent.
type Config struct {
	NodeID       string
	PollInterval time.Duration
	// Cluster is the agent's only view of cluster state; nil means none.
	Cluster Cluster
	// Observe is given this node's state after every poll, so that a control
	// plane in the same process sees it at once; nil means there is none.
	Observe func(types.ActualWorkloadState)
	// StateUpdates receives a fresh ActualWorkloadState after every poll cycle.
	// Send is non-blocking; slow consumers lose updates.
	StateUpdates chan<- types.ActualWorkloadState
}

// Agent runs on every node. It wraps the nerdctl client, implements NodeServiceServer,
// and polls actual container state on a ticker.
type Agent struct {
	gen.UnimplementedNodeServiceServer

	id           string
	nc           *nerdctl.Client
	cluster      Cluster
	pollInterval time.Duration

	mu        sync.RWMutex
	state     types.ActualWorkloadState // this node, as last polled
	observe   func(types.ActualWorkloadState)
	workloads map[string]types.Workload // workloadID → Workload

	stateUpdates chan<- types.ActualWorkloadState

	// placeLocks serializes placement and removal per workload ID. A deposed
	// leader's late PlaceWorkload can overlap the new leader's retry; run one
	// after the other, the second finds the first's container and, with the
	// same spec hash, leaves it alone.
	placeLocks keyedMutex
	// revisions is the newest revision acted on per workload, including
	// removed ones, so that a late call cannot bring one back. Guarded by mu.
	revisions map[string]uint64
	// assignmentsPath saves workloads and revisions (see assignments.go);
	// empty disables it.
	assignmentsPath string
	saveMu          sync.Mutex
	health          map[string]*healthRecord // by container ID; guarded by mu

	meshStatus func() *meshd.Status // nil when the mesh is disabled
	problems   func() []string      // nil when there is no other source

	logSync func([]types.ActualContainer) // nil when log forwarding is off

	mtls *MTLSManager // nil until SetMTLS

	// Cron execution journal and in-progress runs (see cron.go).
	cronDir  string // <data-dir>/cron; empty disables the journal
	cronMu   sync.Mutex
	cronRuns map[string]*cronRun
	runCron  cronRunner
}

// SetMeshStatus installs the provider of this node's mesh diagnostics,
// included in AnalyzeNetworks reports. Call before serving requests.
func (a *Agent) SetMeshStatus(fn func() *meshd.Status) {
	a.meshStatus = fn
}

// MeshStatus returns this node's mesh diagnostics, or nil when the mesh is off.
func (a *Agent) MeshStatus() *meshd.Status {
	if a.meshStatus == nil {
		return nil
	}
	return a.meshStatus()
}

// SetLogSync installs the log forwarder's view of this node's containers,
// refreshed on every poll. Call before Run.
func (a *Agent) SetLogSync(fn func([]types.ActualContainer)) {
	a.logSync = fn
}

// SetMTLS installs the node's workload mTLS manager. Call before Run.
func (a *Agent) SetMTLS(m *MTLSManager) {
	a.mtls = m
	a.nc.SetProtector(m)
}

func New(nc *nerdctl.Client, cfg Config) *Agent {
	interval := cfg.PollInterval
	if interval == 0 {
		interval = defaultPollInterval
	}
	a := &Agent{
		id:           cfg.NodeID,
		nc:           nc,
		cluster:      cfg.Cluster,
		pollInterval: interval,
		observe:      cfg.Observe,
		workloads:    make(map[string]types.Workload),
		revisions:    make(map[string]uint64),
		stateUpdates: cfg.StateUpdates,
	}
	if nc != nil {
		a.cronDir = filepath.Join(nc.DataDir(), "cron")
		a.runCron = nc.RunCronJob
		a.assignmentsPath = filepath.Join(nc.DataDir(), "agent", "assignments.json")
		a.loadAssignments()
	}
	return a
}

// Run starts the polling loop. It blocks until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	ticker := time.NewTicker(a.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := a.poll(ctx); err != nil {
				slog.Error("agent poll failed", "node", a.id, "err", err)
			}
		}
	}
}

func (a *Agent) poll(ctx context.Context) error {
	containers, err := a.nc.ListContainers(ctx)
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}

	if a.mtls != nil {
		a.mtls.Annotate(containers)
	}
	a.checkHealth(ctx, containers)

	if a.logSync != nil {
		// Proxy logs carry the verified identities and authorization outcomes.
		logged := slices.Clone(containers)
		for _, p := range a.nc.Proxies() {
			c := p.Container
			c.WorkloadID = p.WorkloadID
			logged = append(logged, c)
		}
		a.logSync(logged)
	}

	var stacks []types.ActualStack
	owned := a.ownedStacks(containers)
	for _, id := range slices.Sorted(maps.Keys(owned)) {
		name := owned[id]
		svcs, err := a.nc.ComposePS(ctx, name)
		if err != nil {
			slog.Warn("compose ps failed", "stack", name, "err", err)
			continue
		}
		for i := range svcs {
			svcs[i].WorkloadID = id
		}
		stacks = append(stacks, types.ActualStack{
			WorkloadID: id,
			Name:       name,
			Services:   svcs,
		})
	}

	stats, _ := a.nc.Stats(ctx)
	// Match container stats to workload IDs using the containers list.
	containerToWorkload := make(map[string]string, len(containers))
	for _, c := range containers {
		containerToWorkload[c.ContainerID] = c.WorkloadID
	}
	for i := range stats {
		stats[i].WorkloadID = containerToWorkload[stats[i].ContainerID]
	}

	newState := types.ActualWorkloadState{
		NodeID:         a.id,
		Containers:     containers,
		Stacks:         stacks,
		Metrics:        nerdctl.CollectNodeMetrics(a.nc.DataDir()),
		ContainerStats: stats,
		ReportedAt:     time.Now(),
		Problems:       a.nodeProblems(),
	}

	a.mu.Lock()
	a.state = newState
	a.mu.Unlock()

	if a.observe != nil {
		a.observe(newState)
	}

	a.pruneCronJournal()

	if a.stateUpdates != nil {
		select {
		case a.stateUpdates <- newState:
		default:
		}
	}
	return nil
}

// ownedStacks returns the stacks this node reports, as workload ID → stack
// name. Ownership is the union of placements cached in memory, stacks
// assigned to this node in cluster state, and compose projects found
// on runtime containers carrying the orchestrator workload label. The latter
// two survive an agent restart, so a surviving stack keeps being reported
// without waiting for the leader.
func (a *Agent) ownedStacks(containers []types.ActualContainer) map[string]string {
	owned := make(map[string]string)
	for _, c := range containers {
		if c.ComposeProject != "" && c.WorkloadID != "" {
			owned[c.WorkloadID] = c.ComposeProject
		}
	}
	if a.cluster != nil {
		maps.Copy(owned, a.cluster.AssignedStacks(a.id))
	}
	a.mu.RLock()
	for id, wl := range a.workloads {
		if wl.Kind == types.KindStack && wl.Stack != nil {
			owned[id] = wl.Stack.Name
		}
	}
	a.mu.RUnlock()
	return owned
}

// ContainerLogs returns the last tail lines of logs for the named container.
func (a *Agent) ContainerLogs(ctx context.Context, name string, tail int) (string, error) {
	return a.nc.ContainerLogs(ctx, name, tail)
}

// InspectContainer returns full runtime details for the named container.
func (a *Agent) InspectContainer(ctx context.Context, name string) (*nerdctl.ContainerInspectResult, error) {
	return a.nc.InspectContainer(ctx, name)
}

// ComposeFileContents returns the materialized docker-compose.yml for stackName.
func (a *Agent) ComposeFileContents(stackName string) (string, error) {
	return a.nc.ComposeFileContents(stackName)
}

// RestartContainer restarts the named container.
func (a *Agent) RestartContainer(ctx context.Context, name string) error {
	return a.nc.RestartContainer(ctx, name)
}

// StartContainer starts a stopped container.
func (a *Agent) StartContainer(ctx context.Context, name string) error {
	return a.nc.StartContainer(ctx, name)
}

// StopContainer stops a running container.
func (a *Agent) StopContainer(ctx context.Context, name string) error {
	return a.nc.StopContainer(ctx, name)
}

// ListNetworks returns all networks visible to nerdctl on this node.
func (a *Agent) ListNetworks(ctx context.Context) ([]nerdctl.NetworkInfo, error) {
	return a.nc.ListNetworks(ctx)
}

// InspectNetwork returns full details for a single network by name.
func (a *Agent) InspectNetwork(ctx context.Context, name string) (*nerdctl.NetworkDetail, error) {
	return a.nc.InspectNetwork(ctx, name)
}

// ListVolumes returns all named volumes visible to nerdctl on this node.
func (a *Agent) ListVolumes(ctx context.Context) ([]nerdctl.VolumeInfo, error) {
	return a.nc.ListVolumes(ctx)
}

// InspectVolume returns full details for a single volume by name.
func (a *Agent) InspectVolume(ctx context.Context, name string) (*nerdctl.VolumeDetail, error) {
	return a.nc.InspectVolume(ctx, name)
}

// StrandedVolumes lists named volumes with data under another data root.
func (a *Agent) StrandedVolumes() ([]nerdctl.VolumeCopies, error) { return a.nc.StrandedVolumes() }

// SetProblems adds another source of faults to report with this node's state.
func (a *Agent) SetProblems(fn func() []string) { a.problems = fn }

func (a *Agent) nodeProblems() []string {
	var out []string
	if a.problems != nil {
		out = a.problems()
	}
	stranded, err := a.nc.StrandedVolumes()
	if err != nil {
		slog.Warn("cannot check the nerdctl data roots", "err", err)
	}
	for _, v := range stranded {
		if v.Missing {
			out = append(out, fmt.Sprintf("volume %s has its data in an old nerdctl data root (%s); see ctl doctor", v.Name, v.Others[0]))
		}
	}
	return out
}

// AnalyzeNetworks enumerates this node's nerdctl networks and flags any
// whose subnet collides with a real host interface.
func (a *Agent) AnalyzeNetworks(ctx context.Context) (*nettroubleshoot.Report, error) {
	report, err := nettroubleshoot.Analyze(ctx, a.nc)
	if err == nil {
		report.Proxy = nettroubleshoot.ReadProxyListeners(a.nc.DataDir(), time.Now())
		report.Resolvers = a.resolverReport(ctx)
	}
	if err == nil && a.meshStatus != nil {
		report.Mesh = a.meshStatus()
		report.Mesh.NeedsRecreation = needsRecreation(a.State().Containers)
	}
	return report, err
}

// resolverReport checks the managed containers' resolver order, or returns
// nil if it cannot be read.
func (a *Agent) resolverReport(ctx context.Context) *nettroubleshoot.ResolverReport {
	containers, err := a.nc.ContainerResolvers(ctx)
	if err != nil {
		slog.Warn("network troubleshoot: cannot read container resolvers", "err", err)
		return nil
	}
	ip, port := a.nc.ResolverExpectation()
	return nettroubleshoot.AnalyzeResolvers(ip, port, containers)
}

// needsRecreation names running managed containers that mesh discovery
// cannot publish until they are recreated: compose services predating the
// workload identity label, and containers started without a mesh address.
func needsRecreation(containers []types.ActualContainer) []string {
	var out []string
	for _, c := range containers {
		if !strings.HasPrefix(strings.ToLower(c.Status), "up") {
			continue
		}
		switch {
		case c.ComposeProject != "" && c.WorkloadID == "":
			out = append(out, fmt.Sprintf("%s (compose project %s: no workload identity label)", c.Name, c.ComposeProject))
		case c.WorkloadID != "" && c.MeshIP == "":
			out = append(out, c.Name+" (no mesh address)")
		}
	}
	sort.Strings(out)
	return out
}

// TestNetworkConnectivity runs the nettest probe image (pulled from image,
// the node's local registry reference) once per entry in networkCombos,
// TCP-dialing target from inside each.
func (a *Agent) TestNetworkConnectivity(ctx context.Context, image, target string, networkCombos [][]string, dialTimeout time.Duration) ([]nettroubleshoot.ConnResult, error) {
	return nettroubleshoot.TestConnectivity(ctx, a.nc, image, target, networkCombos, dialTimeout)
}

// State returns this node's last observed actual state.
func (a *Agent) State() types.ActualWorkloadState {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.state
}

// ── NodeServiceServer implementation ─────────────────────────────────────────

func (a *Agent) Heartbeat(_ context.Context, _ *gen.HeartbeatRequest) (*gen.HeartbeatResponse, error) {
	return &gen.HeartbeatResponse{}, nil
}

// SetFetcherImage sets the image that runs secret-fetcher on this node.
func (a *Agent) SetFetcherImage(image string) { a.nc.SetFetcherImage(image) }

// PrepareWorkload pulls images and checks this node can deliver a workload's
// declared secrets, before the leader mints one-time credentials.
func (a *Agent) PrepareWorkload(ctx context.Context, req *gen.PrepareWorkloadRequest) (*gen.PrepareWorkloadResponse, error) {
	if req.Workload == nil {
		return nil, status.Error(codes.InvalidArgument, "workload is required")
	}
	wl := types.WorkloadFromProto(req.Workload)
	if wl.Container == nil && wl.Stack == nil {
		return nil, status.Error(codes.InvalidArgument, "workload has no spec")
	}
	ctx = nerdctl.WithRegistryLogins(ctx, wl.RegistryLogins)
	var registryCABundle string
	if a.cluster != nil {
		registryCABundle = a.cluster.RegistryCABundle()
	}
	var err error
	if wl.Container != nil {
		err = a.nc.PrepareSecrets(ctx, *wl.Container, registryCABundle)
	} else {
		err = a.nc.PrepareStackSecrets(ctx, *wl.Stack, registryCABundle)
	}
	if err != nil {
		return &gen.PrepareWorkloadResponse{Reason: err.Error()}, nil
	}
	return &gen.PrepareWorkloadResponse{Accepted: true}, nil
}

func (a *Agent) PlaceWorkload(ctx context.Context, req *gen.PlaceWorkloadRequest) (*gen.PlaceWorkloadResponse, error) {
	if req.Workload == nil {
		return nil, status.Error(codes.InvalidArgument, "workload is required")
	}
	wl := types.WorkloadFromProto(req.Workload)
	ctx = nerdctl.WithRegistryLogins(ctx, wl.RegistryLogins)
	wl.RegistryLogins = nil // used for the pull; not kept in memory with the workload
	unlock := a.placeLocks.lock(wl.ID)
	defer unlock()
	if reason := a.admitRevision(wl.ID, wl.Revision); reason != "" {
		return &gen.PlaceWorkloadResponse{Reason: reason}, nil
	}

	var registryCABundle string
	if a.cluster != nil {
		registryCABundle = a.cluster.RegistryCABundle()
	}

	var runErr error
	switch wl.Kind {
	case types.KindContainer:
		if wl.Container == nil {
			return nil, status.Error(codes.InvalidArgument, "container spec is required")
		}
		runErr = a.nc.RunContainerWithSecrets(ctx, wl.ID, wl.SpecHash, *wl.Container, wl.PortAllocations, registryCABundle, wl.ResolvedSecretFiles, wl.SecretFetch)
	case types.KindStack:
		if wl.Stack == nil {
			return nil, status.Error(codes.InvalidArgument, "stack spec is required")
		}
		runErr = a.nc.ComposeUpWithSecrets(ctx, wl.ID, wl.SpecHash, *wl.Stack, wl.PortAllocations, registryCABundle, wl.ResolvedSecretFiles, wl.SecretFetch)
	default:
		return nil, status.Error(codes.InvalidArgument, "unknown workload kind")
	}

	if runErr != nil {
		return &gen.PlaceWorkloadResponse{Accepted: false, Reason: runErr.Error()}, nil
	}

	wl.SecretFetch = nil // spent; do not keep credentials in memory
	a.mu.Lock()
	a.workloads[wl.ID] = wl
	a.mu.Unlock()
	a.saveAssignments()

	return &gen.PlaceWorkloadResponse{Accepted: true}, nil
}

func (a *Agent) RemoveWorkload(ctx context.Context, req *gen.RemoveWorkloadRequest) (*gen.RemoveWorkloadResponse, error) {
	if req.WorkloadId == "" {
		return nil, status.Error(codes.InvalidArgument, "workload_id is required")
	}

	unlock := a.placeLocks.lock(req.WorkloadId)
	defer unlock()
	if reason := a.admitRevision(req.WorkloadId, req.Revision); reason != "" {
		return &gen.RemoveWorkloadResponse{Reason: reason}, nil
	}

	// The map is only a cache: it is lost when the agent restarts while the
	// runtime workload survives, so it supplies names when present but
	// removal always goes through the idempotent, label-based paths. A retry
	// after a partial teardown then succeeds instead of failing on "no such
	// container".
	name, isStack := req.WorkloadName, req.IsStack
	a.mu.Lock()
	if wl, ok := a.workloads[req.WorkloadId]; ok {
		name, isStack = wl.Name(), wl.Kind == types.KindStack
	}
	a.mu.Unlock()

	var opts []nerdctl.RemoveOption
	if req.KeepVolumes {
		opts = append(opts, nerdctl.KeepVolumes())
	}
	var removeErr error
	if isStack {
		if name == "" {
			return nil, status.Error(codes.InvalidArgument, "workload_name is required for stack removal")
		}
		removeErr = a.nc.ComposeDown(ctx, name, opts...)
	} else {
		removeErr = a.nc.RemoveContainerByWorkloadID(ctx, req.WorkloadId, name, opts...)
	}
	if removeErr != nil {
		return &gen.RemoveWorkloadResponse{Accepted: false, Reason: removeErr.Error()}, nil
	}
	a.mu.Lock()
	delete(a.workloads, req.WorkloadId)
	a.mu.Unlock()
	a.saveAssignments()
	return &gen.RemoveWorkloadResponse{Accepted: true}, nil
}

// admitRevision returns why a call for this revision of a workload is stale, or
// "" after noting it. The newest revision comes from earlier calls and from
// this node's copy of the cluster state, which also covers a restarted agent.
// Calls without a revision (from an older leader) are not checked.
func (a *Agent) admitRevision(id string, revision uint64) string {
	if revision == 0 {
		return ""
	}
	var stored uint64
	if a.cluster != nil {
		wl, _ := a.cluster.Workload(id)
		stored = wl.Revision
	}
	a.mu.Lock()
	if newest := max(stored, a.revisions[id]); revision < newest {
		a.mu.Unlock()
		return fmt.Sprintf("stale request: revision %d, this node has seen %d", revision, newest)
	}
	if a.revisions == nil {
		a.revisions = make(map[string]uint64)
	}
	changed := a.revisions[id] != revision
	a.revisions[id] = revision
	a.mu.Unlock()
	if changed {
		a.saveAssignments()
	}
	return ""
}

// keyedMutex is a set of mutexes keyed by string, each freed once unused.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	sync.Mutex
	refs int
}

// lock acquires key's mutex and returns the function that releases it.
func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedLock)
	}
	l := k.locks[key]
	if l == nil {
		l = &keyedLock{}
		k.locks[key] = l
	}
	l.refs++
	k.mu.Unlock()

	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}
