package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/appfile"
)

func TestAppsPage(t *testing.T) {
	s := appState(t)
	s.adminToken = "admin"
	get := func(path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}

	if w := get("/api/apps/shop/compose", "wrong"); w.Code != http.StatusUnauthorized {
		t.Fatalf("export without a token = %d", w.Code)
	}
	var list []appJSON
	if err := json.Unmarshal(get("/api/apps", "admin").Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].Live != 1 {
		t.Fatalf("list = %+v %v", list, err)
	}
	var detail appDetailJSON
	if err := json.Unmarshal(get("/api/apps/shop", "admin").Body.Bytes(), &detail); err != nil ||
		detail.Shown != 1 || detail.Tag != "img:1" || len(detail.Releases) != 1 {
		t.Fatalf("detail = %+v %v", detail, err)
	}
	w := get("/api/apps/shop/compose", "admin")
	m, _, err := appfile.Parse(w.Body.Bytes())
	if err != nil || m.Name != "shop" || m.Image != detail.Image || m.Domain != "shop.example.com" {
		t.Fatalf("export = %d %+v %v\n%s", w.Code, m, err, w.Body)
	}
	if got := w.Header().Get("Content-Disposition"); !strings.Contains(got, "shop-compose.yaml") {
		t.Errorf("disposition = %q", got)
	}
	for path, want := range map[string]int{
		"/api/apps/none": http.StatusNotFound, "/api/apps/shop/compose?release=9": http.StatusNotFound,
		"/api/apps/shop/compose?release=x": http.StatusBadRequest,
	} {
		if w := get(path, "admin"); w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
}

func TestConsoleServesEveryListedDoc(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = "admin"
	for name := range allowedDocs {
		r := httptest.NewRequest(http.MethodGet, "/api/docs/"+name, nil)
		r.Header.Set("Authorization", "Bearer admin")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK || w.Body.Len() == 0 {
			t.Errorf("%s = %d, %d bytes", name, w.Code, w.Body.Len())
		}
	}
}
