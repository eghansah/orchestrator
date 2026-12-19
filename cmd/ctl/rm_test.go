package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"google.golang.org/grpc"
)

type removeRecorder struct {
	gen.ControlServiceClient
	reqs []*gen.RemoveWorkloadRequest
}

func (r *removeRecorder) RemoveWorkload(_ context.Context, in *gen.RemoveWorkloadRequest, _ ...grpc.CallOption) (*gen.RemoveWorkloadResponse, error) {
	r.reqs = append(r.reqs, in)
	return &gen.RemoveWorkloadResponse{Accepted: true}, nil
}

func callRemoveTool(t *testing.T, rec *removeRecorder, arguments string) map[string]any {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"name": "remove_workload", "arguments": json.RawMessage(arguments)})
	res, rpcErr := handleMCP(mcpRequest{Method: "tools/call", Params: params}, rec, mcpTools(true))
	if rpcErr != nil {
		t.Fatalf("rpc error: %v", rpcErr)
	}
	return res.(map[string]any)
}

// An agent can keep a workload's volumes, and the default still deletes them.
func TestMCPRemoveWorkloadKeepVolumes(t *testing.T) {
	rec := &removeRecorder{}
	callRemoveTool(t, rec, `{"id":"w1"}`)
	callRemoveTool(t, rec, `{"id":"w2","keep_volumes":true}`)
	if len(rec.reqs) != 2 || rec.reqs[0].KeepVolumes || !rec.reqs[1].KeepVolumes || rec.reqs[1].WorkloadId != "w2" {
		t.Fatalf("requests = %+v", rec.reqs)
	}
	// A misspelt argument is refused, not ignored into a deletion.
	res := callRemoveTool(t, rec, `{"id":"w3","keep_volume":true}`)
	if isErr, _ := res["isError"].(bool); !isErr || len(rec.reqs) != 2 {
		t.Fatalf("a misspelt argument was accepted: %v, %d requests", res, len(rec.reqs))
	}
}

func TestMCPRemoveWorkloadSchemaDescribesTheDefault(t *testing.T) {
	for _, tool := range mcpTools(true) {
		if tool.Name != "remove_workload" {
			continue
		}
		raw, _ := json.Marshal(tool.InputSchema)
		for _, want := range []string{`"keep_volumes"`, `"boolean"`, "data in them is lost"} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("schema lacks %q: %s", want, raw)
			}
		}
		if !strings.Contains(tool.Description, "anonymous volumes") {
			t.Errorf("description does not say volumes are deleted: %s", tool.Description)
		}
		return
	}
	t.Fatal("no remove_workload tool")
}
