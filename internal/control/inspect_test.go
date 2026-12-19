package control

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (n *fakeNode) GetContainerLogs(_ context.Context, req *gen.GetContainerLogsRequest) (*gen.GetContainerLogsResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.logsReqs = append(n.logsReqs, req)
	if n.logsErr != nil {
		return nil, n.logsErr
	}
	return &gen.GetContainerLogsResponse{Containers: n.logs}, nil
}

func (n *fakeNode) logRequests() []*gen.GetContainerLogsRequest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]*gen.GetContainerLogsRequest(nil), n.logsReqs...)
}

func inspect(t *testing.T, c *cluster, ref string) []*gen.WorkloadInspection {
	t.Helper()
	resp, err := c.ctrl.InspectWorkload(context.Background(), &gen.InspectWorkloadRequest{Workload: ref})
	if err != nil {
		t.Fatalf("inspect %s: %v", ref, err)
	}
	return resp.Workloads
}

// A stack that cannot start says why, by ID or by name, and counts the retries.
func TestInspectShowsLastPlacementError(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n1")
	const reason = "automatic port allocation is not implemented for rootless mode"
	node.reject = reason

	resp, err := submitStackYAML(c, "gift-shop", "services:\n  api:\n    image: alpine\n")
	if err != nil || resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	got := inspect(t, c, resp.WorkloadId)[0]
	if got.Phase != gen.WorkloadPhase_FAILED || got.Kind != "stack" || got.NodeId != "n1" {
		t.Fatalf("inspection = %+v", got)
	}
	if !strings.Contains(got.LastError, reason) || got.FailedAttempts != 1 || got.LastErrorAt == 0 {
		t.Fatalf("last error = %q attempts %d at %d", got.LastError, got.FailedAttempts, got.LastErrorAt)
	}
	if !strings.HasPrefix(got.Summary, "failed to start: ") || !strings.Contains(got.Summary, reason) {
		t.Errorf("summary = %q", got.Summary)
	}
	if byName := inspect(t, c, "gift-shop")[0]; byName.Id != resp.WorkloadId {
		t.Errorf("lookup by name found %q", byName.Id)
	}

	// The reconciler keeps retrying; each failure is counted.
	c.rec.reconcile(context.Background())
	if got := inspect(t, c, resp.WorkloadId)[0]; got.FailedAttempts < 2 {
		t.Errorf("attempts after a retry = %d, want at least 2", got.FailedAttempts)
	}

	// Once it starts, the error is gone.
	node.mu.Lock()
	node.reject = ""
	node.mu.Unlock()
	c.rec.reconcile(context.Background())
	got = inspect(t, c, resp.WorkloadId)[0]
	if got.Phase != gen.WorkloadPhase_RUNNING || got.LastError != "" || got.FailedAttempts != 0 {
		t.Fatalf("after recovery: phase %v error %q attempts %d", got.Phase, got.LastError, got.FailedAttempts)
	}
}

// ctl ps shows a stack as running while one of its services keeps exiting; the
// inspection names the service, its exit code and how often it was re-placed.
func TestInspectShowsStackServiceExitsAndRetryReason(t *testing.T) {
	c := newCluster(t)
	c.addNode("n0")
	actual := fixedActual{}
	c.rec = NewReconciler(c.ctrl, actual)
	c.ctrl.actualStates = actual.AllStates

	wl := types.Workload{ID: "s1", Kind: types.KindStack, Phase: types.PhasePending, NodeID: "n0",
		Stack: &types.ComposeStackSpec{Name: "gift-shop", ComposeYAML: "services:\n  api:\n    image: alpine\n  db:\n    image: postgres\n"}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	c.rec.reconcile(context.Background())

	report := func(at time.Time, services ...types.ActualContainer) {
		actual["n0"] = types.ActualWorkloadState{NodeID: "n0", ReportedAt: at,
			Stacks: []types.ActualStack{{WorkloadID: "s1", Name: "gift-shop", Services: services}}}
	}
	service := func(name, state string, code int) types.ActualContainer {
		return types.ActualContainer{ComposeProject: "gift-shop", ComposeService: name, Name: "gift-shop-" + name + "-1", State: state, ExitCode: code, Status: state}
	}

	for i := 1; i <= 2; i++ {
		report(time.Now().Add(time.Duration(i)*time.Second), service("api", types.StateExited, 1), service("db", types.StateRunning, 0))
		c.rec.reconcile(context.Background())
	}
	got := inspect(t, c, "s1")[0]
	if got.Phase != gen.WorkloadPhase_RUNNING {
		t.Fatalf("the parent phase is %v; this is the case where it hides the failure", got.Phase)
	}
	if len(got.Services) != 2 || got.Services[0].Service != "api" || got.Services[0].State != types.StateExited || got.Services[0].ExitCode != 1 {
		t.Fatalf("services = %+v", got.Services)
	}
	if got.Services[1].Service != "db" || got.Services[1].State != types.StateRunning {
		t.Fatalf("db = %+v", got.Services[1])
	}
	if !strings.Contains(got.RetryReason, "api (exited 1)") || got.Retries != 2 || got.RetryAt == 0 {
		t.Fatalf("retry reason %q retries %d", got.RetryReason, got.Retries)
	}
	if got.Summary != "api exited with code 1 (re-placed 2 times)" {
		t.Errorf("summary = %q", got.Summary)
	}

	// Everything running again: nothing left to explain.
	report(time.Now().Add(10*time.Second), service("api", types.StateRunning, 0), service("db", types.StateRunning, 0))
	c.rec.reconcile(context.Background())
	got = inspect(t, c, "s1")[0]
	if got.Summary != "" || got.RetryReason != "" || got.Retries != 0 {
		t.Fatalf("healthy stack still explained: summary %q retry %q", got.Summary, got.RetryReason)
	}
}

// A failing health check of an app is reported with the release it belongs to.
func TestInspectShowsAppHealthCheckFailure(t *testing.T) {
	c := newCluster(t)
	c.addNode("n0")
	if _, err := c.peer.UpdateNodeProtocol("n0", types.ProtocolVersion); err != nil {
		t.Fatal(err)
	}
	actual := fixedActual{}
	c.ctrl.actualStates = actual.AllStates

	app := "storefront"
	rel := types.Release{Number: 3, Image: "reg/shop@sha256:abc", Status: types.ReleaseDeploying,
		Manifest: types.AppManifest{Image: "reg/shop", Health: "/healthz", Replicas: 1}}
	rel, err := c.peer.CreateRelease(app, rel)
	if err != nil {
		t.Fatal(err)
	}
	number := strconv.FormatUint(uint64(rel.Number), 10)
	wl := appWorkload(app, rel)
	wl.Phase, wl.NodeID, wl.PlacedAt = types.PhaseRunning, "n0", time.Now().Add(-time.Minute)
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	actual["n0"] = types.ActualWorkloadState{NodeID: "n0", ReportedAt: time.Now(), Containers: []types.ActualContainer{{
		WorkloadID: wl.ID, Name: app, State: types.StateRunning, Status: "Up", Release: number,
		HealthPath: "/healthz", Health: types.Unhealthy, HealthDetail: "GET /healthz returned 503",
	}}}

	got := inspect(t, c, app)[0]
	if got.App != app || got.ReleaseNumber != rel.Number {
		t.Fatalf("app %q release %d, want %d", got.App, got.ReleaseNumber, rel.Number)
	}
	if len(got.Services) != 1 || got.Services[0].Health != types.Unhealthy || got.Services[0].HealthDetail != "GET /healthz returned 503" {
		t.Fatalf("services = %+v", got.Services)
	}
	if got.Summary != "storefront fails its health check: GET /healthz returned 503" {
		t.Errorf("summary = %q", got.Summary)
	}
	if got.ReleaseStatus != string(rel.Status) {
		t.Errorf("release status = %q, want %q", got.ReleaseStatus, rel.Status)
	}

	// A release that failed carries its own reason.
	if err := c.peer.UpdateRelease(app, rel.Number, rel.Status, types.ReleaseFailed, "health check never passed", time.Time{}); err != nil {
		t.Fatal(err)
	}
	got = inspect(t, c, app)[0]
	if got.ReleaseStatus != string(types.ReleaseFailed) || got.ReleaseError != "health check never passed" {
		t.Errorf("failed release: status %q error %q", got.ReleaseStatus, got.ReleaseError)
	}
}

func TestInspectSaysWhenNodeIsSilent(t *testing.T) {
	c := newCluster(t)
	c.addNode("n0")
	actual := fixedActual{"n0": {NodeID: "n0", ReportedAt: time.Now().Add(-time.Hour)}}
	c.ctrl.actualStates = actual.AllStates
	wl := types.Workload{ID: "w1", Kind: types.KindContainer, Phase: types.PhaseRunning, NodeID: "n0",
		Container: &types.ContainerSpec{Name: "web", Image: "alpine"}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	got := inspect(t, c, "web")[0]
	if got.NodeReporting || !strings.Contains(got.Summary, `node "n0" has not reported since`) {
		t.Fatalf("reporting %v summary %q", got.NodeReporting, got.Summary)
	}
}

func TestInspectUnknownAndFollower(t *testing.T) {
	c := newCluster(t)
	_, err := c.ctrl.InspectWorkload(context.Background(), &gen.InspectWorkloadRequest{Workload: "nope"})
	if status.Code(err) != codes.NotFound {
		t.Errorf("unknown workload: %v", err)
	}
	_, err = c.ctrl.InspectWorkload(context.Background(), &gen.InspectWorkloadRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty reference: %v", err)
	}
}

// A secret that reached a placement error is masked before it is stored or shown.
func TestPlaceErrorNeverShowsSecretValues(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n1")
	const secret = "s3cr3t-Passw0rd"
	if err := c.peer.ApplyConfigValue(types.ConfigValue{ID: "cv1", Name: "db-pass", Value: secret}); err != nil {
		t.Fatal(err)
	}
	node.reject = "nerdctl: invalid environment DB_PASS=" + secret + " in run"

	resp, err := c.ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{Spec: &gen.ContainerSpec{
		Name: "api", Image: "alpine", ConfigRefs: map[string]string{"DB_PASS": "db-pass"},
	}})
	if err != nil || resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	got := inspect(t, c, resp.WorkloadId)[0]
	for _, text := range []string{got.LastError, got.Summary} {
		if strings.Contains(text, secret) {
			t.Fatalf("secret value shown: %q", text)
		}
	}
	if !strings.Contains(got.LastError, "DB_PASS=***") {
		t.Errorf("last error = %q, want the value masked in place", got.LastError)
	}
}

func TestRedactSecrets(t *testing.T) {
	committed := types.Workload{Container: &types.ContainerSpec{Env: []string{"MODE=prod"}}}
	placed := types.Workload{
		Container:           &types.ContainerSpec{Env: []string{"MODE=prod", "TOKEN=abcd1234", "SHORT=ab"}},
		ResolvedSecretFiles: []types.ResolvedSecretFile{{Name: "key", Plaintext: "-----BEGIN KEY-----"}},
		Stack:               &types.ComposeStackSpec{ResolvedEnv: []string{"PW=hunter22"}},
	}
	vals := secretValues(committed, placed)
	msg := "failed: TOKEN=abcd1234 MODE=prod SHORT=ab file -----BEGIN KEY----- pw hunter22"
	got := redactSecrets(msg, vals)
	for _, leaked := range []string{"abcd1234", "-----BEGIN KEY-----", "hunter22"} {
		if strings.Contains(got, leaked) {
			t.Errorf("%q leaked in %q", leaked, got)
		}
	}
	if !strings.Contains(got, "MODE=prod") || !strings.Contains(got, "SHORT=ab") {
		t.Errorf("unrelated text was masked: %q", got)
	}
}

func TestGetWorkloadLogsAsksTheNodeRunningIt(t *testing.T) {
	c := newCluster(t)
	n0, n1 := c.addNode("n0"), c.addNode("n1")
	n1.logs = []*gen.NodeContainerLogs{
		{Service: "api", Container: "shop-api-1", Logs: "boom\n"},
		{Service: "db", Container: "shop-db-1", Logs: "ready\n"},
	}
	wl := types.Workload{ID: "s1", Kind: types.KindStack, Phase: types.PhaseRunning, NodeID: "n1",
		Stack: &types.ComposeStackSpec{Name: "shop", ComposeYAML: "services:\n  api: {image: a}\n  db: {image: b}\n"}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}

	resp, err := c.ctrl.GetWorkloadLogs(context.Background(), &gen.GetWorkloadLogsRequest{Workload: "shop", Service: "api", Tail: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Containers) != 2 || resp.Containers[0].NodeId != "n1" || resp.Containers[0].Logs != "boom\n" {
		t.Fatalf("response = %+v", resp.Containers)
	}
	reqs := n1.logRequests()
	if len(reqs) != 1 || reqs[0].WorkloadId != "s1" || reqs[0].Service != "api" || reqs[0].Tail != 50 {
		t.Fatalf("node request = %+v", reqs)
	}
	if len(n0.logRequests()) != 0 {
		t.Fatal("a node that does not run the workload was asked")
	}
}

func TestGetWorkloadLogsExplainsWhyThereAreNone(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	put := func(wl types.Workload) {
		t.Helper()
		if err := c.peer.ApplyWorkload(wl); err != nil {
			t.Fatal(err)
		}
	}
	spec := func(name string) *types.ContainerSpec { return &types.ContainerSpec{Name: name, Image: "alpine"} }
	put(types.Workload{ID: "unplaced", Kind: types.KindContainer, Phase: types.PhasePending, Container: spec("unplaced")})
	put(types.Workload{ID: "empty", Kind: types.KindContainer, Phase: types.PhaseFailed, NodeID: "n0", Container: spec("empty")})
	put(types.Workload{ID: "gone", Kind: types.KindContainer, Phase: types.PhaseRunning, NodeID: "ghost", Container: spec("gone")})

	cases := map[string]string{
		"unplaced": "not on any node yet",
		"empty":    "has no container for empty",
		"gone":     `node "ghost" is not in the cluster`,
	}
	for ref, want := range cases {
		resp, err := c.ctrl.GetWorkloadLogs(context.Background(), &gen.GetWorkloadLogsRequest{Workload: ref})
		if err != nil || len(resp.Containers) != 1 || !strings.Contains(resp.Containers[0].Error, want) {
			t.Errorf("%s: %+v, %v; want an error containing %q", ref, resp, err, want)
		}
	}

	node.logsErr = status.Error(codes.Unimplemented, "unknown method GetContainerLogs")
	resp, _ := c.ctrl.GetWorkloadLogs(context.Background(), &gen.GetWorkloadLogsRequest{Workload: "empty"})
	if e := resp.Containers[0].Error; !strings.Contains(e, "older version") || !strings.Contains(e, "upgrade") {
		t.Errorf("old node: %q", e)
	}
}

func TestGetWorkloadLogsOfReplicasComesFromEachNode(t *testing.T) {
	c := newCluster(t)
	n0, n1 := c.addNode("n0"), c.addNode("n1")
	n0.logs = []*gen.NodeContainerLogs{{Service: "web-r0", Container: "web-r0", Logs: "from n0\n"}}
	n1.logs = []*gen.NodeContainerLogs{{Service: "web-r1", Container: "web-r1", Logs: "from n1\n"}}
	spec := &types.ContainerSpec{Name: "web", Image: "alpine", Replicas: 2}
	parent := types.Workload{ID: "web", Kind: types.KindContainer, Phase: types.PhasePending, Container: spec}
	if err := c.peer.ApplyWorkload(parent); err != nil {
		t.Fatal(err)
	}
	c.rec.reconcile(context.Background())

	resp, err := c.ctrl.GetWorkloadLogs(context.Background(), &gen.GetWorkloadLogsRequest{Workload: "web"})
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]string{}
	for _, l := range resp.Containers {
		nodes[l.NodeId] = l.Logs
	}
	if nodes["n0"] != "from n0\n" || nodes["n1"] != "from n1\n" {
		t.Fatalf("logs by node = %v (%+v)", nodes, resp.Containers)
	}
	if got := inspect(t, c, "web"); len(got) != 3 {
		t.Fatalf("inspect of a replicated workload returned %d entries, want the parent and 2 replicas", len(got))
	}
}

func TestFitBudgetKeepsNewestLines(t *testing.T) {
	logs := []*gen.ContainerLogs{
		{Logs: strings.Repeat("old line\n", 100) + "newest\n"},
		{Logs: "small\n"},
	}
	fitBudget(logs, 200)
	if len(logs[0].Logs) > 100 || !strings.HasSuffix(logs[0].Logs, "newest\n") || !logs[0].Truncated {
		t.Errorf("first = %q truncated=%v", logs[0].Logs, logs[0].Truncated)
	}
	if logs[1].Logs != "small\n" || logs[1].Truncated {
		t.Errorf("second = %+v", logs[1])
	}
}
