package control

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

// events records what the node and the OpenBao stand-in saw, in order.
type events struct {
	mu   sync.Mutex
	list []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, s)
}

func (e *events) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.list)
}

// secretsNode is an agent new enough to deliver workload secrets.
type secretsNode struct {
	gen.UnimplementedNodeServiceServer
	events *events
	mu     sync.Mutex
	fetch  *gen.SecretFetch
}

func (n *secretsNode) PrepareWorkload(_ context.Context, req *gen.PrepareWorkloadRequest) (*gen.PrepareWorkloadResponse, error) {
	if req.Workload.SecretFetch != nil {
		n.events.add("CREDENTIAL SENT TO PREPARE")
	}
	n.events.add("prepare")
	return &gen.PrepareWorkloadResponse{Accepted: true}, nil
}

func (n *secretsNode) PlaceWorkload(_ context.Context, req *gen.PlaceWorkloadRequest) (*gen.PlaceWorkloadResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fetch = req.Workload.SecretFetch
	n.events.add("place")
	return &gen.PlaceWorkloadResponse{Accepted: true}, nil
}

// secretsWorker registers a node that can deliver workload secrets.
func (n *secretsNode) RemoveWorkload(context.Context, *gen.RemoveWorkloadRequest) (*gen.RemoveWorkloadResponse, error) {
	return &gen.RemoveWorkloadResponse{Accepted: true}, nil
}

func (c *cluster) secretsWorker(ev *events) *secretsNode {
	c.t.Helper()
	node := &secretsNode{events: ev}
	cert, err := tlsutil.LoadOrCreate(c.t.TempDir(), "worker")
	if err != nil {
		c.t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsutil.ServerTLSConfig(cert))))
	gen.RegisterNodeServiceServer(srv, node)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		c.t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	c.t.Cleanup(srv.Stop)
	c.setNode(types.Node{ID: "worker", Address: lis.Addr().String(), Status: types.NodeHealthy, TLSCert: tlsutil.CertDER(cert), ProtocolVersion: types.ProtocolVersion})
	return node
}

func (c *cluster) useFakeOpenBao(ev *events) {
	c.t.Helper()
	bao := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch p := strings.TrimPrefix(r.URL.Path, "/v1/"); {
		case r.Method == http.MethodDelete:
			ev.add("delete " + p)
			w.WriteHeader(http.StatusNoContent)
		case p == "secret/data/orchestrator-workloads/web/own":
			ev.add("write own")
			reply(map[string]any{})
		case p == "auth/approle-workloads/role/web":
			ev.add("role")
			w.WriteHeader(http.StatusNoContent)
		case p == "auth/approle-workloads/role/web/role-id":
			reply(map[string]any{"data": map[string]string{"role_id": "ROLE-ID"}})
		case p == "auth/approle-workloads/role/web/secret-id" && r.Header.Get("X-Vault-Wrap-TTL") != "":
			ev.add("mint")
			reply(map[string]any{"wrap_info": map[string]string{"token": "WRAP-TOKEN"}})
		case strings.HasPrefix(p, "auth/approle-workloads/role/shop."):
			service, op, _ := strings.Cut(strings.TrimPrefix(p, "auth/approle-workloads/role/"), "/")
			switch op {
			case "":
				ev.add("role " + service)
				w.WriteHeader(http.StatusNoContent)
			case "role-id":
				reply(map[string]any{"data": map[string]string{"role_id": "ROLE-" + service}})
			default:
				ev.add("mint " + service)
				reply(map[string]any{"wrap_info": map[string]string{"token": "WRAP-" + service}})
			}
		case p == "secret/data/orchestrator-workloads/shop.db/shared":
			ev.add("copy shop.db")
			reply(map[string]any{})
		case p == "secret/data/orchestrator/shared":
			reply(map[string]any{"data": map[string]any{"data": map[string]string{"value": "v"}}})
		case p == "secret/data/orchestrator-workloads/web/shared":
			ev.add("copy")
			reply(map[string]any{})
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	c.t.Cleanup(bao.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: bao.Certificate().Raw})
	for _, err := range []error{
		c.peer.SetOpenBaoConfig(types.OpenBaoConfig{Address: bao.URL, Token: "t"}),
		c.peer.ApplyTrustedCA(types.TrustedCA{ID: "ca", PEM: string(ca), AppliesToOpenBao: true}),
		c.peer.ApplySecret(types.Secret{ID: "s1", Name: "shared", BaoPath: types.SecretPathPrefix + "shared"}),
	} {
		if err != nil {
			c.t.Fatal(err)
		}
	}
	c.ctrl.secretsReady = func(types.OpenBaoConfig, string) error { return nil }
}

func submitWeb(c *cluster) (*gen.SubmitResponse, error) {
	return c.ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{Spec: &gen.ContainerSpec{
		Name: "web", Image: "nginx",
		Secrets: []*gen.ServiceSecret{{Name: "own"}, {Name: "shared", Scope: "global"}},
	}})
}

func TestPlacementPreparesThenMintsThenPlaces(t *testing.T) {
	c := newCluster(t)
	ev := &events{}
	node := c.secretsWorker(ev)
	c.useFakeOpenBao(ev)

	resp, err := submitWeb(c)
	if err != nil || !resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	if want := []string{"prepare", "role", "copy", "mint", "place"}; !slices.Equal(ev.all(), want) {
		t.Fatalf("order = %v, want %v", ev.all(), want)
	}
	login := node.fetch.Logins[0]
	if login.Identity != "web" || login.WrapToken != "WRAP-TOKEN" || login.RoleId != "ROLE-ID" ||
		!slices.Equal(login.Require, []string{"own", "shared"}) {
		t.Fatalf("login = %v", login)
	}
	stored, err := json.Marshal(c.peer.State())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "WRAP-TOKEN") || strings.Contains(string(stored), "ROLE-ID") {
		t.Fatal("credential stored in cluster state")
	}
}

func TestStackGetsOneLoginPerDeclaringService(t *testing.T) {
	c := newCluster(t)
	ev := &events{}
	node := c.secretsWorker(ev)
	c.useFakeOpenBao(ev)

	resp, err := c.ctrl.SubmitStack(context.Background(), &gen.SubmitStackRequest{Spec: &gen.ComposeStackSpec{
		Name:        "shop",
		ComposeYaml: "services:\n  api: {image: a}\n  db: {image: b}\n  web: {image: c}\n",
		Secrets: []*gen.ServiceSecret{
			{Service: "db", Name: "shared", Scope: "global"}, {Service: "api", Name: "KEY"},
		},
	}})
	if err != nil || !resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	want := []string{"prepare", "role shop.api", "role shop.db", "copy shop.db", "mint shop.api", "mint shop.db", "place"}
	if !slices.Equal(ev.all(), want) {
		t.Fatalf("order = %v, want %v", ev.all(), want)
	}
	if len(node.fetch.Logins) != 2 {
		t.Fatalf("logins = %v", node.fetch.Logins)
	}
	for i, service := range []string{"api", "db"} {
		l := node.fetch.Logins[i]
		if l.Service != service || l.Identity != "shop."+service || l.WrapToken != "WRAP-shop."+service {
			t.Errorf("login %d = %v", i, l)
		}
	}
}

// An agent without PrepareWorkload would ignore the declarations and start the
// app without its secrets.
func TestOldAgentNeverReceivesWorkloadWithSecrets(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("old")
	// Get past the protocol gate, to check the agent-level refusal on its own.
	if _, err := c.ctrl.peer.UpdateNodeProtocol("old", types.ProtocolVersion); err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	c.useFakeOpenBao(ev)

	resp, err := submitWeb(c)
	if err != nil || resp.Accepted || !strings.Contains(resp.Reason, "older version") {
		t.Fatalf("submit: %v %v", resp, err)
	}
	c.converge() // the reconciler retries; it must be refused too
	if len(node.placements()) != 0 || len(ev.all()) != 0 {
		t.Fatalf("placed %v, OpenBao saw %v", node.placements(), ev.all())
	}
}

func TestSubmitRefusesUndeliverableSecrets(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("worker")

	_, err := submitWeb(c) // OpenBao is not configured
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("unconfigured: %v", err)
	}
	_, err = c.ctrl.SubmitStack(context.Background(), &gen.SubmitStackRequest{Spec: &gen.ComposeStackSpec{
		Name: "shop", ComposeYaml: "services: {web: {image: nginx}}", Secrets: []*gen.ServiceSecret{{Service: "api", Name: "A"}}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("unknown service: %v", err)
	}
	_, err = c.ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{Spec: &gen.ContainerSpec{
		Name: "Web", Image: "nginx", Secrets: []*gen.ServiceSecret{{Name: "A"}}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad name: %v", err)
	}
	if len(c.peer.State().Workloads) != 0 || len(node.placements()) != 0 {
		t.Error("a refused workload was stored or placed")
	}
}
