package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"google.golang.org/grpc"
)

type registryRecorder struct {
	gen.ControlServiceClient
	created []*gen.CreateRegistryRequest
	updated []*gen.UpdateRegistryRequest
	deleted []*gen.DeleteRegistryRequest
}

func (r *registryRecorder) ListRegistries(context.Context, *gen.ListRegistriesRequest, ...grpc.CallOption) (*gen.ListRegistriesResponse, error) {
	return &gen.ListRegistriesResponse{Registries: []*gen.Registry{{Name: "ghcr", Url: "https://ghcr.io", Username: "me", PasswordIn: "openbao"}}}, nil
}
func (r *registryRecorder) CreateRegistry(_ context.Context, in *gen.CreateRegistryRequest, _ ...grpc.CallOption) (*gen.CreateRegistryResponse, error) {
	r.created = append(r.created, in)
	return &gen.CreateRegistryResponse{Registry: &gen.Registry{Name: in.Name}}, nil
}
func (r *registryRecorder) UpdateRegistry(_ context.Context, in *gen.UpdateRegistryRequest, _ ...grpc.CallOption) (*gen.UpdateRegistryResponse, error) {
	r.updated = append(r.updated, in)
	return &gen.UpdateRegistryResponse{Registry: &gen.Registry{Name: in.Registry}}, nil
}
func (r *registryRecorder) DeleteRegistry(_ context.Context, in *gen.DeleteRegistryRequest, _ ...grpc.CallOption) (*gen.DeleteRegistryResponse, error) {
	r.deleted = append(r.deleted, in)
	return &gen.DeleteRegistryResponse{Accepted: true}, nil
}

func callMCP(t *testing.T, rec gen.ControlServiceClient, writes bool, tool, arguments string) map[string]any {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"name": tool, "arguments": json.RawMessage(arguments)})
	res, rpcErr := handleMCP(mcpRequest{Method: "tools/call", Params: params}, rec, mcpTools(writes))
	if rpcErr != nil {
		t.Fatalf("rpc error: %v", rpcErr)
	}
	return res.(map[string]any)
}

func isError(res map[string]any) bool { b, _ := res["isError"].(bool); return b }

func TestMCPAddRegistryReadsThePasswordFromAFile(t *testing.T) {
	rec := &registryRecorder{}
	pw := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(pw, []byte("tok-123\n"), 0o600)
	args, _ := json.Marshal(map[string]string{"name": "ghcr", "url": "https://ghcr.io", "username": "me", "password_file": pw})
	if res := callMCP(t, rec, true, "add_registry", string(args)); isError(res) {
		t.Fatalf("add failed: %v", res)
	}
	if len(rec.created) != 1 || rec.created[0].Password != "tok-123" || rec.created[0].Username != "me" {
		t.Fatalf("created = %+v", rec.created)
	}
}

// A password must not be accepted inline: it would pass through the model.
func TestMCPRefusesAnInlinePassword(t *testing.T) {
	rec := &registryRecorder{}
	res := callMCP(t, rec, true, "add_registry", `{"name":"x","url":"https://x.example","username":"u","password":"inline-secret"}`)
	if !isError(res) || len(rec.created) != 0 {
		t.Fatalf("an inline password was accepted: %v, %d created", res, len(rec.created))
	}
	for _, tool := range mcpTools(true) {
		raw, _ := json.Marshal(tool.InputSchema)
		if strings.HasSuffix(tool.Name, "_registry") && strings.Contains(string(raw), `"password"`) {
			t.Errorf("%s offers a password argument: %s", tool.Name, raw)
		}
	}
}

func TestMCPMissingPasswordFileIsAnError(t *testing.T) {
	rec := &registryRecorder{}
	res := callMCP(t, rec, true, "add_registry", `{"name":"x","url":"https://x.example","username":"u","password_file":"/no/such/file"}`)
	if !isError(res) || len(rec.created) != 0 {
		t.Fatalf("got %v, %d created", res, len(rec.created))
	}
}

func TestMCPUpdateAndRemoveRegistry(t *testing.T) {
	rec := &registryRecorder{}
	pw := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(pw, []byte("new\n"), 0o600)
	args, _ := json.Marshal(map[string]string{"registry": "ghcr", "password_file": pw})
	callMCP(t, rec, true, "update_registry", string(args))
	callMCP(t, rec, true, "remove_registry", `{"registry":"ghcr"}`)
	if len(rec.updated) != 1 || rec.updated[0].Password != "new" || rec.updated[0].Username != "" {
		t.Errorf("updated = %+v", rec.updated)
	}
	if len(rec.deleted) != 1 || rec.deleted[0].Registry != "ghcr" {
		t.Errorf("deleted = %+v", rec.deleted)
	}
}

func TestMCPReadOnlyOffersOnlyTheList(t *testing.T) {
	names := map[string]bool{}
	for _, tool := range mcpTools(false) {
		names[tool.Name] = true
	}
	if !names["list_registries"] {
		t.Error("list_registries is missing")
	}
	for _, w := range []string{"add_registry", "update_registry", "remove_registry"} {
		if names[w] {
			t.Errorf("%s is offered without --allow-writes", w)
		}
	}
	res := callMCP(t, &registryRecorder{}, false, "list_registries", `{}`)
	if isError(res) || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "ghcr") {
		t.Errorf("list = %v", res)
	}
}
