package webui

// Read-only view of deployed apps, and their export as a Compose file. An app is
// changed by deploying its file again, so nothing here writes.

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

type appReleaseJSON struct {
	Number     uint32 `json:"number"`
	Status     string `json:"status"`
	Image      string `json:"image"` // pinned by digest
	Error      string `json:"error,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	RollbackOf uint32 `json:"rollbackOf,omitempty"`
}

type appJSON struct {
	Name     string `json:"name"`
	State    string `json:"state,omitempty"` // "detached" or "removing"
	Live     uint32 `json:"live,omitempty"`
	Latest   uint32 `json:"latest,omitempty"`
	Status   string `json:"status,omitempty"` // of the latest release
	Domain   string `json:"domain,omitempty"`
	Replicas int    `json:"replicas,omitempty"`
}

type appSecretJSON struct {
	Name   string `json:"name"`
	Global string `json:"global,omitempty"` // global secret it copies
	Env    string `json:"env,omitempty"`    // variable set to the value
	Target string `json:"target,omitempty"`
}

type appDetailJSON struct {
	appJSON
	// Shown is the release the settings below come from: the live one, or the
	// latest if none has gone live.
	Shown    uint32            `json:"shown,omitempty"`
	Image    string            `json:"image,omitempty"`
	Tag      string            `json:"tag,omitempty"` // as written in the app file
	Port     uint32            `json:"port,omitempty"`
	Health   string            `json:"health,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Secrets  []appSecretJSON   `json:"secrets,omitempty"`
	Releases []appReleaseJSON  `json:"releases"` // newest first
}

// shownRelease is the live release, or the latest if none is live.
func shownRelease(a types.App) (types.Release, bool) {
	if len(a.Releases) == 0 {
		return types.Release{}, false
	}
	for _, r := range a.Releases {
		if r.Number == a.Live {
			return r, true
		}
	}
	return a.Releases[len(a.Releases)-1], true
}

func appSummary(a types.App) appJSON {
	out := appJSON{Name: a.Name, Live: a.Live}
	switch {
	case a.Removing:
		out.State = "removing"
	case a.Detached:
		out.State = "detached"
	}
	if n := len(a.Releases); n > 0 {
		out.Latest, out.Status = a.Releases[n-1].Number, string(a.Releases[n-1].Status)
	}
	if r, ok := shownRelease(a); ok {
		out.Domain, out.Replicas = r.Manifest.Domain, max(r.Manifest.Replicas, 1)
	}
	return out
}

func (s *Server) handleListApps(w http.ResponseWriter, _ *http.Request) {
	out := []appJSON{}
	for _, a := range s.peer.State().Apps {
		out = append(out, appSummary(a))
	}
	slices.SortFunc(out, func(a, b appJSON) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, out)
}

func (s *Server) handleGetApp(w http.ResponseWriter, r *http.Request) {
	a, ok := s.peer.State().Apps[r.PathValue("name")]
	if !ok {
		writeError(w, http.StatusNotFound, "no such app")
		return
	}
	out := appDetailJSON{appJSON: appSummary(a), Releases: []appReleaseJSON{}}
	if shown, ok := shownRelease(a); ok {
		m := shown.Manifest
		out.Shown, out.Image, out.Tag = shown.Number, shown.Image, m.Image
		out.Port, out.Health, out.Env = m.Port, m.Health, m.Env
		for _, sec := range m.Secrets {
			secret := appSecretJSON{Name: sec.Name, Target: sec.Target, Env: sec.Env}
			if sec.EffectiveScope() == types.SecretScopeGlobal {
				secret.Global = sec.GlobalName()
			}
			out.Secrets = append(out.Secrets, secret)
		}
	}
	for _, rel := range slices.Backward(a.Releases) {
		out.Releases = append(out.Releases, appReleaseJSON{
			Number: rel.Number, Status: string(rel.Status), Image: rel.Image, Error: rel.Error,
			CreatedAt: rel.CreatedAt.Unix(), RollbackOf: rel.RollbackOf,
		})
	}
	writeJSON(w, out)
}

// handleExportApp downloads a release as a Compose file; ?release=N picks one.
func (s *Server) handleExportApp(w http.ResponseWriter, r *http.Request) {
	var number uint64
	if v := r.URL.Query().Get("release"); v != "" {
		var err error
		if number, err = strconv.ParseUint(v, 10, 32); err != nil {
			writeError(w, http.StatusBadRequest, "release must be a number")
			return
		}
	}
	name := r.PathValue("name")
	resp, err := s.ctrl.ExportApp(r.Context(), &gen.ExportAppRequest{App: name, Number: uint32(number)})
	if err != nil {
		writeStatusError(w, err)
		return
	}
	// The name is a key of Apps, so it holds only letters, digits and '-'.
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`-compose.yaml"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(resp.Compose))
}
