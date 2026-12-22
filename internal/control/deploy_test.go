package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

type deployCluster struct {
	*cluster
	dep *Deployer
}

func newDeployCluster(t *testing.T, nodes ...string) (*deployCluster, []*fakeNode) {
	t.Helper()
	c := appCluster(t)
	c.ctrl.minRunning = 0
	var fakes []*fakeNode
	for _, id := range nodes {
		fakes = append(fakes, c.addNode(id))
	}
	c.upgraded()
	report := &fakeReports{peer: c.peer, broken: map[string]bool{}, silent: map[string]bool{}}
	c.rec.actual = report
	return &deployCluster{c, NewDeployer(c.ctrl, report)}, fakes
}

// fakeReports reports every node, and every running workload on it. broken
// and silent stand in for an app that fails its health check and a node that
// says nothing.
type fakeReports struct {
	peer   *internraft.Peer
	broken map[string]bool // images that fail their health check
	silent map[string]bool // nodes
}

func (f *fakeReports) AllStates() map[string]types.ActualWorkloadState {
	states := map[string]types.ActualWorkloadState{}
	for id := range f.peer.State().Nodes {
		if !f.silent[id] {
			states[id] = types.ActualWorkloadState{NodeID: id, ReportedAt: time.Now()}
		}
	}
	for _, wl := range f.peer.State().Workloads {
		node, ok := states[wl.NodeID]
		if !ok || wl.Phase != types.PhaseRunning || wl.Container == nil {
			continue
		}
		c := types.ActualContainer{WorkloadID: wl.ID, Name: wl.Name(), State: types.StateRunning,
			Release: wl.Container.Labels[types.LabelRelease]}
		if wl.Container.Labels[types.LabelHealth] != "" {
			c.Health = types.Healthy
			image, _, _ := strings.Cut(wl.Container.Image, "@")
			if f.broken[image] {
				c.Health, c.HealthDetail = types.Unhealthy, "health check GET /up returned 500"
			}
		}
		node.Containers = append(node.Containers, c)
		states[wl.NodeID] = node
	}
	return states
}

func (c *deployCluster) deploy(image string, replicas uint32) uint32 {
	c.t.Helper()
	r, err := c.ctrl.Deploy(context.Background(), &gen.DeployRequest{Manifest: &gen.AppManifest{
		Name: "shop", Image: image, Port: 8080, Replicas: replicas, Env: map[string]string{"B": "2", "A": "1"}}})
	if err != nil {
		c.t.Fatal(err)
	}
	return r.Number
}

// run alternates the controller and the reconciler until the release finishes.
// Each cycle uses a new controller, as after a leader change.
func (c *deployCluster) run(number uint32) types.Release {
	c.t.Helper()
	for range 40 {
		NewDeployer(c.ctrl, c.dep.actual).step(context.Background())
		c.rec.reconcile(context.Background())
		r, _, err := c.ctrl.findRelease("shop", number)
		if err != nil {
			c.t.Fatal(err)
		}
		if r.Status.Finished() {
			return r
		}
	}
	r, _, _ := c.ctrl.findRelease("shop", number)
	return r
}

func TestDeployThenUpdate(t *testing.T) {
	c, _ := newDeployCluster(t, "a", "b")
	if r := c.run(c.deploy("img:1", 1)); r.Status != types.ReleaseLive {
		t.Fatalf("first: %s %s", r.Status, r.Error)
	}
	first := c.peer.State().Workloads["app-shop"]
	if got := strings.Join(first.Container.Env, " "); got != "A=1 B=2" || len(first.PortAllocations) != 1 {
		t.Fatalf("env %q, ports %v", got, first.PortAllocations)
	}
	if r := c.run(c.deploy("img:2", 1)); r.Status != types.ReleaseLive {
		t.Fatalf("second: %s %s", r.Status, r.Error)
	}
	second := c.peer.State().Workloads["app-shop"]
	if second.NodeID != first.NodeID || second.PortAllocations[0] != first.PortAllocations[0] ||
		!strings.HasPrefix(second.Container.Image, "img:2@sha256:") {
		t.Errorf("node %s→%s, port %v→%v, image %s", first.NodeID, second.NodeID,
			first.PortAllocations, second.PortAllocations, second.Container.Image)
	}
	if len(c.peer.State().Workloads) != 1 || c.peer.State().Apps["shop"].Live != 2 {
		t.Errorf("%d workloads", len(c.peer.State().Workloads))
	}
}

func TestDeployReplicasAndChangeShape(t *testing.T) {
	c, _ := newDeployCluster(t, "a", "b")
	for i, replicas := range []uint32{2, 2, 1, 2} {
		if r := c.run(c.deploy("img", replicas)); r.Status != types.ReleaseLive {
			t.Fatalf("deploy %d with %d replicas: %s %s", i+1, replicas, r.Status, r.Error)
		}
		want := int(replicas)
		if replicas > 1 {
			want++ // the parent
		}
		workloads := c.peer.State().Workloads
		if len(workloads) != want {
			t.Fatalf("deploy %d: %d workloads, want %d", i+1, len(workloads), want)
		}
		for _, wl := range workloads {
			if got := wl.Container.Labels[types.LabelRelease]; got != string(rune('1'+i)) {
				t.Errorf("deploy %d: %s is at release %s", i+1, wl.ID, got)
			}
		}
	}
}

func TestDeployFailsWithTheNodesReason(t *testing.T) {
	c, nodes := newDeployCluster(t, "a")
	nodes[0].reject = "pull access denied"
	r := c.run(c.deploy("img", 1))
	if r.Status != types.ReleaseFailed || !strings.Contains(r.Error, "pull access denied") {
		t.Fatalf("%s %q", r.Status, r.Error)
	}
}

func TestDeployWithoutCapacityTimesOut(t *testing.T) {
	c, _ := newDeployCluster(t, "a")
	node := c.peer.State().Nodes["a"]
	node.Status = types.NodeDraining
	c.setNode(node) // there is nowhere to run it
	n := c.deploy("img", 2)
	if r := c.run(n); r.Status != types.ReleaseDeploying {
		t.Fatalf("%s %q", r.Status, r.Error)
	}
	r, _, _ := c.ctrl.findRelease("shop", n)
	if err := c.peer.UpdateRelease("shop", n, r.Status, types.ReleaseFailed, "", r.Deadline); err != nil {
		t.Fatal(err)
	}
	// The same with the deadline passed, as the controller would find it.
	n = c.deploy("img", 2)
	if err := c.peer.UpdateRelease("shop", n, types.ReleasePending, types.ReleaseDeploying, "", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if r := c.run(n); r.Status != types.ReleaseFailed || !strings.Contains(r.Error, "replicas") {
		t.Fatalf("%s %q", r.Status, r.Error)
	}
}

func TestDeployRefusesSomeoneElsesName(t *testing.T) {
	c, nodes := newDeployCluster(t, "a")
	applyWL(c.cluster, types.Workload{ID: "w", Kind: types.KindContainer, NodeID: "a", Phase: types.PhaseStopped,
		Container: &types.ContainerSpec{Name: "shop", Image: "mine"}})
	r := c.run(c.deploy("img", 1))
	if r.Status != types.ReleaseFailed || !strings.Contains(r.Error, "not created by this app") {
		t.Fatalf("%s %q", r.Status, r.Error)
	}
	if wl := c.peer.State().Workloads["w"]; wl.Container.Image != "mine" || len(nodes[0].placements()) != 0 {
		t.Errorf("touched the other workload")
	}
}

func TestCancelDeploy(t *testing.T) {
	c, nodes := newDeployCluster(t, "a")
	n := c.deploy("img", 1)
	if _, err := c.ctrl.CancelRelease(context.Background(), &gen.CancelReleaseRequest{App: "shop"}); err != nil {
		t.Fatal(err)
	}
	if r := c.run(n); r.Status != types.ReleaseCancelled || len(nodes[0].placements()) != 0 {
		t.Fatalf("%s, placements %v", r.Status, nodes[0].placements())
	}
	_, err := c.ctrl.CancelRelease(context.Background(), &gen.CancelReleaseRequest{App: "shop"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("cancel again: %v", err)
	}
}
