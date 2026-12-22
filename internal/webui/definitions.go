package webui

// Keeping a definition's settings intact: the console edits only some of them.

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// keepUnsentSettings carries over the settings the console's form has no field
// for, unless the request mentions them.
func keepUnsentSettings(t *types.WorkloadTemplate, old types.WorkloadTemplate, sent map[string]json.RawMessage) {
	unsent := func(field string) bool { _, ok := sent[field]; return !ok }
	if c, o := t.Container, old.Container; c != nil && o != nil {
		if unsent("command") {
			c.Command = o.Command
		}
		if unsent("env") {
			c.Env = o.Env
		}
		if unsent("ports") {
			c.Ports = o.Ports
		}
		if unsent("labels") {
			c.Labels = o.Labels
		}
		if unsent("namespace") {
			c.Namespace = o.Namespace
		}
		if unsent("restart_policy") {
			c.RestartPolicy = o.RestartPolicy
		}
		if unsent("relocatable") {
			c.Relocatable = o.Relocatable
		}
		if unsent("cpus") {
			c.CPUMillis = o.CPUMillis
		}
		if unsent("memory") {
			c.MemoryBytes = o.MemoryBytes
		}
	}
	if s, o := t.Stack, old.Stack; s != nil && o != nil && unsent("relocatable") {
		s.Relocatable = o.Relocatable
	}
}

// handleSaveDefinition makes a definition from a deployed workload, copying its
// whole spec.
func (s *Server) handleSaveDefinition(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	wl, ok := s.peer.State().Workloads[r.PathValue("id")]
	if !ok {
		writeError(w, http.StatusNotFound, "workload not found")
		return
	}
	t := types.WorkloadTemplate{
		ID:          newTemplateID(),
		Name:        req.Name,
		Description: req.Description,
		Kind:        wl.Kind,
		CreatedAt:   time.Now(),
	}
	if t.Name == "" {
		t.Name = workloadName(wl)
	}
	// A definition's name is its workload's name, so the spec carries none.
	if wl.Container != nil {
		spec := *wl.Container
		spec.Name = ""
		t.Container = &spec
	}
	if wl.Stack != nil {
		spec := *wl.Stack
		spec.Name, spec.ResolvedEnv = "", nil
		t.Stack = &spec
	}
	if err := checkTemplateSecrets(t); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.peer.ApplyTemplate(t); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, templateToJSON(t))
}
