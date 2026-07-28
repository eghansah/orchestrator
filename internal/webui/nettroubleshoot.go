package webui

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/eghansah/orchestrator/internal/nettroubleshoot"
)

// handleNetworkTroubleshoot runs the network troubleshooter for GET (static
// network/subnet analysis only) and POST (analysis plus a connectivity test
// against the target in the request body). Node-local, same as the rest of
// this package's diagnostics — always runs against this node, never
// forwarded elsewhere.
func (s *Server) handleNetworkTroubleshoot(w http.ResponseWriter, r *http.Request) {
	if s.agent == nil {
		writeError(w, http.StatusServiceUnavailable, "network troubleshooter is not available on this node")
		return
	}

	ctx := r.Context()
	report, err := s.agent.AnalyzeNetworks(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "analyze networks: "+err.Error())
		return
	}

	if r.Method == http.MethodPost {
		var req struct {
			Target string `json:"target"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if req.Target != "" {
			nettestImage := ""
			if s.ctrl != nil {
				nettestImage = s.ctrl.NettestImage()
			}
			if nettestImage == "" {
				writeError(w, http.StatusServiceUnavailable, "connectivity testing is unavailable: this node's orchestrator build has no embedded nettest probe image")
				return
			}
			combos := nettroubleshoot.DefaultNetworkCombos(report)
			results, err := s.agent.TestNetworkConnectivity(ctx, nettestImage, req.Target, combos, 3*time.Second)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "test connectivity: "+err.Error())
				return
			}
			report.ConnTests = results
		}
	}

	logPath := ""
	if s.ctrl != nil {
		if p, err := report.WriteLog(s.ctrl.DataDir()); err != nil {
			slog.Warn("network troubleshoot: failed to persist report log", "err", err)
		} else {
			logPath = p
		}
	}

	writeJSON(w, map[string]any{
		"report":   report,
		"log_path": logPath,
	})
}
