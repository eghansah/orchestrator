package webui

// Per-service workload secrets. Values are write-only: nothing here returns one.

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

type serviceSecretJSON struct {
	Service string `json:"service,omitempty"`
	Name    string `json:"name"`
	Scope   string `json:"scope,omitempty"`  // "workload" (default) or "global"
	Target  string `json:"target,omitempty"` // container path; empty means /run/secrets/<name>
	Global  string `json:"global,omitempty"` // global secret delivered as Name; empty means Name
	Env     string `json:"env,omitempty"`    // environment variable set to the value
}

// secretDeclJSON is the secret part of a definition or submission.
type secretDeclJSON struct {
	Secrets      []serviceSecretJSON `json:"secrets,omitempty"`
	SecretOwners map[string]string   `json:"secret_owners,omitempty"`
}

func secretDecls(secrets []types.ServiceSecret, owners map[string]string) secretDeclJSON {
	out := secretDeclJSON{SecretOwners: owners}
	for _, s := range secrets {
		out.Secrets = append(out.Secrets, serviceSecretJSON{Service: s.Service, Name: s.Name, Scope: string(s.EffectiveScope()), Target: s.Target, Global: s.Global, Env: s.Env})
	}
	return out
}

func (d secretDeclJSON) secrets() []types.ServiceSecret {
	var out []types.ServiceSecret
	for _, s := range d.Secrets {
		out = append(out, types.ServiceSecret{Service: s.Service, Name: s.Name, Scope: types.SecretScope(s.Scope), Target: s.Target, Global: s.Global, Env: s.Env})
	}
	return out
}

func (d secretDeclJSON) protoSecrets() []*gen.ServiceSecret {
	var out []*gen.ServiceSecret
	for _, s := range d.Secrets {
		out = append(out, &gen.ServiceSecret{Service: s.Service, Name: s.Name, Scope: s.Scope, Target: s.Target, Global: s.Global, Env: s.Env})
	}
	return out
}

// checkTemplateSecrets rejects a definition that could never be deployed.
// Definitions are named after their workload.
func checkTemplateSecrets(t types.WorkloadTemplate) error {
	wl := types.Workload{Kind: t.Kind}
	if t.Container != nil {
		spec := *t.Container
		spec.Name = t.Name
		wl.Container = &spec
	}
	if t.Stack != nil {
		spec := *t.Stack
		spec.Name = t.Name
		wl.Stack = &spec
	}
	return types.ValidateWorkloadSecrets(wl)
}

// missingSecretValues lists the workload secrets a bundle declares that have no
// value here. Exports carry names only.
func (s *Server) missingSecretValues(b *export.Bundle) []string {
	records := s.peer.State().SecretRecords
	missing := map[string]bool{}
	check := func(workload string, secrets []types.ServiceSecret) {
		for _, sec := range secrets {
			if sec.EffectiveScope() != types.SecretScopeWorkload || records[workload].Services[sec.Service][sec.Name] != "" {
				continue
			}
			cmd := "ctl secret set --workload " + workload
			if sec.Service != "" {
				cmd += " --service " + sec.Service
			}
			missing[workload+" needs a value for "+sec.Name+": "+cmd+" --name "+sec.Name+" --value-file -"] = true
		}
	}
	for _, e := range b.Workloads {
		if e.Container != nil {
			check(e.Container.Name, e.Container.Secrets)
		}
		if e.Stack != nil {
			check(e.Stack.Name, e.Stack.Secrets)
		}
	}
	for _, e := range b.Templates {
		if e.Container != nil {
			check(e.Name, e.Container.Secrets)
		}
		if e.Stack != nil {
			check(e.Name, e.Stack.Secrets)
		}
	}
	return slices.Sorted(maps.Keys(missing))
}

type workloadSecretJSON struct {
	Workload string `json:"workload,omitempty"`
	Service  string `json:"service,omitempty"`
	Name     string `json:"name"`
	Value    string `json:"value,omitempty"`
}

// handleListWorkloadSecrets lists the names a workload has its own values for.
func (s *Server) handleListWorkloadSecrets(w http.ResponseWriter, r *http.Request) {
	services := s.peer.State().SecretRecords[r.PathValue("workload")].Services
	out := []workloadSecretJSON{}
	for _, service := range slices.Sorted(maps.Keys(services)) {
		for _, name := range slices.Sorted(maps.Keys(services[service])) {
			if services[service][name] == types.SecretScopeWorkload {
				out = append(out, workloadSecretJSON{Service: service, Name: name})
			}
		}
	}
	writeJSON(w, out)
}

func (s *Server) handleSetWorkloadSecret(w http.ResponseWriter, r *http.Request) {
	var req workloadSecretJSON
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if _, err := s.ctrl.SetWorkloadSecret(r.Context(), &gen.SetWorkloadSecretRequest{
		Workload: req.Workload, Service: req.Service, Name: req.Name, Value: req.Value,
	}); err != nil {
		writeStatusError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

func (s *Server) handleDeleteWorkloadSecret(w http.ResponseWriter, r *http.Request) {
	var req workloadSecretJSON
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if _, err := s.ctrl.DeleteWorkloadSecret(r.Context(), &gen.DeleteWorkloadSecretRequest{
		Workload: req.Workload, Service: req.Service, Name: req.Name,
	}); err != nil {
		writeStatusError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}
