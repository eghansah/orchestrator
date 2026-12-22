package control

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

// fakeNode records placements and removals. It accepts everything unless
// failRemove is set, in which case removals are rejected.
type fakeNode struct {
	gen.UnimplementedNodeServiceServer
	id         string
	mu         sync.Mutex
	placed     []string
	restarted  []string
	logins     [][]*gen.RegistryLogin // registry logins sent with each placement
	removed    []string
	removeKeep []bool // KeepVolumes of every removal attempt, failed ones included
	failRemove bool
	onPlace    func()                     // runs during a placement, like a slow image pull
	reject     string                     // if set, placements are refused with this reason
	rejectFn   func(*gen.Workload) string // if set and it returns a reason, that placement is refused

	logsReqs []*gen.GetContainerLogsRequest // every GetContainerLogs request, in order
	logs     []*gen.NodeContainerLogs       // what GetContainerLogs answers
	logsErr  error                          // if set, GetContainerLogs fails with it

	cron     map[string]*gen.GetCronFiringResponse // GetCronFiring answers; absent = unknown
	executed []string                              // ExecuteCronFiring firing IDs
}

func (n *fakeNode) GetCronFiring(_ context.Context, req *gen.GetCronFiringRequest) (*gen.GetCronFiringResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if res, ok := n.cron[req.FiringId]; ok {
		return res, nil
	}
	return &gen.GetCronFiringResponse{State: gen.CronFiringRunState_CRON_RUN_UNKNOWN}, nil
}

func (n *fakeNode) RestartWorkload(_ context.Context, req *gen.RestartWorkloadRequest) (*gen.RestartWorkloadResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.restarted = append(n.restarted, req.WorkloadId)
	return &gen.RestartWorkloadResponse{Accepted: true}, nil
}

// ExecuteCronFiring returns the journaled result when one is set, and
// otherwise succeeds with exit code 0.
func (n *fakeNode) ExecuteCronFiring(_ context.Context, req *gen.ExecuteCronFiringRequest) (*gen.ExecuteCronFiringResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.executed = append(n.executed, req.FiringId)
	if res, ok := n.cron[req.FiringId]; ok && res.Result != nil {
		return res.Result, nil
	}
	return &gen.ExecuteCronFiringResponse{Accepted: true}, nil
}

func (n *fakeNode) executions() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.executed...)
}

func (n *fakeNode) PlaceWorkload(_ context.Context, req *gen.PlaceWorkloadRequest) (*gen.PlaceWorkloadResponse, error) {
	n.mu.Lock()
	n.placed = append(n.placed, req.Workload.Id)
	n.logins = append(n.logins, req.Workload.RegistryLogins)
	onPlace, reject, rejectFn := n.onPlace, n.reject, n.rejectFn
	n.onPlace = nil
	n.mu.Unlock()
	if rejectFn != nil && reject == "" {
		reject = rejectFn(req.Workload)
	}
	if reject != "" {
		return &gen.PlaceWorkloadResponse{Reason: reject}, nil
	}
	if onPlace != nil {
		onPlace()
	}
	return &gen.PlaceWorkloadResponse{Accepted: true}, nil
}

func (n *fakeNode) RemoveWorkload(_ context.Context, req *gen.RemoveWorkloadRequest) (*gen.RemoveWorkloadResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.removeKeep = append(n.removeKeep, req.KeepVolumes)
	if n.failRemove {
		return &gen.RemoveWorkloadResponse{Accepted: false, Reason: "compose down: boom"}, nil
	}
	n.removed = append(n.removed, req.WorkloadId)
	return &gen.RemoveWorkloadResponse{Accepted: true}, nil
}

func (n *fakeNode) setFailRemove(fail bool) {
	n.mu.Lock()
	n.failRemove = fail
	n.mu.Unlock()
}

func (n *fakeNode) removalKeeps() []bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]bool(nil), n.removeKeep...)
}

func (n *fakeNode) placements() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.placed...)
}

type noActual struct{}

func (noActual) AllStates() map[string]types.ActualWorkloadState { return nil }

type cluster struct {
	t     *testing.T
	peer  *internraft.Peer
	ctrl  *Server
	rec   *Reconciler
	nodes map[string]*fakeNode
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatalf("start raft: %v", err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	cert, err := tlsutil.LoadOrCreate(t.TempDir(), "leader")
	if err != nil {
		t.Fatal(err)
	}
	ctrl := New(peer, "leader", "", cert, nil, t.TempDir(), "")
	return &cluster{t: t, peer: peer, ctrl: ctrl, rec: NewReconciler(ctrl, noActual{}), nodes: map[string]*fakeNode{}}
}

func (c *cluster) addNode(id string) *fakeNode {
	c.t.Helper()
	cert, err := tlsutil.LoadOrCreate(c.t.TempDir(), id)
	if err != nil {
		c.t.Fatal(err)
	}
	node := &fakeNode{id: id}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsutil.ServerTLSConfig(cert))))
	gen.RegisterNodeServiceServer(srv, node)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		c.t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	c.t.Cleanup(srv.Stop)
	c.setNode(types.Node{ID: id, Address: lis.Addr().String(), Status: types.NodeHealthy, TLSCert: tlsutil.CertDER(cert)})
	c.nodes[id] = node
	return node
}

func (c *cluster) setNode(n types.Node) {
	c.t.Helper()
	if err := c.peer.RegisterNode(n); err != nil {
		c.t.Fatalf("register node %s: %v", n.ID, err)
	}
}

func (c *cluster) submitReplicated(id, name string, n int) {
	c.t.Helper()
	wl := types.Workload{ID: id, Kind: types.KindContainer, Phase: types.PhasePending,
		Container: &types.ContainerSpec{Name: name, Image: "nginx", Replicas: n,
			Ports: []types.PortMapping{{ContainerPort: 80, Protocol: "tcp"}}}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		c.t.Fatalf("submit: %v", err)
	}
}

// converge runs enough cycles for creation then placement of children.
func (c *cluster) converge() {
	for range 3 {
		c.rec.reconcile(context.Background())
	}
}

func (c *cluster) children(parentID string) map[string]types.Workload {
	state := c.peer.State()
	return replicaChildren(state, state.Workloads[parentID])
}

func (c *cluster) totalPlacements() int {
	n := 0
	for _, node := range c.nodes {
		n += len(node.placements())
	}
	return n
}

func TestReplicasSpreadAcrossDistinctNodes(t *testing.T) {
	c := newCluster(t)
	for i := range 3 {
		c.addNode(fmt.Sprintf("n%d", i))
	}
	c.submitReplicated("p", "web", 3)
	c.converge()

	children := c.children("p")
	if len(children) != 3 {
		t.Fatalf("children = %d, want 3", len(children))
	}
	nodes := map[string]bool{}
	ports := map[uint32]bool{}
	parentPorts := c.peer.State().Workloads["p"].PortAllocations
	for id, ch := range children {
		if ch.Phase != types.PhaseRunning {
			t.Errorf("%s phase = %v, want running", id, ch.Phase)
		}
		if nodes[ch.NodeID] {
			t.Errorf("two replicas on node %s", ch.NodeID)
		}
		nodes[ch.NodeID] = true
		placedOn := c.nodes[ch.NodeID].placements()
		if len(placedOn) != 1 || placedOn[0] != id {
			t.Errorf("%s assigned to %s but that node received %v", id, ch.NodeID, placedOn)
		}
		if len(ch.PortAllocations) != 1 {
			t.Fatalf("%s port allocations = %v", id, ch.PortAllocations)
		}
		p := ch.PortAllocations[0].AllocatedPort
		if ports[p] || (len(parentPorts) > 0 && parentPorts[0].AllocatedPort == p) {
			t.Errorf("%s reuses allocated port %d", id, p)
		}
		ports[p] = true
	}
	if got := c.peer.State().Workloads["p"].Phase; got != types.PhaseRunning {
		t.Errorf("parent phase = %v, want running", got)
	}
}

func TestReplicasConvergeWhenCapacityArrives(t *testing.T) {
	c := newCluster(t)
	c.addNode("n0")
	c.addNode("n1")
	// With a volume, each replica needs a node of its own.
	if err := c.peer.ApplyWorkload(types.Workload{ID: "p", Kind: types.KindContainer, Phase: types.PhasePending,
		Container: &types.ContainerSpec{Name: "web", Image: "nginx", Replicas: 3,
			Volumes: []types.VolumeMount{{Source: "data", Target: "/data"}}}}); err != nil {
		t.Fatal(err)
	}
	c.converge()

	if got := len(c.children("p")); got != 2 {
		t.Fatalf("children with 2 nodes = %d, want 2", got)
	}
	if got := c.peer.State().Workloads["p"].Phase; got == types.PhaseRunning {
		t.Fatal("parent reported running with 2 of 3 replicas")
	}

	c.addNode("n2")
	c.converge()
	children := c.children("p")
	if len(children) != 3 {
		t.Fatalf("children after adding a node = %d, want 3", len(children))
	}
	if ch := children["p-r2"]; ch.NodeID != "n2" || ch.Phase != types.PhaseRunning {
		t.Errorf("new replica = node %q phase %v, want n2 running", ch.NodeID, ch.Phase)
	}
	if got := c.peer.State().Workloads["p"].Phase; got != types.PhaseRunning {
		t.Errorf("parent phase = %v, want running", got)
	}
}

func TestReplicasShareNodesAfterSpreading(t *testing.T) {
	c := newCluster(t)
	c.addNode("a")
	c.addNode("b")
	c.submitReplicated("p", "web", 5)
	c.converge()

	perNode := map[string]int{}
	for _, ch := range c.children("p") {
		perNode[ch.NodeID]++
	}
	if perNode["a"]+perNode["b"] != 5 || min(perNode["a"], perNode["b"]) != 2 {
		t.Fatalf("replicas per node: %v; want them spread 3 and 2", perNode)
	}
}

func TestWhatCannotShareANode(t *testing.T) {
	stack := func(yaml string) types.Workload {
		return types.Workload{Kind: types.KindStack, Stack: &types.ComposeStackSpec{ComposeYAML: yaml}}
	}
	for yaml, want := range map[string]bool{
		"services: {a: {image: x}}":                        true,
		"services: {a: {image: x, container_name: fixed}}": false,
		"services: {a: {image: x, network_mode: host}}":    false,
		"services: {a: {image: x, volumes: ['d:/d']}}":     false,
	} {
		if got := canShare(stack(yaml)); got != want {
			t.Errorf("%s: canShare = %v", yaml, got)
		}
	}
}

func TestReplicaReconcileIsIdempotent(t *testing.T) {
	c := newCluster(t)
	for i := range 3 {
		c.addNode(fmt.Sprintf("n%d", i))
	}
	c.submitReplicated("p", "web", 3)
	c.converge()
	before := c.peer.State().Clone()
	placements := c.totalPlacements()

	c.converge()
	if got := c.totalPlacements(); got != placements {
		t.Errorf("extra cycles placed %d more workloads", got-placements)
	}
	after := c.peer.State()
	for id, wl := range before.Workloads {
		a := after.Workloads[id]
		if a.NodeID != wl.NodeID || a.Phase != wl.Phase || fmt.Sprint(a.PortAllocations) != fmt.Sprint(wl.PortAllocations) {
			t.Errorf("%s changed across idle cycles: %+v -> %+v", id, wl, a)
		}
	}
}

func TestFailedReplicaReplacedWithoutDoublingUp(t *testing.T) {
	c := newCluster(t)
	for i := range 4 {
		c.addNode(fmt.Sprintf("n%d", i))
	}
	c.submitReplicated("p", "web", 3)
	c.converge()

	// A failed child on a healthy node goes back to the same node.
	ch := c.children("p")["p-r0"]
	home := ch.NodeID
	ch.Phase = types.PhaseFailed
	if err := c.peer.ApplyWorkload(ch); err != nil {
		t.Fatal(err)
	}
	c.converge()
	if got := c.children("p")["p-r0"]; got.NodeID != home || got.Phase != types.PhaseRunning {
		t.Errorf("failed replica on healthy node: node %q phase %v, want %q running", got.NodeID, got.Phase, home)
	}

	// A failed child whose node is unhealthy moves to the one free node, even
	// though that node is now the busiest: spreading beats load balancing.
	free := ""
	used := map[string]bool{}
	for _, sib := range c.children("p") {
		used[sib.NodeID] = true
	}
	for id := range c.nodes {
		if !used[id] {
			free = id
		}
	}
	for i := range 2 {
		busy := types.Workload{ID: fmt.Sprintf("busy%d", i), Kind: types.KindContainer, Phase: types.PhaseStopped, NodeID: free,
			Container: &types.ContainerSpec{Name: fmt.Sprintf("busy%d", i), Image: "x"}}
		if err := c.peer.ApplyWorkload(busy); err != nil {
			t.Fatal(err)
		}
	}
	ch = c.children("p")["p-r1"]
	n := c.peer.State().Nodes[ch.NodeID]
	n.Status = types.NodeDraining
	c.setNode(n)
	ch.Phase = types.PhaseFailed
	if err := c.peer.ApplyWorkload(ch); err != nil {
		t.Fatal(err)
	}
	c.converge()
	got := c.children("p")["p-r1"]
	for id, sib := range c.children("p") {
		if id != "p-r1" && sib.NodeID == got.NodeID {
			t.Errorf("p-r1 re-placed onto %s, already used by %s", got.NodeID, id)
		}
	}
	if got.NodeID != free || got.Phase != types.PhaseRunning {
		t.Errorf("p-r1 = node %q phase %v, want %q running", got.NodeID, got.Phase, free)
	}
}

func TestReplicaScaleDownAndParentRemoval(t *testing.T) {
	c := newCluster(t)
	for i := range 3 {
		c.addNode(fmt.Sprintf("n%d", i))
	}
	c.submitReplicated("p", "web", 3)
	c.converge()

	parent := c.peer.State().Clone().Workloads["p"]
	parent.Container.Replicas = 2
	if err := c.peer.ApplyWorkload(parent); err != nil {
		t.Fatal(err)
	}
	surplusNode := c.children("p")["p-r2"].NodeID
	c.converge()
	if _, ok := c.children("p")["p-r2"]; ok {
		t.Fatal("surplus replica p-r2 still present after scale-down")
	}
	if removed := c.nodes[surplusNode].removed; len(removed) != 1 || removed[0] != "p-r2" {
		t.Errorf("node %s removals = %v, want [p-r2]", surplusNode, removed)
	}

	resp, err := c.ctrl.RemoveWorkload(context.Background(), &gen.RemoveWorkloadRequest{WorkloadId: "p"})
	if err != nil || !resp.Accepted {
		t.Fatalf("remove parent: %v %v", resp, err)
	}
	for id := range c.peer.State().Workloads {
		t.Errorf("workload %s survived parent removal", id)
	}
}

func TestReplicaUpdateRollsOneChildAtATime(t *testing.T) {
	c := newCluster(t)
	for i := range 3 {
		c.addNode(fmt.Sprintf("n%d", i))
	}
	c.submitReplicated("p", "web", 3)
	c.converge()
	reports := &reportedReplicas{peer: c.peer, omitImage: "nginx:v2"}
	c.rec.actual = reports

	parent := c.peer.State().Clone().Workloads["p"]
	parent.Container.Image = "nginx:v2"
	parent.Phase = types.PhasePending
	if err := c.peer.ApplyWorkload(parent); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		c.rec.reconcile(context.Background())
	}
	initialRemovals := 0
	for _, node := range c.nodes {
		initialRemovals += len(node.removed)
	}
	if initialRemovals != 1 {
		t.Fatalf("removed %d replicas before the new image was reported healthy; want 1", initialRemovals)
	}
	reports.omitImage = ""

	removed := initialRemovals
	for cycle := range 12 {
		before := c.children("p")
		allRunning := len(before) == 3
		for _, child := range before {
			allRunning = allRunning && child.Phase == types.PhaseRunning
		}
		c.rec.reconcile(context.Background())
		after := c.children("p")
		removedNow := 0
		updated := 0
		for _, node := range c.nodes {
			removedNow += len(node.removed)
		}
		if removedNow-removed > 1 {
			t.Fatalf("cycle %d removed %d replicas", cycle, removedNow-removed)
		}
		if removedNow > removed && !allRunning {
			t.Fatalf("cycle %d removed another replica before its replacement was running", cycle)
		}
		removed = removedNow
		for _, child := range after {
			if child.Container.Image == "nginx:v2" && child.Phase == types.PhaseRunning {
				updated++
			}
		}
		if updated == 3 {
			if removed != 3 || c.peer.State().Workloads["p"].Phase != types.PhaseRunning {
				c.rec.reconcile(context.Background())
			}
			if removed != 3 || c.peer.State().Workloads["p"].Phase != types.PhaseRunning {
				t.Fatalf("rollout ended with %d removals and parent phase %v", removed, c.peer.State().Workloads["p"].Phase)
			}
			return
		}
	}
	t.Fatal("replicas did not finish rolling to the new image")
}

func TestRedeployReplacesUnchangedReplicasOneAtATime(t *testing.T) {
	c := newCluster(t)
	for i := range 3 {
		c.addNode(fmt.Sprintf("n%d", i))
	}
	c.submitReplicated("p", "web", 3)
	c.converge()
	c.rec.actual = &reportedReplicas{peer: c.peer}
	removals := func() (n int) {
		for _, node := range c.nodes {
			n += len(node.removed)
		}
		return n
	}

	parent := c.peer.State().Clone().Workloads["p"]
	parent.Rollout++
	parent.Phase = types.PhasePending
	if err := c.peer.ApplyWorkload(parent); err != nil {
		t.Fatal(err)
	}
	for cycle := range 20 {
		before := removals()
		c.rec.reconcile(context.Background())
		if removals()-before > 1 {
			t.Fatalf("cycle %d removed %d replicas at once", cycle, removals()-before)
		}
	}
	if got := removals(); got != 3 {
		t.Fatalf("removed %d replicas, want each of the 3 exactly once", got)
	}
	for id, child := range c.children("p") {
		if child.Rollout != 1 || child.Phase != types.PhaseRunning {
			t.Errorf("%s: rollout %d, phase %v", id, child.Rollout, child.Phase)
		}
	}
	if phase := c.peer.State().Workloads["p"].Phase; phase != types.PhaseRunning {
		t.Errorf("parent phase %v", phase)
	}
}

func TestStackReplicaUpdateConverges(t *testing.T) {
	c := newCluster(t)
	c.addNode("n0")
	c.addNode("n1")
	oldYAML := "services:\n  api:\n    image: nginx:v1\n"
	newYAML := "services:\n  api:\n    image: nginx:v2\n"
	parent := types.Workload{ID: "stack", Kind: types.KindStack, Phase: types.PhasePending,
		Stack: &types.ComposeStackSpec{Name: "shop", ComposeYAML: oldYAML, Replicas: 2}}
	if err := c.peer.ApplyWorkload(parent); err != nil {
		t.Fatal(err)
	}
	c.converge()
	c.rec.actual = &reportedReplicas{peer: c.peer}
	parent = c.peer.State().Clone().Workloads["stack"]
	parent.Stack.ComposeYAML = newYAML
	parent.Phase = types.PhasePending
	if err := c.peer.ApplyWorkload(parent); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		c.rec.reconcile(context.Background())
	}
	for _, child := range c.children("stack") {
		if child.Stack.ComposeYAML != newYAML || child.Phase != types.PhaseRunning {
			t.Fatalf("stack replica did not update: %+v", child)
		}
	}
}

type reportedReplicas struct {
	peer      *internraft.Peer
	omitImage string
}

func (r reportedReplicas) AllStates() map[string]types.ActualWorkloadState {
	states := make(map[string]types.ActualWorkloadState)
	for _, wl := range r.peer.State().Workloads {
		if wl.GroupName == "" || wl.NodeID == "" || wl.Phase != types.PhaseRunning {
			continue
		}
		if wl.Container != nil && wl.Container.Image == r.omitImage {
			continue
		}
		node := states[wl.NodeID]
		node.NodeID = wl.NodeID
		node.ReportedAt = time.Now()
		if wl.Kind == types.KindStack {
			node.Stacks = append(node.Stacks, types.ActualStack{WorkloadID: wl.ID, Name: wl.Name(), Services: []types.ActualContainer{{
				WorkloadID: wl.ID, ComposeService: "api", State: types.StateRunning,
			}}})
		} else {
			node.Containers = append(node.Containers, types.ActualContainer{
				WorkloadID: wl.ID, Name: wl.Name(), State: types.StateRunning,
			})
		}
		states[wl.NodeID] = node
	}
	return states
}

func TestPickNodePrefersLeastLoaded(t *testing.T) {
	c := newCluster(t)
	c.addNode("a")
	c.addNode("b")
	if err := c.peer.ApplyWorkload(types.Workload{ID: "w", Kind: types.KindContainer, NodeID: "a",
		Container: &types.ContainerSpec{Name: "w", Image: "x"}}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if id, _, _, err := c.ctrl.pickNode(); err != nil || id != "b" {
			t.Fatalf("pickNode = %q, %v; want b (fewer workloads)", id, err)
		}
	}
}
