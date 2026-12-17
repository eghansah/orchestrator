package webui

import (
	"context"
	"reflect"
	"strings"
	"testing"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

func TestExportCarriesSecretDeclarationsNotValues(t *testing.T) {
	spec := types.ContainerSpec{Image: "nginx", SecretOwners: map[string]string{"": "1000"},
		Secrets: []types.ServiceSecret{{Name: "own"}, {Name: "shared", Scope: types.SecretScopeGlobal}}}
	bundle := export.TemplateFromWorkload(types.WorkloadTemplate{Name: "web", Kind: types.KindContainer, Container: &spec})
	data, err := bundle.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	got, err := export.UnmarshalTemplate(data)
	if err != nil || !reflect.DeepEqual(got.Template.Container.Secrets, spec.Secrets) ||
		!reflect.DeepEqual(got.Template.Container.SecretOwners, spec.SecretOwners) {
		t.Fatalf("%v\n%s", err, data)
	}

	s := newTestServer(t)
	report := s.applyBundle(context.Background(), &export.Bundle{Templates: []export.TemplateEntry{got.Template}}, false)
	if len(report.Errors) != 0 || len(report.Notes) != 1 || !strings.Contains(report.Notes[0], "--workload web --name own") {
		t.Errorf("report = %+v", report)
	}

	bad := got.Template
	bad.Name = "Bad.Name"
	report = s.applyBundle(context.Background(), &export.Bundle{Templates: []export.TemplateEntry{bad}}, false)
	if len(report.Errors) != 1 || report.Imported["templates"] != 0 {
		t.Errorf("an undeployable definition was imported: %+v", report)
	}
}

func TestOverwriteImportKeepsAWorkloadsSecrets(t *testing.T) {
	s := newTestServer(t)
	bundle := &export.Bundle{Workloads: []export.WorkloadEntry{{Kind: "container", Container: &types.ContainerSpec{Name: "web", Image: "nginx"}}}}
	if report := s.applyBundle(context.Background(), bundle, false); len(report.Errors) != 0 {
		t.Fatal(report.Errors)
	}
	// It has a secret of its own and no definition.
	if err := s.peer.RecordSecrets("web", "", map[string]types.SecretScope{"own": types.SecretScopeWorkload}); err != nil {
		t.Fatal(err)
	}
	report := s.applyBundle(context.Background(), bundle, true)
	state := s.peer.State()
	if len(report.Errors) != 0 || report.Imported["workloads"] != 1 || len(state.DeletedItems) != 0 || !state.SecretRecords["web"].HasOwnSecrets() {
		t.Errorf("report %+v, deleted %v, records %v", report, state.DeletedItems, state.SecretRecords)
	}
}

func (stubNodeAgent) RemoveWorkload(context.Context, *gen.RemoveWorkloadRequest) (*gen.RemoveWorkloadResponse, error) {
	return &gen.RemoveWorkloadResponse{Accepted: true}, nil
}
