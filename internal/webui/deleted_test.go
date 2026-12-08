package webui

import (
	"encoding/json"
	"testing"
)

func TestDeletingADefinitionMovesItToDeletedItems(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = "test-token"
	const body = `{"name":"web","kind":"container","image":"nginx"}`
	ok := func(method, path, in string) []byte {
		t.Helper()
		res := call(t, s, method, path, in)
		if res.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body)
		}
		return res.Body.Bytes()
	}
	var created templateJSON
	if err := json.Unmarshal(ok("POST", "/api/templates", body), &created); err != nil {
		t.Fatal(err)
	}
	ok("POST", "/api/templates/"+created.ID+"/delete", "")

	var items []deletedItemJSON
	if err := json.Unmarshal(ok("GET", "/api/deleted", ""), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Name != "web" || !items[0].Definition || items[0].PurgeAt != 0 {
		t.Fatalf("items = %+v", items)
	}
	if len(s.peer.State().Templates) != 0 {
		t.Error("definition still listed")
	}
	if res := call(t, s, "POST", "/api/templates", body); res.Code == 200 {
		t.Error("the name was reused while held")
	}
	ok("POST", "/api/deleted/web/delete", "")
	ok("POST", "/api/deleted/web/restore", "")
	if got := s.peer.State().Templates[created.ID].Name; got != "web" {
		t.Errorf("restored = %q", got)
	}
	if res := call(t, s, "POST", "/api/deleted/web/restore", ""); res.Code != 404 {
		t.Errorf("restoring a missing item: %d", res.Code)
	}
}
