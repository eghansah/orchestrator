package webui

// Deleted items. The work is done by the control server, as for ctl.

import (
	"net/http"

	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

type deletedItemJSON struct {
	Name       string   `json:"name"`
	Definition bool     `json:"definition"`
	DeletedAt  int64    `json:"deletedAt"`
	PurgeAt    int64    `json:"purgeAt,omitempty"`
	Secrets    []string `json:"secrets,omitempty"` // names only
}

func writeStatusError(w http.ResponseWriter, err error) {
	st, _ := status.FromError(err)
	writeError(w, grpcHTTPStatus(st.Code()), st.Message())
}

func (s *Server) handleListDeleted(w http.ResponseWriter, r *http.Request) {
	resp, err := s.ctrl.ListDeletedItems(r.Context(), &gen.ListDeletedItemsRequest{})
	if err != nil {
		writeStatusError(w, err)
		return
	}
	out := make([]deletedItemJSON, 0, len(resp.Items))
	for _, i := range resp.Items {
		out = append(out, deletedItemJSON{Name: i.Name, Definition: i.Definition, DeletedAt: i.DeletedAt, PurgeAt: i.PurgeAt, Secrets: i.Secrets})
	}
	writeJSON(w, out)
}

func (s *Server) handleRestoreDeleted(w http.ResponseWriter, r *http.Request) {
	if _, err := s.ctrl.RestoreDeletedItem(r.Context(), &gen.RestoreDeletedItemRequest{Name: r.PathValue("name")}); err != nil {
		writeStatusError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

func (s *Server) handleDeleteDeleted(w http.ResponseWriter, r *http.Request) {
	resp, err := s.ctrl.DeleteDeletedItem(r.Context(), &gen.DeleteDeletedItemRequest{Name: r.PathValue("name")})
	if err != nil {
		writeStatusError(w, err)
		return
	}
	writeJSON(w, map[string]int64{"purgeAt": resp.PurgeAt})
}
