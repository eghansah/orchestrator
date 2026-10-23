package webui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/agent"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/internal/systemservices"
)

func TestSystemServiceActionsUsePersistentController(t *testing.T) {
	c, err := systemservices.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	starts, stops := 0, 0
	c.Register("ingressd", func(context.Context) error { starts++; return nil }, func(context.Context) error { stops++; return nil })
	s := &Server{adminToken: "test-token"}
	s.SetSystemServices(c)
	for _, action := range []string{"stop", "start"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/system/services/ingressd/"+action, nil)
		r.Header.Set("Authorization", "Bearer test-token")
		s.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: status=%d body=%s", action, w.Code, w.Body.String())
		}
		if action == "stop" {
			if err := c.Reconcile(context.Background(), "ingressd"); err != nil {
				t.Fatal(err)
			}
			if starts != 0 || c.Enabled("ingressd") {
				t.Fatal("UI Stop was undone by recovery")
			}
		}
	}
	if starts != 1 || stops != 2 {
		t.Fatalf("starts=%d stops=%d", starts, stops)
	}
}

func TestRemovedServiceWithStoppedDesiredStateDisplaysStopped(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 'no such container: service' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	nc, err := nerdctl.NewClient(binary, "orchestrator", "", dir, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	c, err := systemservices.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.Register("ingressd", func(context.Context) error { return nil }, func(context.Context) error { return nil })
	if err := c.Stop(context.Background(), "ingressd"); err != nil {
		t.Fatal(err)
	}
	s := &Server{adminToken: "test-token", agent: agent.New(nc, agent.Config{NodeID: "node"})}
	s.SetSystemServices(c)
	r := httptest.NewRequest("GET", "/api/system/services", nil)
	r.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var services []systemServiceInfo
	if err := json.Unmarshal(w.Body.Bytes(), &services); err != nil {
		t.Fatal(err)
	}
	for _, service := range services {
		if service.Name == "ingressd" && service.Status == "stopped" && service.Controllable {
			return
		}
	}
	t.Fatalf("stopped service not represented correctly: %+v", services)
}

func TestSystemServiceRuntimeErrorIsReturnedToUI(t *testing.T) {
	c, err := systemservices.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c.Register("ingressd", func(context.Context) error { return errors.New("port unavailable") }, func(context.Context) error { return nil })
	s := &Server{adminToken: "test-token"}
	s.SetSystemServices(c)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/api/system/services/ingressd/start", nil)
	r.Header.Set("Authorization", "Bearer test-token")
	s.Handler().ServeHTTP(w, r)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "port unavailable") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}
